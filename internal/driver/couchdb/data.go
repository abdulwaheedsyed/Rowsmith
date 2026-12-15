package couchdb

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"rowsmith/internal/driver"
)

var (
	_ driver.BrowseQuerier = (*conn)(nil)
	_ driver.BulkImporter  = (*conn)(nil)
)

// countCap is how many matches a filtered count reads before it reports an
// estimate: Mango has no count, and the grid counts on every filter change.
const countCap = 10000

func qEsc(s string) string { return url.QueryEscape(s) }

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func pretty(method, path string, body any) string {
	b, _ := json.MarshalIndent(body, "", "  ")
	return method + " " + path + "\n" + string(b)
}

func indent(data []byte) string {
	var b bytes.Buffer
	if json.Indent(&b, data, "", "  ") != nil {
		return string(data)
	}
	return b.String()
}

// ---- shape -------------------------------------------------------------------------

// shapes caches each database's inferred columns briefly, so the grid's
// describe and browse requests agree and a page doesn't resample.
type shapeCache struct {
	mu sync.Mutex
	m  map[string]shapeEntry
}

type shapeEntry struct {
	cols []driver.Column
	at   time.Time
}

var shapeTTL = 15 * time.Second

func (c *conn) columns(ctx context.Context, db string) ([]driver.Column, error) {
	c.shapes.mu.Lock()
	e, ok := c.shapes.m[db]
	c.shapes.mu.Unlock()
	if ok && time.Since(e.at) < shapeTTL {
		return e.cols, nil
	}
	docs, err := c.sample(ctx, db, 200)
	if err != nil {
		if notFound(err) {
			return nil, fmt.Errorf("database %s does not exist", db)
		}
		return nil, err
	}
	cols := inferColumns(docs)
	c.shapes.mu.Lock()
	if c.shapes.m == nil {
		c.shapes.m = map[string]shapeEntry{}
	}
	c.shapes.m[db] = shapeEntry{cols: cols, at: time.Now()}
	c.shapes.mu.Unlock()
	return cols, nil
}

func (c *conn) forget(db string) {
	c.shapes.mu.Lock()
	delete(c.shapes.m, db)
	c.shapes.mu.Unlock()
}

func colIndex(cols []driver.Column) map[string]*driver.Column {
	m := make(map[string]*driver.Column, len(cols))
	for i := range cols {
		m[cols[i].Name] = &cols[i]
	}
	return m
}

// ---- Mango selectors ------------------------------------------------------------------

// fieldPath escapes a top-level field name for Mango, where a dot means a
// nested field.
func fieldPath(name string) string { return strings.ReplaceAll(name, ".", `\.`) }

// filterValue types a filter value by the column: numbers and booleans
// typed into the filter box are strings until here.
func filterValue(col *driver.Column, v any) (any, error) {
	if col.Name == "_id" || col.Name == "_rev" {
		return fmt.Sprint(v), nil
	}
	s, ok := v.(string)
	if !ok {
		return v, nil
	}
	t := strings.TrimSpace(s)
	switch col.Kind {
	case driver.KindInt, driver.KindFloat:
		if _, err := strconv.ParseFloat(t, 64); err != nil {
			return nil, fmt.Errorf("%s: %q is not a number", col.Name, s)
		}
		return json.Number(t), nil
	case driver.KindBool:
		b, err := strconv.ParseBool(t)
		if err != nil {
			return nil, fmt.Errorf("%s: %q is not true or false", col.Name, s)
		}
		return b, nil
	case driver.KindOther:
		// A field with values of several types: numbers and true/false as
		// such, anything else as text.
		if t == "true" || t == "false" {
			return t == "true", nil
		}
		if _, err := strconv.ParseFloat(t, 64); err == nil {
			return json.Number(t), nil
		}
	}
	return s, nil
}

// likePattern turns SQL LIKE (% and _) into an anchored regular expression.
func likePattern(s string) string {
	var b strings.Builder
	b.WriteString("(?i)^")
	for _, r := range s {
		switch r {
		case '%':
			b.WriteString(".*")
		case '_':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	return b.String()
}

// selector writes a browse request's filters, raw selector and search as
// one Mango selector.
func selector(cols []driver.Column, req driver.BrowseRequest) (map[string]any, error) {
	byName := colIndex(cols)
	var conds []any
	cond := func(name string, op any) { conds = append(conds, map[string]any{fieldPath(name): op}) }
	for _, f := range req.Filters {
		col := byName[f.Column]
		if col == nil {
			col = &driver.Column{Name: f.Column, Kind: driver.KindOther}
		}
		value := func(v any) (any, error) { return filterValue(col, v) }
		switch f.Op {
		case "=", "!=", "<", "<=", ">", ">=":
			v, err := value(f.Value)
			if err != nil {
				return nil, err
			}
			op := map[string]string{"=": "$eq", "!=": "$ne", "<": "$lt", "<=": "$lte", ">": "$gt", ">=": "$gte"}[f.Op]
			cond(col.Name, map[string]any{op: v})
		case "between":
			if len(f.Values) != 2 {
				return nil, fmt.Errorf("%s: between needs two values", f.Column)
			}
			lo, err := value(f.Values[0])
			if err != nil {
				return nil, err
			}
			hi, err := value(f.Values[1])
			if err != nil {
				return nil, err
			}
			cond(col.Name, map[string]any{"$gte": lo, "$lte": hi})
		case "in", "notin":
			vals := make([]any, 0, len(f.Values))
			for _, x := range f.Values {
				v, err := value(x)
				if err != nil {
					return nil, err
				}
				vals = append(vals, v)
			}
			cond(col.Name, map[string]any{map[string]string{"in": "$in", "notin": "$nin"}[f.Op]: vals})
		case "contains", "startswith", "endswith", "like", "notlike":
			s := fmt.Sprint(f.Value)
			q := regexp.QuoteMeta(s)
			var re string
			switch f.Op {
			case "contains":
				re = "(?i)" + q
			case "startswith":
				re = "(?i)^" + q
			case "endswith":
				re = "(?i)" + q + "$"
			default:
				re = likePattern(s)
			}
			if f.Op == "notlike" {
				cond(col.Name, map[string]any{"$not": map[string]any{"$regex": re}})
			} else {
				cond(col.Name, map[string]any{"$regex": re})
			}
		case "regexp":
			cond(col.Name, map[string]any{"$regex": fmt.Sprint(f.Value)})
		case "null":
			conds = append(conds, map[string]any{"$or": []any{
				map[string]any{fieldPath(col.Name): map[string]any{"$exists": false}},
				map[string]any{fieldPath(col.Name): map[string]any{"$eq": nil}},
			}})
		case "notnull":
			cond(col.Name, map[string]any{"$exists": true, "$ne": nil})
		default:
			return nil, fmt.Errorf("%s: unsupported filter %q", f.Column, f.Op)
		}
	}
	if w := strings.TrimSpace(req.Where); w != "" {
		dec := json.NewDecoder(strings.NewReader(w))
		dec.UseNumber()
		var sel map[string]any
		if err := dec.Decode(&sel); err != nil {
			return nil, fmt.Errorf("the selector is not a JSON object: %v", err)
		}
		if len(sel) > 0 {
			conds = append(conds, sel)
		}
	}
	if s := strings.TrimSpace(req.Search); s != "" {
		re := "(?i)" + regexp.QuoteMeta(s)
		ors := []any{map[string]any{"_id": map[string]any{"$regex": re}}}
		for _, col := range cols {
			if col.Kind == driver.KindString && col.Name != "_id" && col.Name != "_rev" {
				ors = append(ors, map[string]any{fieldPath(col.Name): map[string]any{"$regex": re}})
			}
		}
		conds = append(conds, map[string]any{"$or": ors})
	}
	switch len(conds) {
	case 0:
		return map[string]any{"_id": map[string]any{"$gt": nil}}, nil
	case 1:
		return conds[0].(map[string]any), nil
	}
	return map[string]any{"$and": conds}, nil
}

func sortSpec(ss []driver.Sort) []any {
	out := make([]any, 0, len(ss))
	for _, s := range ss {
		out = append(out, map[string]string{fieldPath(s.Column): map[bool]string{true: "desc", false: "asc"}[s.Desc]})
	}
	return out
}

// plainScan says whether a request reads documents in _id order with
// nothing to match, which _all_docs answers without Mango.
func plainScan(req driver.BrowseRequest) bool {
	if len(req.Filters) > 0 || strings.TrimSpace(req.Where) != "" || strings.TrimSpace(req.Search) != "" {
		return false
	}
	return len(req.Sort) == 0 || (len(req.Sort) == 1 && req.Sort[0].Column == "_id")
}

func findBody(cols []driver.Column, req driver.BrowseRequest) (map[string]any, error) {
	sel, err := selector(cols, req)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"selector": sel}
	if len(req.Sort) > 0 {
		body["sort"] = sortSpec(req.Sort)
	}
	// A request for the other fields ("…") reads whole documents.
	if len(req.Columns) > 0 && !slices.Contains(req.Columns, driver.OtherFields) {
		fields := []any{"_id", "_rev"}
		for _, n := range req.Columns {
			if n != "_id" && n != "_rev" && n != driver.OtherFields {
				fields = append(fields, fieldPath(n))
			}
		}
		body["fields"] = fields
	}
	return body, nil
}

// sortHint explains CouchDB's refusal to sort by a field without an index.
func sortHint(err error, req driver.BrowseRequest) error {
	var ae *apiError
	if errors.As(err, &ae) && ae.Code == "no_usable_index" && len(req.Sort) > 0 {
		names := make([]string, len(req.Sort))
		for i, s := range req.Sort {
			names[i] = s.Column
		}
		return fmt.Errorf("CouchDB sorts only by indexed fields: add a Mango index on %s in the structure editor, then sort again", strings.Join(names, ", "))
	}
	return mapError(err)
}

// ---- browse --------------------------------------------------------------------------

func (c *conn) Browse(ctx context.Context, req driver.BrowseRequest) (*driver.Result, error) {
	start := time.Now()
	var res *driver.Result
	var err error
	if req.Ref.Kind == "view" {
		res, err = c.browseView(ctx, req)
	} else {
		res, err = c.browseDB(ctx, req)
	}
	if err != nil {
		return nil, err
	}
	res.Duration = time.Since(start)
	res.DurationMS = float64(res.Duration.Microseconds()) / 1000
	return res, nil
}

func (c *conn) browseDB(ctx context.Context, req driver.BrowseRequest) (*driver.Result, error) {
	db := req.Ref.Name
	cols, err := c.columns(ctx, db)
	if err != nil {
		return nil, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	var docs []driver.Doc
	var text string
	if plainScan(req) {
		docs, text, err = c.scanAllDocs(ctx, db, req.Offset, limit+1, len(req.Sort) == 1 && req.Sort[0].Desc)
		if err != nil {
			return nil, err
		}
	} else {
		body, err := findBody(cols, req)
		if err != nil {
			return nil, err
		}
		body["skip"], body["limit"] = req.Offset, limit+1
		var reply struct {
			Docs    []json.RawMessage `json:"docs"`
			Warning string            `json:"warning"`
		}
		path := "/" + escDB(db) + "/_find"
		if err := c.do(ctx, "POST", path, body, &reply); err != nil {
			return nil, sortHint(err, req)
		}
		for _, raw := range reply.Docs {
			if d, err := docOf(raw); err == nil {
				docs = append(docs, d)
			}
		}
		text = pretty("POST", path, body)
		if reply.Warning != "" {
			text += "\n# " + reply.Warning
		}
	}
	// Fields that only this page has join the sampled ones.
	shown := cols
	if len(req.Columns) > 0 {
		byName := colIndex(cols)
		shown = nil
		for _, n := range req.Columns {
			if col := byName[n]; col != nil {
				shown = append(shown, *col)
			} else {
				shown = append(shown, column(n, ""))
			}
		}
	} else {
		known := colIndex(cols)
		for _, extra := range inferColumns(docs)[2:] {
			if known[extra.Name] == nil {
				shown = append(shown, extra)
			}
		}
	}
	res := &driver.Result{Rows: [][]any{}, SQL: text}
	for _, col := range shown {
		res.Columns = append(res.Columns, driver.ResultColumn{Name: col.Name, Type: col.Type, Kind: col.Kind})
	}
	size := 0
	for i, d := range docs {
		if i == limit {
			res.Truncated = true
			break
		}
		row := make([]any, len(shown))
		for j, col := range shown {
			row[j] = cell(d.Values[col.Name])
		}
		driver.PreviewRow(row)
		res.Rows = append(res.Rows, row)
		if size += driver.RowSize(row); size > driver.BrowseBudget {
			res.Truncated, res.Clipped = true, true
			break
		}
	}
	return res, nil
}

// allDocsRange is one stretch of _all_docs: the documents before the design
// documents, or those after them.
type allDocsRange struct {
	params url.Values
	count  int64
}

// scanAllDocs pages through _all_docs in _id order, stepping over the
// design documents, which sort between upper- and lower-case ids.
func (c *conn) scanAllDocs(ctx context.Context, db string, offset int64, limit int, desc bool) ([]driver.Doc, string, error) {
	before, designs, total, err := c.designSplit(ctx, db)
	if err != nil {
		return nil, "", err
	}
	low := allDocsRange{params: url.Values{"end_key": {`"_design/"`}, "inclusive_end": {"false"}}, count: before}
	high := allDocsRange{params: url.Values{"start_key": {`"_design0"`}}, count: total - before - designs}
	ranges := []allDocsRange{low, high}
	if desc {
		low.params = url.Values{"descending": {"true"}, "start_key": {`"_design/"`}}
		high.params = url.Values{"descending": {"true"}, "end_key": {`"_design0"`}}
		ranges = []allDocsRange{high, low}
	}
	var docs []driver.Doc
	var texts []string
	for _, r := range ranges {
		if limit <= 0 {
			break
		}
		if offset >= r.count {
			offset -= r.count
			continue
		}
		q := r.params
		q.Set("include_docs", "true")
		q.Set("limit", strconv.Itoa(limit))
		if offset > 0 {
			q.Set("skip", strconv.FormatInt(offset, 10))
		}
		offset = 0
		path := "/" + escDB(db) + "/_all_docs?" + q.Encode()
		var reply viewReply
		if err := c.do(ctx, "GET", path, nil, &reply); err != nil {
			return nil, "", mapError(err)
		}
		texts = append(texts, "GET "+path)
		for _, row := range reply.Rows {
			if len(row.Doc) == 0 || strings.HasPrefix(row.ID, "_design/") {
				continue
			}
			if d, err := docOf(row.Doc); err == nil {
				docs = append(docs, d)
				limit--
			}
		}
	}
	if len(texts) == 0 {
		texts = []string{"GET /" + escDB(db) + "/_all_docs?include_docs=true&limit=0"}
	}
	return docs, strings.Join(texts, "\n"), nil
}

// designSplit reads how many documents sort before the design documents,
// how many design documents there are, and the total (design ones too).
func (c *conn) designSplit(ctx context.Context, db string) (before, designs, total int64, err error) {
	offset := func(start string) (int64, int64, error) {
		var r struct {
			TotalRows int64  `json:"total_rows"`
			Offset    *int64 `json:"offset"`
		}
		if err := c.do(ctx, "GET", "/"+escDB(db)+"/_all_docs?limit=0&start_key="+qEsc(jsonText(start)), nil, &r); err != nil {
			if notFound(err) {
				return 0, 0, fmt.Errorf("database %s does not exist", db)
			}
			return 0, 0, mapError(err)
		}
		if r.Offset == nil {
			return 0, 0, errors.New("the server did not report an offset in _all_docs")
		}
		return *r.Offset, r.TotalRows, nil
	}
	if before, total, err = offset("_design/"); err != nil {
		return 0, 0, 0, err
	}
	after, _, err := offset("_design0")
	if err != nil {
		return 0, 0, 0, err
	}
	return before, after - before, total, nil
}

type viewReply struct {
	TotalRows int64     `json:"total_rows"`
	Offset    int64     `json:"offset"`
	Rows      []viewRow `json:"rows"`
}

type viewRow struct {
	ID    string          `json:"id"`
	Key   json.RawMessage `json:"key"`
	Value json.RawMessage `json:"value"`
	Doc   json.RawMessage `json:"doc"`
	Error string          `json:"error"`
}

// viewKey reads a key typed into a filter: as JSON (numbers, arrays,
// quoted strings) unless the key is text.
func viewKey(col *driver.Column, v any) string {
	s, ok := v.(string)
	if !ok {
		return jsonText(v)
	}
	if col.Kind != driver.KindString {
		if t := strings.TrimSpace(s); json.Valid([]byte(t)) {
			return t
		}
	}
	return jsonText(s)
}

// viewQuery writes a view browse as query parameters: filters on the key
// become key, keys, start_key and end_key.
func viewQuery(t *driver.Table, req driver.BrowseRequest, reduce bool) (url.Values, error) {
	q := url.Values{}
	if reduce {
		q.Set("group", "true")
	} else {
		q.Set("reduce", "false")
	}
	desc := false
	for _, s := range req.Sort {
		if s.Column != "key" {
			return nil, errors.New("a view is sorted by its key; sort by key, ascending or descending")
		}
		desc = s.Desc
	}
	if desc {
		q.Set("descending", "true")
	}
	keyCol := colIndex(t.Columns)["key"]
	if keyCol == nil {
		keyCol = &driver.Column{Name: "key", Kind: driver.KindOther}
	}
	lower, upper := "start_key", "end_key"
	if desc {
		lower, upper = upper, lower
	}
	for _, f := range req.Filters {
		if f.Column != "key" {
			return nil, fmt.Errorf("a view can only be filtered by its key, not by %s; query it in the console for more", f.Column)
		}
		switch f.Op {
		case "=":
			q.Set("key", viewKey(keyCol, f.Value))
		case "in":
			keys := make([]json.RawMessage, len(f.Values))
			for i, v := range f.Values {
				keys[i] = json.RawMessage(viewKey(keyCol, v))
			}
			q.Set("keys", jsonText(keys))
		case ">=":
			q.Set(lower, viewKey(keyCol, f.Value))
		case "<=":
			q.Set(upper, viewKey(keyCol, f.Value))
		case "<":
			if desc {
				return nil, errors.New("in descending order, filter the key with >=, <= or between")
			}
			q.Set(upper, viewKey(keyCol, f.Value))
			q.Set("inclusive_end", "false")
		case "between":
			if len(f.Values) != 2 {
				return nil, errors.New("key: between needs two values")
			}
			q.Set(lower, viewKey(keyCol, f.Values[0]))
			q.Set(upper, viewKey(keyCol, f.Values[1]))
		default:
			return nil, fmt.Errorf("a view's key takes =, in, >=, <=, < or between, not %s", f.Op)
		}
	}
	if strings.TrimSpace(req.Where) != "" || strings.TrimSpace(req.Search) != "" {
		return nil, errors.New("a view can only be filtered by its key")
	}
	return q, nil
}

func (c *conn) browseView(ctx context.Context, req driver.BrowseRequest) (*driver.Result, error) {
	t, err := c.describeView(ctx, req.Ref)
	if err != nil {
		return nil, err
	}
	ddoc, name, _ := splitName(req.Ref.Name)
	reduce := t.Options["reduce"] != ""
	q, err := viewQuery(t, req, reduce)
	if err != nil {
		return nil, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	q.Set("limit", strconv.Itoa(limit+1))
	if req.Offset > 0 {
		q.Set("skip", strconv.FormatInt(req.Offset, 10))
	}
	path := viewPath(req.Ref.Database, ddoc, name) + "?" + q.Encode()
	var reply viewReply
	if err := c.do(ctx, "GET", path, nil, &reply); err != nil {
		return nil, mapError(err)
	}
	res := &driver.Result{Rows: [][]any{}, SQL: "GET " + path}
	for _, col := range t.Columns {
		res.Columns = append(res.Columns, driver.ResultColumn{Name: col.Name, Type: col.Type, Kind: col.Kind})
	}
	for i, r := range reply.Rows {
		if i == limit {
			res.Truncated = true
			break
		}
		k, _ := decodeOrdered(r.Key)
		v, _ := decodeOrdered(r.Value)
		row := []any{cell(k), cell(v)}
		if !reduce {
			row = append([]any{r.ID}, row...)
		}
		driver.PreviewRow(row)
		res.Rows = append(res.Rows, row)
	}
	return res, nil
}

// ---- counts --------------------------------------------------------------------------

func (c *conn) Count(ctx context.Context, req driver.BrowseRequest) (driver.Count, error) {
	if req.Ref.Kind == "view" {
		return c.countView(ctx, req)
	}
	db := req.Ref.Name
	if plainScan(req) {
		_, designs, total, err := c.designSplit(ctx, db)
		if err != nil {
			return driver.Count{}, err
		}
		return driver.Count{Rows: total - designs, Exact: true}, nil
	}
	cols, err := c.columns(ctx, db)
	if err != nil {
		return driver.Count{}, err
	}
	req.Sort, req.Columns = nil, nil
	body, err := findBody(cols, req)
	if err != nil {
		return driver.Count{}, err
	}
	body["fields"] = []string{"_id"}
	var n int64
	bookmark := ""
	for n < countCap {
		page := min(1000, countCap-n)
		body["limit"] = page
		if bookmark != "" {
			body["bookmark"] = bookmark
		}
		var reply struct {
			Docs     []json.RawMessage `json:"docs"`
			Bookmark string            `json:"bookmark"`
		}
		if err := c.do(ctx, "POST", "/"+escDB(db)+"/_find", body, &reply); err != nil {
			return driver.Count{}, mapError(err)
		}
		n += int64(len(reply.Docs))
		if int64(len(reply.Docs)) < page || reply.Bookmark == "" || reply.Bookmark == bookmark {
			return driver.Count{Rows: n, Exact: true}, nil
		}
		bookmark = reply.Bookmark
	}
	return driver.Count{Rows: n, Exact: false}, nil
}

func (c *conn) countView(ctx context.Context, req driver.BrowseRequest) (driver.Count, error) {
	t, err := c.describeView(ctx, req.Ref)
	if err != nil {
		return driver.Count{}, err
	}
	ddoc, name, _ := splitName(req.Ref.Name)
	reduce := t.Options["reduce"] != ""
	req.Sort = nil
	q, err := viewQuery(t, req, reduce)
	if err != nil {
		return driver.Count{}, err
	}
	if !reduce && len(req.Filters) == 0 {
		q.Set("limit", "0")
		var reply viewReply
		if err := c.do(ctx, "GET", viewPath(req.Ref.Database, ddoc, name)+"?"+q.Encode(), nil, &reply); err != nil {
			return driver.Count{}, mapError(err)
		}
		return driver.Count{Rows: reply.TotalRows, Exact: true}, nil
	}
	q.Set("limit", strconv.Itoa(countCap+1))
	if !reduce {
		q.Set("include_docs", "false")
	}
	var reply viewReply
	if err := c.do(ctx, "GET", viewPath(req.Ref.Database, ddoc, name)+"?"+q.Encode(), nil, &reply); err != nil {
		return driver.Count{}, mapError(err)
	}
	if len(reply.Rows) > countCap {
		return driver.Count{Rows: countCap, Exact: false}, nil
	}
	return driver.Count{Rows: int64(len(reply.Rows)), Exact: true}, nil
}

// BrowseQuery is a whole database (or view) as a console request, which
// the console reads page by page for exports and migrations.
func (c *conn) BrowseQuery(ctx context.Context, t *driver.Table, req driver.BrowseRequest) (string, []any, error) {
	if t.Ref.Kind == "view" {
		ddoc, name, err := splitName(t.Ref.Name)
		if err != nil {
			return "", nil, err
		}
		q, err := viewQuery(t, req, t.Options["reduce"] != "")
		if err != nil {
			return "", nil, err
		}
		return "GET " + viewPath(t.Ref.Database, ddoc, name) + "?" + q.Encode(), nil, nil
	}
	cols, err := c.columns(ctx, t.Ref.Name)
	if err != nil {
		return "", nil, err
	}
	body, err := findBody(cols, req)
	if err != nil {
		return "", nil, err
	}
	return pretty("POST", "/"+escDB(t.Ref.Name)+"/_find", body), nil, nil
}

// ---- edits ---------------------------------------------------------------------------

var errStale = errors.New("the document was modified by someone else; reload it and try again")

// ApplyEdits writes each change as its own request. Updates and deletes
// carry the _rev the grid read: a document changed since is refused, never
// overwritten.
func (c *conn) ApplyEdits(ctx context.Context, ref driver.ObjectRef, edits []driver.RowEdit) (*driver.EditResult, error) {
	if c.ro {
		return nil, driver.ErrReadOnly
	}
	if !isDatabase(ref) {
		return nil, errors.New("only a database's documents can be edited; change views in their design document")
	}
	db := ref.Name
	defer c.forget(db)
	cols, err := c.columns(ctx, db)
	if err != nil {
		return nil, err
	}
	byName := colIndex(cols)
	colOf := func(name string) *driver.Column {
		if col := byName[name]; col != nil {
			return col
		}
		return &driver.Column{Name: name, Kind: driver.KindOther}
	}
	res := &driver.EditResult{}
	fail := func(i int, err error) error {
		err = fmt.Errorf("change %d: %w", i+1, err)
		if res.Applied > 0 {
			err = fmt.Errorf("%w (the %d changes before it were saved)", err, res.Applied)
		}
		return err
	}
	keyOf := func(ed driver.RowEdit) (string, string, error) {
		id, _ := ed.Key["_id"].(string)
		rev, _ := ed.Key["_rev"].(string)
		if id == "" || rev == "" {
			return "", "", errors.New("the row has no _id and _rev to save against")
		}
		return id, rev, nil
	}
	for i, ed := range edits {
		var method, path string
		var body any
		switch ed.Op {
		case "insert":
			d := driver.Doc{Values: map[string]any{}}
			id := ""
			for k, v := range ed.Values {
				switch k {
				case "_rev":
					continue // a new document has no revision yet
				case "_id":
					if v != nil {
						id = fmt.Sprint(v)
					}
					continue
				}
				x, err := inputValue(colOf(k), v)
				if err != nil {
					return nil, fail(i, err)
				}
				d.Keys = append(d.Keys, k)
				d.Values[k] = x
			}
			orderLike(&d, cols)
			method, path, body = "POST", "/"+escDB(db), d
			if id != "" {
				method, path = "PUT", docPath(db, id)
			}
		case "update":
			id, rev, err := keyOf(ed)
			if err != nil {
				return nil, fail(i, err)
			}
			if _, ok := ed.Values["_id"]; ok {
				return nil, fail(i, errors.New("a document's _id can't change; insert a copy with the new _id and delete this one"))
			}
			if _, ok := ed.Values["_rev"]; ok {
				return nil, fail(i, errors.New("_rev is set by CouchDB and can't be edited"))
			}
			_, _, data, err := c.raw(ctx, "GET", docPath(db, id), nil)
			if notFound(err) {
				return nil, fail(i, errors.New("the document no longer exists"))
			}
			if err != nil {
				return nil, fail(i, mapError(err))
			}
			d, err := docOf(data)
			if err != nil {
				return nil, fail(i, err)
			}
			if cur, _ := d.Values["_rev"].(string); cur != rev {
				return nil, fail(i, errStale)
			}
			for k, v := range ed.Values {
				x, err := inputValue(colOf(k), v)
				if err != nil {
					return nil, fail(i, err)
				}
				if _, ok := d.Values[k]; !ok {
					d.Keys = append(d.Keys, k)
				}
				d.Values[k] = x
			}
			method, path, body = "PUT", docPath(db, id), d
		case "delete":
			id, rev, err := keyOf(ed)
			if err != nil {
				return nil, fail(i, err)
			}
			method, path = "DELETE", docPath(db, id)+"?rev="+qEsc(rev)
		default:
			return nil, fail(i, fmt.Errorf("unknown edit operation %q", ed.Op))
		}
		status, _, data, err := c.raw(ctx, method, path, body)
		switch {
		case status == 409 && ed.Op == "insert":
			return nil, fail(i, errors.New("a document with this _id already exists"))
		case status == 409:
			return nil, fail(i, errStale)
		case status == 404 && ed.Op == "delete":
			return nil, fail(i, errors.New("the document no longer exists"))
		case err != nil:
			return nil, fail(i, mapError(err))
		}
		var reply struct {
			ID  string `json:"id"`
			Rev string `json:"rev"`
		}
		json.Unmarshal(data, &reply)
		text := method + " " + path
		if body != nil {
			b, _ := json.Marshal(body)
			text += "\n" + string(b)
		}
		res.Statements = append(res.Statements, text)
		res.Applied++
		if ed.Op == "insert" {
			res.Inserted = append(res.Inserted, []any{reply.ID, reply.Rev})
		}
	}
	return res, nil
}

// orderLike puts a new document's fields in the order of the database's
// columns, new ones last.
func orderLike(d *driver.Doc, cols []driver.Column) {
	pos := map[string]int{}
	for i, c := range cols {
		pos[c.Name] = i
	}
	slices.SortStableFunc(d.Keys, func(a, b string) int {
		pa, oka := pos[a]
		pb, okb := pos[b]
		switch {
		case oka && okb:
			return cmp.Compare(pa, pb)
		case oka:
			return -1
		case okb:
			return 1
		}
		return strings.Compare(a, b)
	})
}
