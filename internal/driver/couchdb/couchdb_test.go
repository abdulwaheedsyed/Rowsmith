package couchdb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"rowsmith/internal/driver"
)

func TestIAMTokenCachedAndRefreshed(t *testing.T) {
	var exchanges atomic.Int32
	now := time.Unix(1_800_000_000, 0)
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("apikey") != "secret" || r.Form.Get("grant_type") != "urn:ibm:params:oauth:grant-type:apikey" {
			w.WriteHeader(400)
			w.Write([]byte(`{"errorMessage":"Provided API key could not be found"}`))
			return
		}
		n := exchanges.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"access_token": "tok" + string(rune('0'+n)), "expires_in": 3600, "expiration": now.Unix() + 3600})
	}))
	defer iam.Close()
	var rejectOnce atomic.Bool
	rejectOnce.Store(false)
	couch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rejectOnce.CompareAndSwap(true, false) {
			w.WriteHeader(401)
			w.Write([]byte(`{"error":"unauthorized","reason":"token expired"}`))
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"auth": r.Header.Get("Authorization")})
	}))
	defer couch.Close()

	a := &iamAuth{url: iam.URL, key: "secret", hc: iam.Client(), now: func() time.Time { return now }}
	c := &conn{base: couch.URL, hc: couch.Client(), auth: a}
	var got struct{ Auth string }
	ctx := context.Background()
	for range 2 {
		if err := c.do(ctx, "GET", "/", nil, &got); err != nil {
			t.Fatal(err)
		}
	}
	if got.Auth != "Bearer tok1" || exchanges.Load() != 1 {
		t.Fatalf("two requests: auth %q after %d exchanges, want Bearer tok1 after 1", got.Auth, exchanges.Load())
	}
	now = now.Add(56 * time.Minute) // inside the five-minute margin
	if err := c.do(ctx, "GET", "/", nil, &got); err != nil {
		t.Fatal(err)
	}
	if got.Auth != "Bearer tok2" || exchanges.Load() != 2 {
		t.Fatalf("near expiry: auth %q after %d exchanges, want a new token", got.Auth, exchanges.Load())
	}
	rejectOnce.Store(true)
	if err := c.do(ctx, "GET", "/", nil, &got); err != nil {
		t.Fatalf("a rejected token should be renewed and the request retried: %v", err)
	}
	if got.Auth != "Bearer tok3" {
		t.Fatalf("after a 401: auth %q, want Bearer tok3", got.Auth)
	}
	bad := &iamAuth{url: iam.URL, key: "wrong", hc: iam.Client()}
	if _, err := bad.header(ctx); err == nil || !strings.Contains(err.Error(), "could not be found") {
		t.Fatalf("a wrong key: %v", err)
	}
}

func TestReplyError(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   string
	}{
		{401, `{"error":"unauthorized","reason":"Name or password is incorrect."}`, "Sign-in failed"},
		{404, `{"error":"not_found","reason":"Database does not exist."}`, "Database does not exist."},
		{409, `{"error":"conflict","reason":"Document update conflict."}`, "Document update conflict."},
		{502, `<html>bad gateway</html>`, "HTTP 502: <html>bad gateway</html>"},
	}
	for _, c := range cases {
		if got := replyError(c.status, []byte(c.body)).Error(); !strings.Contains(got, c.want) {
			t.Errorf("%d: %q, want %q in it", c.status, got, c.want)
		}
	}
}

func TestPaths(t *testing.T) {
	if got := docPath("smoke/a+b", "_design/re ports"); got != "/smoke%2Fa%2Bb/_design/re%20ports" {
		t.Errorf("design doc path: %s", got)
	}
	if got := docPath("orders", "a/b"); got != "/orders/a%2Fb" {
		t.Errorf("doc path: %s", got)
	}
	hosts := []struct {
		in    string
		host  string
		port  int
		https bool
	}{
		{"https://acme.cloudant.com/", "acme.cloudant.com", 0, true},
		{"couch:6984", "couch", 6984, false},
		{"http://u:p@h:5984/x", "h", 5984, false},
		{"couch", "couch", 0, false},
	}
	for _, c := range []struct {
		field, inURL int
		https        bool
		want         int
	}{
		{5984, 0, true, 443},   // https://acme.cloudant.com
		{5984, 0, false, 5984}, // couch.local
		{6984, 0, true, 6984},  // a port set in the form wins
		{5984, 8443, true, 8443},
		{7000, 8443, true, 7000},
	} {
		if got := pickPort(c.field, c.inURL, c.https); got != c.want {
			t.Errorf("pickPort(%d, %d, %v) = %d, want %d", c.field, c.inURL, c.https, got, c.want)
		}
	}
	for _, c := range hosts {
		h, p, s := hostURL(c.in)
		if h != c.host || p != c.port || s != c.https {
			t.Errorf("hostURL(%q) = %s %d %v, want %s %d %v", c.in, h, p, s, c.host, c.port, c.https)
		}
	}
	if err := checkDBName("orders_2026/eu+us"); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{"Orders", "_users", "1st", "a b"} {
		if checkDBName(bad) == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSelector(t *testing.T) {
	cols := []driver.Column{
		{Name: "_id", Kind: driver.KindString}, {Name: "status", Kind: driver.KindString}, {Name: "total", Kind: driver.KindFloat},
		{Name: "paid", Kind: driver.KindBool}, {Name: "a.b", Kind: driver.KindString},
	}
	cases := []struct {
		req  driver.BrowseRequest
		want string
	}{
		{driver.BrowseRequest{}, `{"_id":{"$gt":null}}`},
		{driver.BrowseRequest{Filters: []driver.Filter{{Column: "status", Op: "=", Value: "paid"}}}, `{"status":{"$eq":"paid"}}`},
		{driver.BrowseRequest{Filters: []driver.Filter{{Column: "total", Op: ">=", Value: "100"}, {Column: "paid", Op: "=", Value: "true"}}},
			`{"$and":[{"total":{"$gte":100}},{"paid":{"$eq":true}}]}`},
		{driver.BrowseRequest{Filters: []driver.Filter{{Column: "total", Op: "between", Values: []any{"1", "2.5"}}}}, `{"total":{"$gte":1,"$lte":2.5}}`},
		{driver.BrowseRequest{Filters: []driver.Filter{{Column: "status", Op: "in", Values: []any{"a", "b"}}}}, `{"status":{"$in":["a","b"]}}`},
		{driver.BrowseRequest{Filters: []driver.Filter{{Column: "status", Op: "contains", Value: "a.b"}}}, `{"status":{"$regex":"(?i)a\\.b"}}`},
		{driver.BrowseRequest{Filters: []driver.Filter{{Column: "status", Op: "like", Value: "p_id%"}}}, `{"status":{"$regex":"(?i)^p.id.*$"}}`},
		{driver.BrowseRequest{Filters: []driver.Filter{{Column: "status", Op: "notlike", Value: "x"}}}, `{"status":{"$not":{"$regex":"(?i)^x$"}}}`},
		{driver.BrowseRequest{Filters: []driver.Filter{{Column: "status", Op: "null"}}}, `{"$or":[{"status":{"$exists":false}},{"status":{"$eq":null}}]}`},
		{driver.BrowseRequest{Filters: []driver.Filter{{Column: "a.b", Op: "notnull"}}}, `{"a\\.b":{"$exists":true,"$ne":null}}`},
		{driver.BrowseRequest{Filters: []driver.Filter{{Column: "status", Op: "=", Value: "x"}}, Where: `{"total": {"$gt": 5}}`},
			`{"$and":[{"status":{"$eq":"x"}},{"total":{"$gt":5}}]}`},
		{driver.BrowseRequest{Search: "Tea"}, `{"$or":[{"_id":{"$regex":"(?i)Tea"}},{"status":{"$regex":"(?i)Tea"}},{"a\\.b":{"$regex":"(?i)Tea"}}]}`},
	}
	for _, c := range cases {
		got, err := selector(cols, c.req)
		if err != nil {
			t.Errorf("%+v: %v", c.req, err)
			continue
		}
		if s := mustJSON(t, got); s != c.want {
			t.Errorf("%+v:\n got %s\nwant %s", c.req, s, c.want)
		}
	}
	if _, err := selector(cols, driver.BrowseRequest{Filters: []driver.Filter{{Column: "total", Op: "=", Value: "lots"}}}); err == nil {
		t.Error("a word in a number field should be refused")
	}
	if _, err := selector(cols, driver.BrowseRequest{Where: `[1]`}); err == nil {
		t.Error("a selector that isn't an object should be refused")
	}
}

func TestViewQuery(t *testing.T) {
	tbl := &driver.Table{Columns: []driver.Column{{Name: "id"}, {Name: "key", Kind: driver.KindString}, {Name: "value"}}}
	q, err := viewQuery(tbl, driver.BrowseRequest{Filters: []driver.Filter{{Column: "key", Op: "between", Values: []any{"a", "m"}}},
		Sort: []driver.Sort{{Column: "key", Desc: true}}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if q.Get("descending") != "true" || q.Get("start_key") != `"m"` || q.Get("end_key") != `"a"` || q.Get("reduce") != "false" {
		t.Errorf("descending between: %v", q)
	}
	num := &driver.Table{Columns: []driver.Column{{Name: "key", Kind: driver.KindInt}}}
	q, _ = viewQuery(num, driver.BrowseRequest{Filters: []driver.Filter{{Column: "key", Op: "=", Value: "2026"}}}, true)
	if q.Get("key") != "2026" || q.Get("group") != "true" {
		t.Errorf("numeric key: %v", q)
	}
	if _, err := viewQuery(tbl, driver.BrowseRequest{Filters: []driver.Filter{{Column: "value", Op: "=", Value: "x"}}}, false); err == nil {
		t.Error("a filter on value should be refused")
	}
}

func TestInferColumns(t *testing.T) {
	var docs []driver.Doc
	for _, s := range []string{`{"_id":"a","_rev":"1-x","status":"paid","total":10,"items":[1],"meta":{"x":1}}`, `{"_id":"b","total":7.5,"paid":true,"status":3}`} {
		d, err := docOf(json.RawMessage(s))
		if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, d)
	}
	got := []string{}
	for _, c := range inferColumns(docs) {
		got = append(got, c.Name+":"+c.Type)
	}
	want := "_id:string _rev:string status:mixed total:number items:array meta:object paid:boolean"
	if strings.Join(got, " ") != want {
		t.Errorf("got %s\nwant %s", strings.Join(got, " "), want)
	}
}

func TestParseScriptKindsAndDanger(t *testing.T) {
	script := "# orders\nGET /orders/_all_docs?limit=5\n\nPOST /orders/_find\n{\"selector\": {\"status\": \"paid\"}}\n\nPUT /orders/_design/reports\n{\"views\": {\"n\": {\"map\": \"\"\"function (doc) {\n  emit(doc.status, 1);\n}\"\"\"}}}\n\nDELETE /orders\n\nPOST /orders/_bulk_docs\n{\"docs\": []}\n\nPUT /orders/_security\n{}\n"
	reqs, err := parseScript(script)
	if err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 6 {
		t.Fatalf("%d requests", len(reqs))
	}
	want := []struct {
		kind   driver.StatementKind
		danger string
	}{{driver.StmtRead, ""}, {driver.StmtRead, ""}, {driver.StmtDDL, "caution"}, {driver.StmtDDL, "destructive"}, {driver.StmtWrite, "caution"}, {driver.StmtDCL, "caution"}}
	for i, w := range want {
		k := reqs[i].kind()
		if k != w.kind || reqs[i].danger(k).Level != w.danger {
			t.Errorf("%s %s: %s/%s, want %s/%s", reqs[i].method, reqs[i].path, k, reqs[i].danger(k).Level, w.kind, w.danger)
		}
	}
	var ddoc struct {
		Views map[string]struct{ Map string }
	}
	json.Unmarshal(reqs[2].body, &ddoc)
	if !strings.Contains(ddoc.Views["n"].Map, "emit(doc.status, 1);") {
		t.Errorf("triple-quoted map function: %s", reqs[2].body)
	}
	if reqs[1].line != 4 {
		t.Errorf("line of the second request: %d", reqs[1].line)
	}
	if _, err := parseScript("hello"); err == nil {
		t.Error("text before a request should be an error")
	}
	if _, err := parseScript("POST /a/_find\n{\"a\": 1}\n{\"b\": 2}"); err == nil {
		t.Error("two bodies should be an error")
	}
}

func TestReadAll(t *testing.T) {
	cases := []struct {
		req  request
		want string
	}{
		{request{method: "POST", path: "/orders/_find", body: []byte(`{"selector":{}}`)}, "find"},
		{request{method: "POST", path: "/orders/_find", body: []byte(`{"selector":{},"limit":5}`)}, ""},
		{request{method: "GET", path: "/orders/_all_docs?include_docs=true"}, "rows"},
		{request{method: "GET", path: "/orders/_design/r/_view/by_day?reduce=false"}, "rows"},
		{request{method: "GET", path: "/orders/_design/r/_view/by_day?limit=10"}, ""},
		{request{method: "GET", path: "/orders/o1"}, ""},
	}
	for _, c := range cases {
		if got, _ := readAll(c.req, driver.ExecOptions{}); got != c.want {
			t.Errorf("%s %s: %q, want %q", c.req.method, c.req.path, got, c.want)
		}
		if got, _ := readAll(c.req, driver.ExecOptions{MaxRows: 1000}); got != "" {
			t.Errorf("with a row limit, %s should run as written", c.req.path)
		}
	}
}

func TestRender(t *testing.T) {
	v, _ := decodeOrdered([]byte(`{"total_rows":3,"offset":0,"rows":[{"id":"o1","key":"open","value":10},{"id":"o2","key":"paid","value":20}]}`))
	rs := render(request{method: "GET", path: "/orders/_design/r/_view/s"}, v)[0]
	if len(rs.cols) != 3 || rs.cols[0].Name != "id" || len(rs.rows) != 2 || rs.rows[1][2] != int64(20) || !strings.HasPrefix(rs.notice, "2 of 3") {
		t.Errorf("view rows: %+v", rs)
	}
	v, _ = decodeOrdered([]byte(`{"docs":[{"_id":"a","n":1},{"_id":"b","m":"x"}],"bookmark":"g1","warning":"No matching index found"}`))
	rs = render(request{method: "POST", path: "/orders/_find"}, v)[0]
	if names := []string{rs.cols[0].Name, rs.cols[1].Name, rs.cols[2].Name}; strings.Join(names, ",") != "_id,n,m" || rs.rows[1][2] != "x" || !strings.Contains(rs.notice, "No matching index") {
		t.Errorf("find docs: %+v", rs)
	}
	v, _ = decodeOrdered([]byte(`{"total_rows":2,"indexes":[{"ddoc":null,"name":"_all_docs","type":"special"},{"ddoc":"_design/x","name":"by-status","type":"json"}]}`))
	rs = render(request{method: "GET", path: "/orders/_index"}, v)[0]
	if len(rs.rows) != 2 || rs.cols[1].Name != "name" || rs.notice != "indexes; total rows 2" {
		t.Errorf("a list with facts: %+v", rs)
	}
	v, _ = decodeOrdered([]byte(`["_users","orders"]`))
	rs = render(request{method: "GET", path: "/_all_dbs"}, v)[0]
	if len(rs.rows) != 2 || rs.rows[1][0] != "orders" {
		t.Errorf("list: %+v", rs)
	}
}
