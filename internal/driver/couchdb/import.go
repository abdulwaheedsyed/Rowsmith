package couchdb

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"rowsmith/internal/driver"
)

// BeginImport loads documents with _bulk_docs, inserting only: an _id that
// is already taken fails the import, and Rollback deletes what it added.
// Any _rev in the rows is dropped, since a new document has none. empty
// deletes every document first (design documents stay), which can't be
// undone.
func (c *conn) BeginImport(ctx context.Context, t *driver.Table, cols []string, empty bool) (driver.RowImporter, error) {
	if c.ro {
		return nil, driver.ErrReadOnly
	}
	if !isDatabase(t.Ref) {
		return nil, errors.New("documents can only be imported into a database")
	}
	db := t.Ref.Name
	byName := colIndex(t.Columns)
	im := &importer{c: c, db: db}
	for _, n := range cols {
		col := byName[n]
		if col == nil {
			col = &driver.Column{Name: n, Kind: driver.KindOther}
		}
		if col.Kind == "" {
			// A migration names the JSON type each field takes.
			c := *col
			c.Kind = map[string]driver.ValueKind{"string": driver.KindString, "integer": driver.KindInt, "number": driver.KindFloat,
				"boolean": driver.KindBool, "object": driver.KindObject, "array": driver.KindArray}[col.Type]
			if c.Kind == "" {
				c.Kind = driver.KindOther
			}
			col = &c
		}
		im.cols = append(im.cols, col)
	}
	if empty {
		if err := c.deleteAll(ctx, db); err != nil {
			return nil, err
		}
	}
	c.forget(db)
	return im, nil
}

type idRev struct{ id, rev string }

type importer struct {
	c        *conn
	db       string
	cols     []*driver.Column
	inserted []idRev // since the last commit, for Rollback
	rows     int
}

const importBatch = 500

func (im *importer) document(r []any) (driver.Doc, error) {
	d := driver.Doc{Values: map[string]any{}}
	set := func(k string, v any) {
		if _, ok := d.Values[k]; !ok {
			d.Keys = append(d.Keys, k)
		}
		d.Values[k] = v
	}
	var other *driver.Doc
	for j, col := range im.cols {
		if j >= len(r) || r[j] == nil {
			continue // absent field
		}
		switch col.Name {
		case "_rev":
			continue
		case "_id":
			set("_id", fmt.Sprint(r[j]))
			continue
		case driver.OtherFields:
			// Fields outside the known columns (a whole document copied from
			// another database) join the document as they are.
			switch o := r[j].(type) {
			case driver.Doc:
				other = &o
			case map[string]any:
				x := driver.Doc{Values: o}
				for k := range o {
					x.Keys = append(x.Keys, k)
				}
				other = &x
			}
			continue
		}
		v, err := inputValue(col, r[j])
		if err != nil {
			return d, err
		}
		set(col.Name, v)
	}
	if other != nil {
		for _, k := range other.Keys {
			if k == "_rev" {
				continue
			}
			if _, ok := d.Values[k]; !ok {
				v, err := inputValue(&driver.Column{Name: k, Kind: driver.KindOther}, other.Values[k])
				if err != nil {
					return d, err
				}
				if k == "_id" {
					v = fmt.Sprint(v)
				}
				set(k, v)
			}
		}
	}
	return d, nil
}

func (im *importer) Insert(ctx context.Context, rows [][]any) error {
	for start := 0; start < len(rows); start += importBatch {
		batch := rows[start:min(start+importBatch, len(rows))]
		docs := make([]any, len(batch))
		for n, r := range batch {
			d, err := im.document(r)
			if err != nil {
				return fmt.Errorf("row %d: %w", im.rows+start+n+1, err)
			}
			docs[n] = d
		}
		var reply []struct {
			ID     string `json:"id"`
			Rev    string `json:"rev"`
			Error  string `json:"error"`
			Reason string `json:"reason"`
		}
		if err := im.c.do(ctx, "POST", "/"+escDB(im.db)+"/_bulk_docs", map[string]any{"docs": docs}, &reply); err != nil {
			return mapError(err)
		}
		var first error
		for n, r := range reply {
			if r.Error == "" {
				im.inserted = append(im.inserted, idRev{r.ID, r.Rev})
				continue
			}
			if first == nil {
				msg := r.Reason
				if r.Error == "conflict" {
					msg = "a document with the _id " + r.ID + " already exists"
				}
				first = fmt.Errorf("row %d: %s", im.rows+start+n+1, msg)
			}
		}
		if first != nil {
			return first
		}
	}
	im.rows += len(rows)
	return nil
}

func (im *importer) Commit() error {
	im.inserted = nil
	im.c.forget(im.db)
	return nil
}

// Rollback deletes the documents inserted since the last commit.
func (im *importer) Rollback() error {
	if len(im.inserted) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	err := im.c.deleteDocs(ctx, im.db, im.inserted)
	im.inserted = nil
	im.c.forget(im.db)
	return err
}

func (c *conn) deleteDocs(ctx context.Context, db string, docs []idRev) error {
	for start := 0; start < len(docs); start += 1000 {
		var batch []any
		for _, d := range docs[start:min(start+1000, len(docs))] {
			batch = append(batch, map[string]any{"_id": d.id, "_rev": d.rev, "_deleted": true})
		}
		if err := c.do(ctx, "POST", "/"+escDB(db)+"/_bulk_docs", map[string]any{"docs": batch}, nil); err != nil {
			return mapError(err)
		}
	}
	return nil
}

// deleteAll deletes every document of a database but its design documents.
func (c *conn) deleteAll(ctx context.Context, db string) error {
	for {
		var reply struct {
			Rows []struct {
				ID    string `json:"id"`
				Value struct {
					Rev string `json:"rev"`
				} `json:"value"`
			} `json:"rows"`
		}
		// Each round reads from the start: what it deletes is gone by the next.
		if err := c.do(ctx, "GET", "/"+escDB(db)+"/_all_docs?limit=2000", nil, &reply); err != nil {
			return mapError(err)
		}
		var docs []idRev
		for _, r := range reply.Rows {
			if !strings.HasPrefix(r.ID, "_design/") {
				docs = append(docs, idRev{r.ID, r.Value.Rev})
			}
		}
		if len(docs) == 0 {
			if len(reply.Rows) == 2000 {
				return errors.New("the database has too many design documents to empty it page by page")
			}
			return nil
		}
		if err := c.deleteDocs(ctx, db, docs); err != nil {
			return err
		}
	}
}
