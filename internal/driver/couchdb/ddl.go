package couchdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"rowsmith/internal/driver"
)

var _ driver.DDLGenerator = (*conn)(nil)

// dbName is what CouchDB accepts as a database name.
var dbName = regexp.MustCompile(`^[a-z][a-z0-9_$()+/-]*$`)

func checkDBName(name string) error {
	if !dbName.MatchString(name) || len(name) > 238 {
		return errors.New("database names start with a lower-case letter and hold only lower-case letters, digits and _ $ ( ) + - /")
	}
	return nil
}

// indexName splits an index name as the navigator shows it (design/name)
// into its design document and name.
func indexName(name string) (ddoc, idx string) {
	if d, n, ok := strings.Cut(name, "/"); ok {
		return d, n
	}
	return "", name
}

// createIndex is the console request that adds a Mango index.
func createIndex(db string, ix driver.Index) (string, error) {
	if len(ix.Columns) == 0 {
		return "", fmt.Errorf("index %s has no fields", ix.Name)
	}
	fields := make([]any, len(ix.Columns))
	for i, f := range ix.Columns {
		dir := "asc"
		if i < len(ix.Desc) && ix.Desc[i] {
			dir = "desc"
		}
		fields[i] = map[string]string{f: dir}
	}
	def := map[string]any{"fields": fields}
	if w := strings.TrimSpace(ix.Where); w != "" {
		var sel map[string]any
		if err := json.Unmarshal([]byte(w), &sel); err != nil {
			return "", fmt.Errorf("index %s: a partial index's condition is a Mango selector as JSON, such as {\"status\": \"paid\"}", ix.Name)
		}
		def["partial_filter_selector"] = sel
	}
	ddoc, name := indexName(ix.Name)
	body := map[string]any{"index": def, "type": "json"}
	if name != "" {
		body["name"] = name
	}
	if ddoc != "" {
		body["ddoc"] = ddoc
	}
	return pretty("POST", "/"+escDB(db)+"/_index", body), nil
}

func dropIndex(db, name string) (string, error) {
	ddoc, idx := indexName(name)
	if ddoc == "" {
		return "", fmt.Errorf("index %s: name it with its design document, such as idx-status/%s", name, name)
	}
	return "DELETE /" + escDB(db) + "/_index/" + escDB(ddoc) + "/json/" + escDB(idx), nil
}

// CreateTableSQL creates a database and its Mango indexes. Documents take
// any fields, so columns and keys need nothing.
func (c *conn) CreateTableSQL(def driver.TableDef) ([]string, error) {
	db := def.Ref.Name
	if err := checkDBName(db); err != nil {
		return nil, err
	}
	if len(def.ForeignKeys) > 0 || len(def.Checks) > 0 {
		return nil, errors.New("CouchDB has no foreign keys or checks")
	}
	create := "PUT /" + escDB(db)
	if def.Options["partitioned"] == "true" {
		create += "?partitioned=true"
	}
	out := []string{create}
	for _, ix := range def.Indexes {
		if ix.Primary {
			continue
		}
		req, err := createIndex(db, ix)
		if err != nil {
			return nil, err
		}
		out = append(out, req)
	}
	return out, nil
}

// AlterTableSQL adds and removes Mango indexes: a database has nothing else
// to change.
func (c *conn) AlterTableSQL(from *driver.Table, to driver.TableDef) ([]string, error) {
	if from == nil {
		return nil, errors.New("current database definition is missing")
	}
	db := from.Ref.Name
	if to.Ref.Name != "" && to.Ref.Name != db {
		return nil, errors.New("CouchDB can't rename a database; replicate it into a new one (POST /_replicate) and delete the old one")
	}
	if (from.Options["partitioned"] == "true") != (to.Options["partitioned"] == "true") {
		return nil, errors.New("a database is partitioned or not from when it's created; replicate it into a new database to change that")
	}
	same := func(a, b driver.Index) bool {
		return strings.Join(a.Columns, "\x00") == strings.Join(b.Columns, "\x00") && fmt.Sprint(a.Desc) == fmt.Sprint(b.Desc) &&
			strings.TrimSpace(a.Where) == strings.TrimSpace(b.Where)
	}
	old := map[string]driver.Index{}
	for _, ix := range from.Indexes {
		if !ix.Primary && ix.Type != "special" {
			old[ix.Name] = ix
		}
	}
	var drops, adds []string
	kept := map[string]bool{}
	for _, ix := range to.Indexes {
		if ix.Primary || ix.Type == "special" {
			continue
		}
		if o, ok := old[ix.Name]; ok {
			kept[ix.Name] = true
			if same(o, ix) {
				continue
			}
			d, err := dropIndex(db, o.Name)
			if err != nil {
				return nil, err
			}
			drops = append(drops, d)
		}
		req, err := createIndex(db, ix)
		if err != nil {
			return nil, err
		}
		adds = append(adds, req)
	}
	for name, o := range old {
		if !kept[name] && o.Type == "json" {
			d, err := dropIndex(db, name)
			if err != nil {
				return nil, err
			}
			drops = append(drops, d)
		}
	}
	return append(drops, adds...), nil
}

// DropObjectSQL deletes a database, a design document, a view (by writing
// its design document without it) or a Mango index. Design documents are
// read now so the request names their current revision: one changed in
// between is refused.
func (c *conn) DropObjectSQL(ref driver.ObjectRef, _ bool) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	switch {
	case ref.Kind == "system" || (isDatabase(ref) && strings.HasPrefix(ref.Name, "_")):
		return nil, errors.New("system databases are CouchDB's own; Rowsmith doesn't delete them")
	case isDatabase(ref):
		return []string{"DELETE /" + escDB(ref.Name)}, nil
	case ref.Kind == "design":
		_, h, _, err := c.raw(ctx, "HEAD", docPath(ref.Database, ref.Name), nil)
		if err != nil {
			return nil, mapError(err)
		}
		rev := strings.Trim(h.Get("ETag"), `"`)
		return []string{"DELETE " + docPath(ref.Database, ref.Name) + "?rev=" + qEsc(rev)}, nil
	case ref.Kind == "index":
		d, err := dropIndex(ref.Database, ref.Name)
		if err != nil {
			return nil, err
		}
		return []string{d}, nil
	case ref.Kind == "view":
		ddoc, name, err := splitName(ref.Name)
		if err != nil {
			return nil, err
		}
		_, _, data, err := c.raw(ctx, "GET", docPath(ref.Database, "_design/"+ddoc), nil)
		if err != nil {
			return nil, mapError(err)
		}
		d, err := docOf(data)
		if err != nil {
			return nil, err
		}
		views, _ := d.Values["views"].(driver.Doc)
		if _, ok := views.Values[name]; !ok {
			return nil, fmt.Errorf("design document %s has no view %s", ddoc, name)
		}
		delete(views.Values, name)
		for i, k := range views.Keys {
			if k == name {
				views.Keys = append(views.Keys[:i:i], views.Keys[i+1:]...)
				break
			}
		}
		d.Values["views"] = views
		return []string{pretty("PUT", docPath(ref.Database, "_design/"+ddoc), d)}, nil
	}
	return nil, fmt.Errorf("can't drop a %s", ref.Kind)
}

func (c *conn) TruncateSQL(ref driver.ObjectRef) ([]string, error) {
	return nil, errors.New("CouchDB has no request that empties a database: delete it and create it again (its design documents go too), or import with “empty first”")
}

func (c *conn) RenameObjectSQL(driver.ObjectRef, string) ([]string, error) {
	return nil, errors.New("CouchDB can't rename a database; replicate it into a new one (POST /_replicate) and delete the old one")
}

func (c *conn) CreateDatabaseSQL(string, map[string]string) ([]string, error) {
	return nil, driver.ErrNotSupported
}

func (c *conn) DropDatabaseSQL(string, bool) ([]string, error) { return nil, driver.ErrNotSupported }
