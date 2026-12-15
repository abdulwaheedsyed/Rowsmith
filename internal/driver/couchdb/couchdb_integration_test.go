package couchdb

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"rowsmith/internal/driver"
)

// Integration tests run against the dev stack's CouchDB (dev/compose.yaml,
// seeded by dev/seed/couchdb-seed.sh) when its host is set. They create and
// delete their own it_ databases.
//
//	ROWSMITH_TEST_COUCHDB_HOST, _USER (default admin), _PASSWORD

func open(t *testing.T) *conn {
	t.Helper()
	host := os.Getenv("ROWSMITH_TEST_COUCHDB_HOST")
	if host == "" {
		t.Skip("ROWSMITH_TEST_COUCHDB_HOST not set")
	}
	user := os.Getenv("ROWSMITH_TEST_COUCHDB_USER")
	if user == "" {
		user = "admin"
	}
	d, _ := driver.Get("couchdb")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cn, err := d.Open(ctx, driver.OpenParams{AppName: "rowsmith test",
		Params:  map[string]any{"host": host, "user": user, "auth": "basic", "tls": "disable"},
		Secrets: map[string]string{"password": os.Getenv("ROWSMITH_TEST_COUCHDB_PASSWORD")}})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { cn.Close() })
	return cn.(*conn)
}

type sink struct {
	stmts   []driver.StatementInfo
	errs    []error
	cols    [][]driver.ResultColumn
	rows    [][][]any
	notices []string
}

func (s *sink) BeginStatement(i driver.StatementInfo) error { s.stmts = append(s.stmts, i); return nil }
func (s *sink) Columns(c []driver.ResultColumn) error {
	s.cols = append(s.cols, c)
	s.rows = append(s.rows, nil)
	return nil
}
func (s *sink) Rows(r [][]any) error {
	s.rows[len(s.rows)-1] = append(s.rows[len(s.rows)-1], r...)
	return nil
}
func (s *sink) EndResult(driver.ResultSummary) error { return nil }
func (s *sink) Notice(_, text string) error          { s.notices = append(s.notices, text); return nil }
func (s *sink) EndStatement(err error) error         { s.errs = append(s.errs, err); return nil }

func run(t *testing.T, c *conn, script string, maxRows int) *sink {
	t.Helper()
	sess, _ := c.NewSession(context.Background(), driver.Scope{})
	out := &sink{}
	if err := sess.Execute(context.Background(), script, driver.ExecOptions{StopOnError: true, MaxRows: maxRows}, out); err != nil {
		t.Fatalf("execute: %v", err)
	}
	for i, err := range out.errs {
		if err != nil {
			t.Fatalf("%s: %v", out.stmts[i].SQL, err)
		}
	}
	return out
}

func colOf(cols []driver.ResultColumn, name string) int {
	return slices.IndexFunc(cols, func(c driver.ResultColumn) bool { return c.Name == name })
}

func value(res *driver.Result, row int, name string) any {
	if i := colOf(res.Columns, name); i >= 0 {
		return res.Rows[row][i]
	}
	return nil
}

// scratch creates a database for one test and deletes it afterwards.
func scratch(t *testing.T, c *conn, name string) string {
	t.Helper()
	ctx := context.Background()
	c.raw(ctx, "DELETE", "/"+escDB(name), nil)
	if err := c.do(ctx, "PUT", "/"+escDB(name), nil, nil); err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	t.Cleanup(func() { c.raw(context.Background(), "DELETE", "/"+escDB(name), nil) })
	return name
}

func TestIntegration(t *testing.T) {
	c := open(t)
	ctx := context.Background()
	if c.version == "" || !strings.HasPrefix(c.version, "3.") {
		t.Fatalf("version %q", c.version)
	}

	t.Run("catalog", func(t *testing.T) {
		objs, err := c.Objects(ctx, driver.Scope{})
		if err != nil {
			t.Fatal(err)
		}
		kinds := map[string]string{}
		for _, o := range objs {
			kinds[o.Name] = o.Kind
		}
		if kinds["orders"] != "table" || kinds["_users"] != "system" || kinds["events"] != "table" {
			t.Fatalf("objects: %v", kinds)
		}
		for _, o := range objs {
			if o.Name == "orders" && (o.Rows == nil || *o.Rows != 63) {
				t.Errorf("orders rows (doc_count, with the two design documents): %d", *o.Rows)
			}
		}
		inner, err := c.Objects(ctx, driver.Scope{Database: "orders"})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, o := range inner {
			names = append(names, o.Kind+":"+o.Name)
		}
		for _, want := range []string{"design:_design/reports", "view:reports/by_status", "view:reports/revenue_by_day", "view:reports/by_customer", "index:idx-status/by-status"} {
			if !slices.Contains(names, want) {
				t.Errorf("orders holds %v, missing %s", names, want)
			}
		}
		tbl, err := c.Describe(ctx, driver.ObjectRef{Name: "orders", Kind: "table"})
		if err != nil {
			t.Fatal(err)
		}
		if tbl.RowEstimate == nil || *tbl.RowEstimate != 61 || !slices.Equal(tbl.RowKey, []string{"_id", "_rev"}) || tbl.Columns[0].Name != "_id" {
			t.Errorf("describe orders: estimate %v, key %v, first column %s", tbl.RowEstimate, tbl.RowKey, tbl.Columns[0].Name)
		}
		if !strings.Contains(tbl.DDL, `"by-status"`) {
			t.Errorf("DDL lacks the Mango index: %v", tbl.DDL)
		}
		def, err := c.Definition(ctx, driver.ObjectRef{Database: "orders", Name: "reports/revenue_by_day", Kind: "view"})
		if err != nil || !strings.Contains(def, "emit(doc.placed_at") || !strings.Contains(def, "_sum") {
			t.Errorf("view definition: %v %q", err, def)
		}
	})

	t.Run("paging around design documents", func(t *testing.T) {
		count, err := c.Count(ctx, driver.BrowseRequest{Ref: driver.ObjectRef{Name: "orders", Kind: "table"}})
		if err != nil || count.Rows != 61 || !count.Exact {
			t.Fatalf("count: %+v %v", count, err)
		}
		for _, desc := range []bool{false, true} {
			var ids []string
			for off := int64(0); ; off += 7 {
				req := driver.BrowseRequest{Ref: driver.ObjectRef{Name: "orders", Kind: "table"}, Offset: off, Limit: 7}
				if desc {
					req.Sort = []driver.Sort{{Column: "_id", Desc: true}}
				}
				res, err := c.Browse(ctx, req)
				if err != nil {
					t.Fatal(err)
				}
				for i := range res.Rows {
					ids = append(ids, value(res, i, "_id").(string))
				}
				if !res.Truncated {
					break
				}
			}
			if len(ids) != 61 || slices.ContainsFunc(ids, func(s string) bool { return strings.HasPrefix(s, "_design/") }) {
				t.Fatalf("desc=%v: %d ids, %v", desc, len(ids), ids)
			}
			sorted := slices.Clone(ids)
			slices.Sort(sorted)
			if desc {
				slices.Reverse(sorted)
			}
			if !slices.Equal(ids, sorted) {
				t.Errorf("desc=%v: out of order: %v", desc, ids)
			}
			if first := map[bool]string{false: "A-0001", true: "ord-0060"}[desc]; ids[0] != first {
				t.Errorf("desc=%v: first %s, want %s", desc, ids[0], first)
			}
		}
	})

	t.Run("mango", func(t *testing.T) {
		req := driver.BrowseRequest{Ref: driver.ObjectRef{Name: "orders", Kind: "table"}, Limit: 100,
			Filters: []driver.Filter{{Column: "status", Op: "=", Value: "paid"}}, Sort: []driver.Sort{{Column: "status"}, {Column: "placed_at", Desc: false}}}
		res, err := c.Browse(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Rows) != 25 || !strings.Contains(res.SQL, "_find") {
			t.Errorf("paid orders: %d rows, request %s", len(res.Rows), res.SQL)
		}
		cnt, err := c.Count(ctx, req)
		if err != nil || cnt.Rows != 25 || !cnt.Exact {
			t.Errorf("paid count: %+v %v", cnt, err)
		}
		req = driver.BrowseRequest{Ref: driver.ObjectRef{Name: "orders", Kind: "table"}, Limit: 10, Where: `{"total": {"$gt": 200}}`, Sort: []driver.Sort{{Column: "total", Desc: true}}}
		if _, err := c.Browse(ctx, req); err == nil || !strings.Contains(err.Error(), "Mango index on total") {
			t.Errorf("sorting by an unindexed field: %v", err)
		}
		res, err = c.Browse(ctx, driver.BrowseRequest{Ref: driver.ObjectRef{Name: "customers", Kind: "table"}, Limit: 50, Search: "hamburg"})
		if err != nil || len(res.Rows) != 1 || value(res, 0, "_id") != "cust-012" {
			t.Errorf("search: %v %v", err, res)
		}
	})

	t.Run("views", func(t *testing.T) {
		ref := driver.ObjectRef{Database: "orders", Name: "reports/by_status", Kind: "view"}
		res, err := c.Browse(ctx, driver.BrowseRequest{Ref: ref, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		got := map[any]any{}
		for i := range res.Rows {
			got[value(res, i, "key")] = value(res, i, "value")
		}
		if got["paid"] != int64(25) || got["open"] != int64(12) {
			t.Errorf("by_status: %v", got)
		}
		res, err = c.Browse(ctx, driver.BrowseRequest{Ref: driver.ObjectRef{Database: "orders", Name: "reports/by_customer", Kind: "view"}, Limit: 50,
			Filters: []driver.Filter{{Column: "key", Op: "=", Value: "cust-001"}}})
		if err != nil || len(res.Rows) == 0 || colOf(res.Columns, "id") != 0 {
			t.Fatalf("by_customer: %v %+v", err, res)
		}
		n, err := c.Count(ctx, driver.BrowseRequest{Ref: driver.ObjectRef{Database: "orders", Name: "reports/by_customer", Kind: "view"}})
		if err != nil || n.Rows != 61 {
			t.Errorf("by_customer count: %+v %v", n, err)
		}
	})

	t.Run("edits are checked against _rev", func(t *testing.T) {
		db := scratch(t, c, "it_edits")
		ref := driver.ObjectRef{Name: db, Kind: "table"}
		ins, err := c.ApplyEdits(ctx, ref, []driver.RowEdit{{Op: "insert", Values: map[string]any{"_id": "d1", "name": "first", "n": "3"}}})
		if err != nil {
			t.Fatal(err)
		}
		rev := ins.Inserted[0][1].(string)
		res, _ := c.Browse(ctx, driver.BrowseRequest{Ref: ref, Limit: 10})
		if value(res, 0, "_rev") != rev {
			t.Fatalf("browse rev %v, insert rev %s", value(res, 0, "_rev"), rev)
		}
		if _, err := c.ApplyEdits(ctx, ref, []driver.RowEdit{{Op: "update", Key: map[string]any{"_id": "d1", "_rev": rev}, Values: map[string]any{"name": "second"}}}); err != nil {
			t.Fatal(err)
		}
		// The grid still holds the first revision: saving again must fail.
		_, err = c.ApplyEdits(ctx, ref, []driver.RowEdit{{Op: "update", Key: map[string]any{"_id": "d1", "_rev": rev}, Values: map[string]any{"name": "lost update"}}})
		if err == nil || !strings.Contains(err.Error(), "modified by someone else") {
			t.Fatalf("stale update: %v", err)
		}
		_, err = c.ApplyEdits(ctx, ref, []driver.RowEdit{{Op: "delete", Key: map[string]any{"_id": "d1", "_rev": rev}}})
		if err == nil || !strings.Contains(err.Error(), "modified by someone else") {
			t.Fatalf("stale delete: %v", err)
		}
		_, err = c.ApplyEdits(ctx, ref, []driver.RowEdit{{Op: "insert", Values: map[string]any{"_id": "d1"}}})
		if err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("duplicate insert: %v", err)
		}
		res, _ = c.Browse(ctx, driver.BrowseRequest{Ref: ref, Limit: 10})
		// A field the database has no type for yet keeps typed text as text.
		if value(res, 0, "name") != "second" || value(res, 0, "n") != "3" {
			t.Errorf("after the refused edits: %v", res.Rows)
		}
		cur := value(res, 0, "_rev").(string)
		if _, err := c.ApplyEdits(ctx, ref, []driver.RowEdit{{Op: "delete", Key: map[string]any{"_id": "d1", "_rev": cur}}}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("import drops _rev and rolls back", func(t *testing.T) {
		db := scratch(t, c, "it_import")
		tbl, err := c.Describe(ctx, driver.ObjectRef{Name: "products", Kind: "table"})
		if err != nil {
			t.Fatal(err)
		}
		// An export of products, as rows with _rev and "…".
		out := run(t, c, "POST /products/_find\n{\"selector\": {}}", 0)
		cols, rows := out.cols[0], out.rows[0]
		var names []string
		for _, col := range cols {
			names = append(names, col.Name)
		}
		dst, _ := c.Describe(ctx, driver.ObjectRef{Name: db, Kind: "table"})
		dst.Columns = tbl.Columns
		im, err := c.BeginImport(ctx, dst, names, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := im.Insert(ctx, rows); err != nil {
			t.Fatalf("re-import of an export: %v", err)
		}
		im.Commit()
		n, _ := c.Count(ctx, driver.BrowseRequest{Ref: driver.ObjectRef{Name: db, Kind: "table"}})
		if n.Rows != int64(len(rows)) {
			t.Fatalf("imported %d of %d", n.Rows, len(rows))
		}
		// A second import of the same ids fails, and rolls back what it added.
		im, _ = c.BeginImport(ctx, dst, []string{"_id", "name"}, false)
		err = im.Insert(ctx, [][]any{{"new-1", "fresh"}, {"prod-001", "clash"}})
		if err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("duplicate import: %v", err)
		}
		if err := im.Rollback(); err != nil {
			t.Fatal(err)
		}
		n, _ = c.Count(ctx, driver.BrowseRequest{Ref: driver.ObjectRef{Name: db, Kind: "table"}})
		if n.Rows != int64(len(rows)) {
			t.Errorf("after rollback: %d documents, want %d", n.Rows, len(rows))
		}
		im, _ = c.BeginImport(ctx, dst, []string{"_id"}, true)
		im.Insert(ctx, [][]any{{"only"}})
		im.Commit()
		n, _ = c.Count(ctx, driver.BrowseRequest{Ref: driver.ObjectRef{Name: db, Kind: "table"}})
		if n.Rows != 1 {
			t.Errorf("empty first: %d documents", n.Rows)
		}
	})

	t.Run("read all keeps late fields", func(t *testing.T) {
		db := scratch(t, c, "it_late")
		var docs []string
		for i := range 1500 {
			extra := ""
			if i == 1400 {
				extra = `,"late":"here"`
			}
			docs = append(docs, fmt.Sprintf(`{"_id":"d%04d","n":%d%s}`, i, i, extra))
		}
		run(t, c, "POST /"+db+"/_bulk_docs\n{\"docs\": ["+strings.Join(docs, ",")+"]}", 1000)
		for _, script := range []string{"POST /" + db + "/_find\n{\"selector\": {}}", "GET /" + db + "/_all_docs?include_docs=true"} {
			out := run(t, c, script, 0)
			cols, rows := out.cols[0], out.rows[0]
			if len(rows) != 1500 {
				t.Fatalf("%s: %d rows", script, len(rows))
			}
			other := colOf(cols, driver.OtherFields)
			if other < 0 || colOf(cols, "late") >= 0 {
				t.Fatalf("%s: columns %v", script, cols)
			}
			found := false
			for _, r := range rows {
				if d, ok := r[other].(driver.Doc); ok && d.Values["late"] == "here" {
					found = true
				}
			}
			if !found {
				t.Errorf("%s: the late field is lost", script)
			}
		}
		out := run(t, c, "GET /"+db+"/_all_docs", 0)
		if len(out.rows[0]) != 1500 {
			t.Errorf("_all_docs rows: %d", len(out.rows[0]))
		}
	})

	t.Run("odd database names", func(t *testing.T) {
		db := scratch(t, c, "it_a/b+c$(d)")
		ref := driver.ObjectRef{Name: db, Kind: "table"}
		if _, err := c.ApplyEdits(ctx, ref, []driver.RowEdit{{Op: "insert", Values: map[string]any{"_id": "x/y z", "v": "1"}}}); err != nil {
			t.Fatal(err)
		}
		res, err := c.Browse(ctx, driver.BrowseRequest{Ref: ref, Limit: 10})
		if err != nil || len(res.Rows) != 1 || value(res, 0, "_id") != "x/y z" {
			t.Fatalf("browse: %v %v", err, res)
		}
		objs, _ := c.Objects(ctx, driver.Scope{})
		if !slices.ContainsFunc(objs, func(o driver.Object) bool { return o.Name == db }) {
			t.Error("the database is not listed")
		}
		stmts, err := c.CreateTableSQL(driver.TableDef{Ref: driver.ObjectRef{Name: db}, Indexes: []driver.Index{{Name: "idx-v/by-v", Columns: []string{"v"}}}})
		if err != nil {
			t.Fatal(err)
		}
		run(t, c, stmts[1], 1000)
		tbl, err := c.Describe(ctx, ref)
		if err != nil || !slices.ContainsFunc(tbl.Indexes, func(ix driver.Index) bool { return ix.Name == "idx-v/by-v" }) {
			t.Fatalf("index after create: %v %+v", err, tbl)
		}
		to := driver.TableDef{Ref: ref}
		drop, err := c.AlterTableSQL(tbl, to)
		if err != nil || len(drop) != 1 || drop[0] != "DELETE /it_a%2Fb%2Bc$%28d%29/_index/idx-v/json/by-v" {
			t.Fatalf("drop index: %v %v", err, drop)
		}
		run(t, c, drop[0], 1000)
		del, err := c.DropObjectSQL(ref, false)
		if err != nil {
			t.Fatal(err)
		}
		run(t, c, del[0], 1000)
		if _, err := c.Describe(ctx, ref); err == nil {
			t.Error("the database is still there")
		}
	})

	t.Run("design documents", func(t *testing.T) {
		db := scratch(t, c, "it_design")
		run(t, c, "PUT /"+db+"/_design/r\n{\"views\": {\"a\": {\"map\": \"\"\"function (doc) { emit(doc._id, 1); }\"\"\"}, \"b\": {\"map\": \"function (doc) { emit(1, 1); }\", \"reduce\": \"_count\"}}}", 1000)
		stmts, err := c.DropObjectSQL(driver.ObjectRef{Database: db, Name: "r/a", Kind: "view"}, false)
		if err != nil {
			t.Fatal(err)
		}
		run(t, c, stmts[0], 1000)
		inner, _ := c.Objects(ctx, driver.Scope{Database: db})
		var views []string
		for _, o := range inner {
			if o.Kind == "view" {
				views = append(views, o.Name)
			}
		}
		if !slices.Equal(views, []string{"r/b"}) {
			t.Errorf("views after dropping r/a: %v", views)
		}
		stmts, err = c.DropObjectSQL(driver.ObjectRef{Database: db, Name: "_design/r", Kind: "design"}, false)
		if err != nil || !strings.Contains(stmts[0], "?rev=") {
			t.Fatalf("drop design: %v %v", err, stmts)
		}
		run(t, c, stmts[0], 1000)
	})

	t.Run("console, explain, tasks and settings", func(t *testing.T) {
		out := run(t, c, "GET /orders/_design/reports/_view/revenue_by_day?group=true&limit=3\n\nHEAD /orders/ord-0001\n\nPOST /orders/_find\n{\"selector\": {\"status\": \"open\"}, \"limit\": 2}", 1000)
		if len(out.rows) != 3 || len(out.rows[0]) != 3 || len(out.rows[2]) != 2 || out.cols[1][1].Name != "etag" {
			t.Errorf("console: %d results, %+v", len(out.rows), out.cols)
		}
		plan, err := c.Explain(ctx, driver.Scope{}, "POST /orders/_find\n{\"selector\": {\"status\": \"paid\"}, \"sort\": [\"status\", \"placed_at\"]}", false)
		if err != nil || plan.Root.Children[0].Object != "idx-status/by-status" {
			t.Errorf("explain: %v %+v", err, plan)
		}
		plan, err = c.Explain(ctx, driver.Scope{}, "POST /orders/_find\n{\"selector\": {\"status\": \"paid\"}, \"sort\": [\"total\"]}", false)
		if err != nil || plan.Root.Children[0].Operation != "No usable index" {
			t.Errorf("explain without a usable index: %v %+v", err, plan.Root.Children[0])
		}
		if _, err := c.Processes(ctx); err != nil {
			t.Error(err)
		}
		vars, err := c.Variables(ctx, "variables")
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range vars.Rows {
			if r[2] == "admins" && !strings.Contains(r[1].(string), "hidden") {
				t.Errorf("an admin's password hash is shown: %v", r)
			}
		}
		if st, err := c.Variables(ctx, "status"); err != nil || len(st.Rows) == 0 {
			t.Errorf("status: %v", err)
		}
	})
}
