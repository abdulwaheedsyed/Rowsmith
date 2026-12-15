package couchdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"rowsmith/internal/driver"
)

var (
	_ driver.Definer = (*conn)(nil)
)

// dbInfo is GET /{db}.
type dbInfo struct {
	Name     string `json:"db_name"`
	DocCount int64  `json:"doc_count"`
	DelCount int64  `json:"doc_del_count"`
	Sizes    struct {
		File     int64 `json:"file"`
		External int64 `json:"external"`
		Active   int64 `json:"active"`
	} `json:"sizes"`
	Props struct {
		Partitioned bool `json:"partitioned"`
	} `json:"props"`
	Cluster struct {
		Q int `json:"q"`
		N int `json:"n"`
	} `json:"cluster"`
}

func dbKind(name string) string {
	if strings.HasPrefix(name, "_") {
		return "system"
	}
	return "table"
}

// isDatabase says whether a ref names a database rather than something in one.
func isDatabase(ref driver.ObjectRef) bool {
	switch ref.Kind {
	case "table", "system":
		return true
	case "":
		return ref.Database == ""
	}
	return false
}

func (c *conn) Objects(ctx context.Context, scope driver.Scope) ([]driver.Object, error) {
	if scope.Database != "" {
		return c.designObjects(ctx, scope.Database)
	}
	names := c.listed
	if len(names) == 0 {
		if err := c.do(ctx, "GET", "/_all_dbs", nil, &names); err != nil {
			var ae *apiError
			if errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403) {
				return nil, errors.New("this user may not list databases (CouchDB 3 lets only server admins); name yours under Databases in the connection")
			}
			return nil, mapError(err)
		}
	}
	infos := c.dbsInfo(ctx, names)
	out := make([]driver.Object, 0, len(names))
	for _, n := range names {
		o := driver.Object{Name: n, Kind: dbKind(n)}
		if inf, ok := infos[n]; ok {
			rows, size := inf.DocCount, inf.Sizes.File
			o.Rows, o.Size = &rows, &size
			if inf.Props.Partitioned {
				o.Comment = "partitioned"
			}
		}
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// dbsInfo reads document counts and sizes, a hundred databases a request
// (CouchDB's limit for _dbs_info); servers without it are asked one by one,
// or not at all when there are many.
func (c *conn) dbsInfo(ctx context.Context, names []string) map[string]dbInfo {
	out := map[string]dbInfo{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	failed := false
	for start := 0; start < len(names); start += 100 {
		batch := names[start:min(start+100, len(names))]
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var reply []struct {
				Key   string  `json:"key"`
				Info  *dbInfo `json:"info"`
				Error string  `json:"error"`
			}
			if err := c.do(ctx, "POST", "/_dbs_info", map[string]any{"keys": batch}, &reply); err != nil {
				mu.Lock()
				failed = true
				mu.Unlock()
				return
			}
			mu.Lock()
			for _, r := range reply {
				if r.Info != nil {
					out[r.Key] = *r.Info
				}
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if failed && len(names) <= 100 {
		for _, n := range names {
			if _, ok := out[n]; ok {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				var inf dbInfo
				if c.do(ctx, "GET", "/"+escDB(n), nil, &inf) == nil {
					mu.Lock()
					out[n] = inf
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
	}
	return out
}

// designDoc is a design document as stored.
type designDoc struct {
	ID       string                     `json:"_id"`
	Rev      string                     `json:"_rev"`
	Language string                     `json:"language"`
	Views    map[string]json.RawMessage `json:"views"`
	Options  struct {
		Partitioned *bool `json:"partitioned"`
	} `json:"options"`
}

type viewDef struct {
	Map    json.RawMessage `json:"map"` // JavaScript source, or a Mango index's fields
	Reduce string          `json:"reduce"`
}

func (v viewDef) mapSource() string {
	var s string
	if json.Unmarshal(v.Map, &s) == nil {
		return s
	}
	return string(v.Map)
}

func shortDesign(id string) string { return strings.TrimPrefix(id, "_design/") }

// designDocs reads every design document of a database.
func (c *conn) designDocs(ctx context.Context, db string) ([]designDoc, []json.RawMessage, error) {
	var reply struct {
		Rows []struct {
			Doc json.RawMessage `json:"doc"`
		} `json:"rows"`
	}
	if err := c.do(ctx, "GET", "/"+escDB(db)+"/_design_docs?include_docs=true", nil, &reply); err != nil {
		return nil, nil, mapError(err)
	}
	var docs []designDoc
	var raws []json.RawMessage
	for _, r := range reply.Rows {
		var d designDoc
		if json.Unmarshal(r.Doc, &d) == nil && d.ID != "" {
			docs = append(docs, d)
			raws = append(raws, r.Doc)
		}
	}
	return docs, raws, nil
}

// designObjects lists a database's design documents, their JavaScript
// views and their Mango indexes. Views and indexes are named design/name.
func (c *conn) designObjects(ctx context.Context, db string) ([]driver.Object, error) {
	docs, _, err := c.designDocs(ctx, db)
	if err != nil {
		return nil, err
	}
	out := []driver.Object{}
	for _, d := range docs {
		short := shortDesign(d.ID)
		lang := d.Language
		if lang == "" {
			lang = "javascript"
		}
		out = append(out, driver.Object{Name: d.ID, Kind: "design", Extra: lang})
		names := make([]string, 0, len(d.Views))
		for n := range d.Views {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			var v viewDef
			json.Unmarshal(d.Views[n], &v)
			if lang == "query" {
				var m struct {
					Fields json.RawMessage `json:"fields"`
				}
				json.Unmarshal(v.Map, &m)
				out = append(out, driver.Object{Name: short + "/" + n, Kind: "index", Extra: indexFields(m.Fields)})
				continue
			}
			o := driver.Object{Name: short + "/" + n, Kind: "view"}
			if v.Reduce != "" {
				o.Comment = "reduce: " + firstLine(v.Reduce)
			}
			out = append(out, o)
		}
	}
	return out, nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " …"
	}
	return s
}

// indexFields reads {"status":"asc","total":"desc"} (as stored) or
// [{"status":"asc"}] (as _index lists them) into "status, total desc".
func indexFields(raw json.RawMessage) string {
	names, desc := fieldList(raw)
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = n
		if desc[i] {
			parts[i] += " desc"
		}
	}
	return strings.Join(parts, ", ")
}

func fieldList(raw json.RawMessage) ([]string, []bool) {
	var names []string
	var desc []bool
	add := func(d driver.Doc) {
		for _, k := range d.Keys {
			names = append(names, k)
			s, _ := d.Values[k].(string)
			desc = append(desc, s == "desc")
		}
	}
	v, err := decodeOrdered(raw)
	if err != nil {
		return nil, nil
	}
	switch x := v.(type) {
	case driver.Doc:
		add(x)
	case []any:
		for _, e := range x {
			switch f := e.(type) {
			case string:
				names = append(names, f)
				desc = append(desc, false)
			case driver.Doc:
				add(f)
			}
		}
	}
	return names, desc
}

// splitName splits design/name.
func splitName(name string) (string, string, error) {
	d, n, ok := strings.Cut(name, "/")
	if !ok || d == "" || n == "" {
		return "", "", fmt.Errorf("%q is not a design document and name, such as reports/by_status", name)
	}
	return d, n, nil
}

// ---- describe ------------------------------------------------------------------

func (c *conn) Describe(ctx context.Context, ref driver.ObjectRef) (*driver.Table, error) {
	if isDatabase(ref) {
		return c.describeDB(ctx, ref.Name)
	}
	switch ref.Kind {
	case "view":
		return c.describeView(ctx, ref)
	case "design", "index":
		def, err := c.Definition(ctx, ref)
		if err != nil {
			return nil, err
		}
		return &driver.Table{Ref: ref, Kind: ref.Kind, Columns: []driver.Column{}, Indexes: []driver.Index{}, ForeignKeys: []driver.ForeignKey{},
			Referenced: []driver.ForeignKey{}, Checks: []driver.Check{}, Triggers: []driver.Trigger{}, Definition: def}, nil
	}
	return nil, fmt.Errorf("unknown object kind %q", ref.Kind)
}

// sample reads up to n documents (design documents left out) to infer
// fields from.
func (c *conn) sample(ctx context.Context, db string, n int) ([]driver.Doc, error) {
	var reply struct {
		Docs []json.RawMessage `json:"docs"`
	}
	body := map[string]any{"selector": map[string]any{"_id": map[string]any{"$gt": nil}}, "limit": n}
	if err := c.do(ctx, "POST", "/"+escDB(db)+"/_find", body, &reply); err != nil {
		return nil, mapError(err)
	}
	docs := make([]driver.Doc, 0, len(reply.Docs))
	for _, raw := range reply.Docs {
		if d, err := docOf(raw); err == nil {
			docs = append(docs, d)
		}
	}
	return docs, nil
}

func emptyTable(ref driver.ObjectRef, kind string) *driver.Table {
	return &driver.Table{Ref: ref, Kind: kind, Columns: []driver.Column{}, Indexes: []driver.Index{}, ForeignKeys: []driver.ForeignKey{},
		Referenced: []driver.ForeignKey{}, Checks: []driver.Check{}, Triggers: []driver.Trigger{}, Options: map[string]string{}}
}

// mangoIndex is one entry of GET /{db}/_index.
type mangoIndex struct {
	DDoc        *string `json:"ddoc"`
	Name        string  `json:"name"`
	Type        string  `json:"type"`
	Partitioned *bool   `json:"partitioned"`
	Def         struct {
		Fields          json.RawMessage `json:"fields"`
		PartialSelector json.RawMessage `json:"partial_filter_selector"`
	} `json:"def"`
}

func (m mangoIndex) qualified() string {
	if m.DDoc == nil {
		return m.Name
	}
	return shortDesign(*m.DDoc) + "/" + m.Name
}

func (c *conn) mangoIndexes(ctx context.Context, db string) ([]mangoIndex, error) {
	var reply struct {
		Indexes []mangoIndex `json:"indexes"`
	}
	if err := c.do(ctx, "GET", "/"+escDB(db)+"/_index?limit=1000", nil, &reply); err != nil {
		return nil, mapError(err)
	}
	return reply.Indexes, nil
}

// partial reports a partial index's selector, when it has one.
func (m mangoIndex) partial() string {
	s := strings.TrimSpace(string(m.Def.PartialSelector))
	if s == "" || s == "{}" || s == "null" {
		return ""
	}
	return s
}

// indexRequest is the console request that creates a Mango index.
func indexRequest(db string, m mangoIndex) string {
	names, desc := fieldList(m.Def.Fields)
	fields := make([]any, len(names))
	for i, n := range names {
		fields[i] = map[string]string{n: map[bool]string{true: "desc", false: "asc"}[desc[i]]}
	}
	idx := map[string]any{"fields": fields}
	if p := m.partial(); p != "" {
		idx["partial_filter_selector"] = json.RawMessage(p)
	}
	body := map[string]any{"index": idx, "name": m.Name, "type": m.Type}
	if m.DDoc != nil {
		body["ddoc"] = shortDesign(*m.DDoc)
	}
	if m.Partitioned != nil && !*m.Partitioned {
		body["partitioned"] = false
	}
	return pretty("POST", "/"+db+"/_index", body)
}

func (c *conn) describeDB(ctx context.Context, db string) (*driver.Table, error) {
	var inf dbInfo
	if err := c.do(ctx, "GET", "/"+escDB(db), nil, &inf); err != nil {
		if notFound(err) {
			return nil, fmt.Errorf("database %s does not exist", db)
		}
		return nil, mapError(err)
	}
	kind := dbKind(db)
	t := emptyTable(driver.ObjectRef{Name: db, Kind: kind}, kind)
	c.forget(db)
	cols, err := c.columns(ctx, db)
	if err != nil {
		return nil, err
	}
	t.Columns = cols
	t.PrimaryKey, t.RowKey, t.RowKeyKind = []string{"_id"}, []string{"_id", "_rev"}, "_id"
	t.Editable = !c.ro
	t.Size = &inf.Sizes.File
	rows := inf.DocCount
	if _, designs, _, err := c.designSplit(ctx, db); err == nil {
		rows -= designs
		t.Options["design documents"] = strconv.FormatInt(designs, 10)
	}
	t.RowEstimate = &rows
	if inf.Props.Partitioned {
		t.Options["partitioned"] = "true"
	}
	t.Options["deleted documents"] = strconv.FormatInt(inf.DelCount, 10)
	if inf.Cluster.Q > 0 {
		t.Options["shards (q)"] = strconv.Itoa(inf.Cluster.Q)
		t.Options["replicas (n)"] = strconv.Itoa(inf.Cluster.N)
	}
	idx, err := c.mangoIndexes(ctx, db)
	if err != nil {
		return nil, err
	}
	ddl := "PUT /" + db
	if inf.Props.Partitioned {
		ddl += "?partitioned=true"
	}
	for _, m := range idx {
		names, desc := fieldList(m.Def.Fields)
		ix := driver.Index{Name: m.qualified(), Columns: names, Desc: desc, Type: m.Type, Where: m.partial()}
		if m.Type == "special" {
			ix.Primary, ix.Unique = true, true
		} else {
			ix.Definition = indexRequest(db, m)
			if m.Type == "json" {
				ddl += "\n\n" + ix.Definition
			}
		}
		t.Indexes = append(t.Indexes, ix)
	}
	t.DDL = ddl
	return t, nil
}

func (c *conn) viewDef(ctx context.Context, ref driver.ObjectRef) (string, string, viewDef, error) {
	ddoc, name, err := splitName(ref.Name)
	if err != nil {
		return "", "", viewDef{}, err
	}
	var d designDoc
	if err := c.do(ctx, "GET", docPath(ref.Database, "_design/"+ddoc), nil, &d); err != nil {
		if notFound(err) {
			return "", "", viewDef{}, fmt.Errorf("design document %s does not exist in %s", ddoc, ref.Database)
		}
		return "", "", viewDef{}, mapError(err)
	}
	raw, ok := d.Views[name]
	if !ok {
		return "", "", viewDef{}, fmt.Errorf("design document %s has no view %s", ddoc, name)
	}
	var v viewDef
	json.Unmarshal(raw, &v)
	return ddoc, name, v, nil
}

func viewSource(v viewDef) string {
	s := "// map\n" + v.mapSource()
	if v.Reduce != "" {
		s += "\n\n// reduce\n" + v.Reduce
	}
	return s
}

func (c *conn) describeView(ctx context.Context, ref driver.ObjectRef) (*driver.Table, error) {
	ddoc, name, v, err := c.viewDef(ctx, ref)
	if err != nil {
		return nil, err
	}
	t := emptyTable(ref, "view")
	t.Definition = viewSource(v)
	q := "?limit=50&reduce=false"
	if v.Reduce != "" {
		q = "?limit=50&group=true"
		t.Options["reduce"] = firstLine(v.Reduce)
	}
	var reply viewReply
	if err := c.do(ctx, "GET", viewPath(ref.Database, ddoc, name)+q, nil, &reply); err != nil {
		return nil, mapError(err)
	}
	var key, val driver.ValueKind
	for _, r := range reply.Rows {
		k, _ := decodeOrdered(r.Key)
		x, _ := decodeOrdered(r.Value)
		key, val = merge(key, kindOfValue(k)), merge(val, kindOfValue(x))
	}
	if v.Reduce == "" {
		t.Columns = append(t.Columns, driver.Column{Name: "id", Type: "string", BaseType: "string", Kind: driver.KindString, Comment: "the id of the document that emitted the row"})
		n := reply.TotalRows
		t.RowEstimate = &n
	}
	kc := column("key", key)
	kc.Comment = "filters on the key become start_key and end_key"
	t.Columns = append(t.Columns, kc, column("value", val))
	return t, nil
}

func viewPath(db, ddoc, name string) string {
	return "/" + escDB(db) + "/_design/" + escDB(ddoc) + "/_view/" + escDB(name)
}

// Definition shows a design document or a Mango index as JSON, or a view's
// map and reduce functions.
func (c *conn) Definition(ctx context.Context, ref driver.ObjectRef) (string, error) {
	switch ref.Kind {
	case "view":
		_, _, v, err := c.viewDef(ctx, ref)
		if err != nil {
			return "", err
		}
		return viewSource(v), nil
	case "design":
		_, _, data, err := c.raw(ctx, "GET", docPath(ref.Database, ref.Name), nil)
		if err != nil {
			return "", mapError(err)
		}
		return indent(data), nil
	case "index":
		idx, err := c.mangoIndexes(ctx, ref.Database)
		if err != nil {
			return "", err
		}
		for _, m := range idx {
			if m.qualified() == ref.Name {
				return indexRequest(ref.Database, m), nil
			}
		}
		return "", fmt.Errorf("no Mango index %s in %s", ref.Name, ref.Database)
	}
	if isDatabase(ref) {
		t, err := c.describeDB(ctx, ref.Name)
		if err != nil {
			return "", err
		}
		return t.DDL, nil
	}
	return "", driver.ErrNotSupported
}
