package couchdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"rowsmith/internal/driver"
)

// session is a console: requests carry no state between runs.
type session struct {
	c  *conn
	mu sync.Mutex
}

func (c *conn) NewSession(context.Context, driver.Scope) (driver.Session, error) {
	return &session{c: c}, nil
}

func (s *session) InTransaction() bool { return false }
func (s *session) Close() error        { return nil }

func (s *session) Execute(ctx context.Context, script string, opts driver.ExecOptions, sink driver.Sink) error {
	if !s.mu.TryLock() {
		return errors.New("this console is still running a previous request")
	}
	defer s.mu.Unlock()
	reqs, err := parseScript(script)
	if err != nil {
		if e := sink.BeginStatement(driver.StatementInfo{SQL: strings.TrimSpace(script), Line: 1, Kind: driver.StmtUnknown}); e != nil {
			return e
		}
		qe := &driver.QueryError{Message: err.Error()}
		var se *SyntaxError
		if errors.As(err, &se) {
			qe = &driver.QueryError{Message: se.Msg, Line: se.Line}
		}
		return sink.EndStatement(qe)
	}
	for i, r := range reqs {
		k := r.kind()
		if err := sink.BeginStatement(driver.StatementInfo{Index: i, SQL: r.text, Line: r.line, Kind: k}); err != nil {
			return err
		}
		var runErr error
		if (opts.ReadOnly || s.c.ro) && !k.Safe() {
			runErr = &driver.QueryError{Message: "Blocked: this connection is read-only for you, and the request may modify data (" + string(k) + ")."}
		} else {
			runErr = s.c.run(ctx, r, opts, sink)
		}
		if runErr != nil {
			var qe *driver.QueryError
			if !errors.As(runErr, &qe) {
				qe = &driver.QueryError{Message: runErr.Error()}
				if m, ok := mapError(runErr).(*driver.QueryError); ok {
					qe = m
				}
			}
			qe.Line = r.line
			runErr = qe
		}
		if ctx.Err() != nil && runErr != nil {
			runErr = &driver.QueryError{Message: "Cancelled"}
		}
		if err := sink.EndStatement(runErr); err != nil {
			return err
		}
		if runErr != nil && (opts.StopOnError || ctx.Err() != nil) {
			break
		}
	}
	return nil
}

func (c *conn) run(ctx context.Context, r request, opts driver.ExecOptions, sink driver.Sink) error {
	start := time.Now()
	path := "/" + strings.TrimPrefix(r.path, "/")
	if all, ok := readAll(r, opts); ok {
		return c.readAll(ctx, r, path, all, sink, start)
	}
	var body any
	if r.body != nil {
		body = r.body
	}
	status, h, data, err := c.raw(ctx, r.method, path, body)
	if err != nil {
		var ae *apiError
		if r.method == "DELETE" && errors.As(err, &ae) && ae.Status == 409 && !strings.Contains(path, "rev=") && len(r.segments()) >= 2 {
			return errors.New(ae.Error() + " Deleting a document needs its current revision: add ?rev=… (GET the document to read its _rev)")
		}
		return err
	}
	c.forgetAfter(r)
	if r.method == "HEAD" {
		rs := resultSet{cols: []driver.ResultColumn{col("status", driver.KindInt), col("etag", driver.KindString), col("length", driver.KindInt)}}
		n, _ := strconv.ParseInt(h.Get("Content-Length"), 10, 64)
		rs.rows = [][]any{{int64(status), strings.Trim(h.Get("ETag"), `"`), n}}
		return emit(sink, rs, opts, start)
	}
	if !strings.Contains(h.Get("Content-Type"), "json") && !json.Valid(data) {
		return emit(sink, resultSet{cols: []driver.ResultColumn{col("response", driver.KindText)}, rows: [][]any{{driver.EncodeText(string(data))}}}, opts, start)
	}
	v, err := decodeOrdered(data)
	if err != nil {
		return emit(sink, resultSet{cols: []driver.ResultColumn{col("response", driver.KindText)}, rows: [][]any{{driver.EncodeText(string(data))}}}, opts, start)
	}
	for _, rs := range render(r, v) {
		if err := emit(sink, rs, opts, start); err != nil {
			return err
		}
	}
	return nil
}

// forgetAfter drops a database's cached columns after a request may have
// changed its documents.
func (c *conn) forgetAfter(r request) {
	if r.kind() == driver.StmtRead {
		return
	}
	if segs := r.segments(); len(segs) > 0 {
		if db, err := url.PathUnescape(segs[0]); err == nil {
			c.forget(db)
		}
	}
}

// ---- reading everything (exports and migrations) ---------------------------------------

// readAll says whether a request should be read to its end: exports and
// migrations run with no row limit, and a _find, _all_docs or view request
// that sets no limit, skip or bookmark of its own reads every page.
func readAll(r request, opts driver.ExecOptions) (string, bool) {
	if opts.MaxRows != 0 {
		return "", false
	}
	segs := r.segments()
	if len(segs) < 2 {
		return "", false
	}
	_, query, _ := strings.Cut(r.path, "?")
	q, _ := url.ParseQuery(query)
	for _, k := range []string{"limit", "skip", "keys", "key"} {
		if q.Has(k) {
			return "", false
		}
	}
	last := segs[len(segs)-1]
	switch {
	case r.method == "POST" && last == "_find":
		var b map[string]json.RawMessage
		if len(r.body) > 0 && json.Unmarshal(r.body, &b) != nil {
			return "", false
		}
		for _, k := range []string{"limit", "skip", "bookmark"} {
			if _, ok := b[k]; ok {
				return "", false
			}
		}
		return "find", true
	case r.method == "GET" && (last == "_all_docs" || (len(segs) >= 4 && segs[len(segs)-2] == "_view")):
		if q.Get("descending") == "true" {
			return "", false // keyset paging below reads ascending
		}
		return "rows", true
	}
	return "", false
}

const readPage = 1000

// docStream turns pages of documents into rows: columns come from the first
// thousand documents (or the request's fields), and a trailing "…" column
// carries any other fields, so nothing is lost.
type docStream struct {
	sink   driver.Sink
	fixed  []string // fields the request named
	cols   []driver.ResultColumn
	names  []string
	idx    map[string]int
	full   bool
	rows   int64
	extras bool
}

func (s *docStream) add(docs []driver.Doc) error {
	if s.cols == nil {
		if len(s.fixed) > 0 {
			for _, n := range s.fixed {
				s.names = append(s.names, n)
				s.cols = append(s.cols, col(n, driver.KindOther))
			}
		} else {
			for _, c := range inferColumns(docs) {
				s.names = append(s.names, c.Name)
				s.cols = append(s.cols, driver.ResultColumn{Name: c.Name, Type: c.Type, Kind: c.Kind})
			}
			s.extras = true
			s.cols = append(s.cols, driver.ResultColumn{Name: driver.OtherFields, Type: "other fields", Kind: driver.KindObject})
		}
		s.idx = map[string]int{}
		for i, n := range s.names {
			s.idx[n] = i
		}
		if err := s.sink.Columns(s.cols); err != nil {
			return err
		}
	}
	if len(docs) == 0 {
		return nil
	}
	rows := make([][]any, 0, len(docs))
	for _, d := range docs {
		row := make([]any, len(s.cols))
		var other driver.Doc
		for _, k := range d.Keys {
			if i, ok := s.idx[k]; ok {
				row[i] = cell(d.Values[k])
			} else if s.extras {
				if other.Values == nil {
					other.Values = map[string]any{}
				}
				other.Keys = append(other.Keys, k)
				other.Values[k] = cell(d.Values[k])
			}
		}
		if other.Values != nil {
			row[len(s.cols)-1] = other
		}
		if !s.full {
			driver.PreviewRow(row)
		}
		rows = append(rows, row)
	}
	s.rows += int64(len(rows))
	return s.sink.Rows(rows)
}

func (c *conn) readAll(ctx context.Context, r request, path, how string, sink driver.Sink, start time.Time) error {
	if how == "find" {
		return c.readAllFind(ctx, r, path, sink, start)
	}
	return c.readAllRows(ctx, path, sink, start)
}

func (c *conn) readAllFind(ctx context.Context, r request, path string, sink driver.Sink, start time.Time) error {
	body := map[string]any{}
	if len(r.body) > 0 {
		if err := decode(r.body, &body); err != nil {
			return err
		}
	}
	if body["selector"] == nil {
		body["selector"] = map[string]any{"_id": map[string]any{"$gt": nil}}
	}
	ds := &docStream{sink: sink, full: driver.WantsFullValues(sink)}
	if fields, ok := body["fields"].([]any); ok {
		for _, f := range fields {
			if s, ok := f.(string); ok {
				ds.fixed = append(ds.fixed, strings.ReplaceAll(s, `\.`, "."))
			}
		}
	}
	body["limit"] = readPage
	bookmark := ""
	for {
		if bookmark != "" {
			body["bookmark"] = bookmark
		}
		var reply struct {
			Docs     []json.RawMessage `json:"docs"`
			Bookmark string            `json:"bookmark"`
		}
		if err := c.do(ctx, "POST", path, body, &reply); err != nil {
			return err
		}
		docs := make([]driver.Doc, 0, len(reply.Docs))
		for _, raw := range reply.Docs {
			if d, err := docOf(raw); err == nil {
				docs = append(docs, d)
			}
		}
		if err := ds.add(docs); err != nil {
			return err
		}
		if len(reply.Docs) < readPage || reply.Bookmark == "" || reply.Bookmark == bookmark {
			break
		}
		bookmark = reply.Bookmark
	}
	return sink.EndResult(driver.ResultSummary{RowCount: ds.rows, DurationMS: float64(time.Since(start).Microseconds()) / 1000})
}

// readAllRows reads _all_docs or a view to its end, a thousand rows at a
// time, each page starting after the last key (and document id) read.
func (c *conn) readAllRows(ctx context.Context, path string, sink driver.Sink, start time.Time) error {
	base, query, _ := strings.Cut(path, "?")
	q, _ := url.ParseQuery(query)
	allDocs := strings.HasSuffix(base, "/_all_docs")
	q.Set("limit", strconv.Itoa(readPage))
	var rs *rowStream
	var ds *docStream
	if q.Get("include_docs") == "true" {
		ds = &docStream{sink: sink, full: driver.WantsFullValues(sink)}
	}
	var total int64
	for {
		var reply viewReply
		if err := c.do(ctx, "GET", base+"?"+q.Encode(), nil, &reply); err != nil {
			return err
		}
		// Map rows name their document; reduced rows have unique keys.
		mapped := len(reply.Rows) > 0 && reply.Rows[0].ID != ""
		if ds != nil {
			docs := make([]driver.Doc, 0, len(reply.Rows))
			for _, row := range reply.Rows {
				if allDocs && strings.HasPrefix(row.ID, "_design/") {
					continue
				}
				if d, err := docOf(row.Doc); err == nil {
					docs = append(docs, d)
				}
			}
			if err := ds.add(docs); err != nil {
				return err
			}
		} else {
			if rs == nil {
				rs = &rowStream{sink: sink, ids: mapped || len(reply.Rows) == 0 && q.Get("reduce") == "false"}
			}
			if err := rs.add(reply.Rows); err != nil {
				return err
			}
		}
		total += int64(len(reply.Rows))
		if len(reply.Rows) < readPage {
			break
		}
		last := reply.Rows[len(reply.Rows)-1]
		q.Set("start_key", string(last.Key))
		if mapped {
			q.Set("start_key_doc_id", last.ID)
		}
		q.Set("skip", "1")
		q.Del("startkey")
		q.Del("startkey_docid")
	}
	if ds != nil {
		total = ds.rows
		if ds.cols == nil {
			if err := ds.add(nil); err != nil {
				return err
			}
		}
	}
	return sink.EndResult(driver.ResultSummary{RowCount: total, DurationMS: float64(time.Since(start).Microseconds()) / 1000})
}

// rowStream lays out view rows as id, key, value.
type rowStream struct {
	sink    driver.Sink
	ids     bool
	started bool
}

func (s *rowStream) add(rows []viewRow) error {
	if !s.started {
		s.started = true
		cols := []driver.ResultColumn{col("key", driver.KindOther), col("value", driver.KindOther)}
		if s.ids {
			cols = append([]driver.ResultColumn{col("id", driver.KindString)}, cols...)
		}
		if err := s.sink.Columns(cols); err != nil {
			return err
		}
	}
	if len(rows) == 0 {
		return nil
	}
	out := make([][]any, 0, len(rows))
	for _, r := range rows {
		k, _ := decodeOrdered(r.Key)
		v, _ := decodeOrdered(r.Value)
		row := []any{cell(k), cell(v)}
		if s.ids {
			row = append([]any{r.ID}, row...)
		}
		out = append(out, row)
	}
	return s.sink.Rows(out)
}

// ---- replies as tables ---------------------------------------------------------------

type resultSet struct {
	cols   []driver.ResultColumn
	rows   [][]any
	notice string
}

func col(name string, kind driver.ValueKind) driver.ResultColumn {
	return driver.ResultColumn{Name: name, Kind: kind, Type: string(kind)}
}

// docsTable lays documents out with a column per field, in the order first seen.
func docsTable(docs []driver.Doc, lead []driver.ResultColumn, leadVals func(i int) []any) resultSet {
	var rs resultSet
	rs.cols = append(rs.cols, lead...)
	idx := map[string]int{}
	for _, c := range lead {
		idx[c.Name] = -1
	}
	var kinds []driver.ValueKind
	for _, d := range docs {
		for _, k := range d.Keys {
			if _, ok := idx[k]; !ok {
				idx[k] = len(rs.cols)
				rs.cols = append(rs.cols, col(k, ""))
				kinds = append(kinds, "")
			}
			if i := idx[k]; i >= len(lead) {
				kinds[i-len(lead)] = merge(kinds[i-len(lead)], kindOfValue(d.Values[k]))
			}
		}
	}
	for i, k := range kinds {
		c := column(rs.cols[len(lead)+i].Name, k)
		rs.cols[len(lead)+i] = driver.ResultColumn{Name: c.Name, Type: c.Type, Kind: c.Kind}
	}
	for i, d := range docs {
		row := make([]any, len(rs.cols))
		if leadVals != nil {
			copy(row, leadVals(i))
		}
		for _, k := range d.Keys {
			if j := idx[k]; j >= len(lead) {
				row[j] = cell(d.Values[k])
			}
		}
		rs.rows = append(rs.rows, row)
	}
	return rs
}

// render turns a reply into result sets: documents of _find and
// _all_docs with include_docs, view rows, lists, one document, or the
// reply's fields.
func render(r request, v any) []resultSet {
	switch x := v.(type) {
	case []any:
		return []resultSet{list(x)}
	case driver.Doc:
		if docs, ok := x.Values["docs"].([]any); ok {
			var ds []driver.Doc
			for _, e := range docs {
				if d, ok := e.(driver.Doc); ok {
					ds = append(ds, d)
				}
			}
			rs := docsTable(ds, nil, nil)
			if len(rs.cols) == 0 {
				rs.cols = []driver.ResultColumn{col("_id", driver.KindString)}
			}
			var notes []string
			notes = append(notes, fmt.Sprintf("%d documents", len(ds)))
			if w, ok := x.Values["warning"].(string); ok && w != "" {
				notes = append(notes, w)
			}
			if st, ok := x.Values["execution_stats"].(driver.Doc); ok {
				var parts []string
				for _, k := range st.Keys {
					parts = append(parts, fmt.Sprintf("%s %v", strings.ReplaceAll(k, "_", " "), st.Values[k]))
				}
				notes = append(notes, strings.Join(parts, ", "))
			}
			if b, ok := x.Values["bookmark"].(string); ok && b != "" && b != "nil" {
				notes = append(notes, "next page: add \"bookmark\": \""+b+"\"")
			}
			rs.notice = strings.Join(notes, "; ")
			return []resultSet{rs}
		}
		if rows, ok := x.Values["rows"].([]any); ok {
			return []resultSet{viewRows(r, x, rows)}
		}
		if _, ok := x.Values["_id"]; ok {
			rs := docsTable([]driver.Doc{x}, nil, nil)
			return []resultSet{rs}
		}
		// A list of objects with a few facts about it (_index, _changes,
		// _scheduler/jobs): the list as a table, the facts as a notice.
		if rs, ok := listWithFacts(x); ok {
			return []resultSet{rs}
		}
		rs := resultSet{cols: []driver.ResultColumn{col("key", driver.KindString), col("value", driver.KindOther)}}
		for _, k := range x.Keys {
			rs.rows = append(rs.rows, []any{k, cell(x.Values[k])})
		}
		return []resultSet{rs}
	}
	return []resultSet{{cols: []driver.ResultColumn{col("response", driver.KindOther)}, rows: [][]any{{cell(v)}}}}
}

// viewRows lays out _all_docs and view rows: the documents' fields when
// they were included, else id, key and value.
func viewRows(r request, reply driver.Doc, rows []any) resultSet {
	allDocs := strings.HasSuffix(r.endpoint(), "_all_docs") || strings.HasSuffix(r.endpoint(), "_design_docs") || strings.HasSuffix(r.endpoint(), "_local_docs")
	var ids, keys, values []any
	var docs []driver.Doc
	hasID, withDocs := false, true
	for _, e := range rows {
		row, _ := e.(driver.Doc)
		id, ok := row.Values["id"]
		hasID = hasID || ok
		ids, keys, values = append(ids, cell(id)), append(keys, cell(row.Values["key"])), append(values, cell(row.Values["value"]))
		if d, ok := row.Values["doc"].(driver.Doc); ok {
			docs = append(docs, d)
		} else {
			withDocs = false
			if e, ok := row.Values["error"].(string); ok {
				values[len(values)-1] = e
			}
		}
	}
	var rs resultSet
	switch {
	case withDocs && len(docs) > 0 && allDocs:
		rs = docsTable(docs, nil, nil)
	case withDocs && len(docs) > 0:
		lead := []driver.ResultColumn{col("id", driver.KindString), col("key", driver.KindOther), col("value", driver.KindOther)}
		rs = docsTable(docs, lead, func(i int) []any { return []any{ids[i], keys[i], values[i]} })
	default:
		rs.cols = []driver.ResultColumn{col("key", driver.KindOther), col("value", driver.KindOther)}
		if hasID {
			rs.cols = append([]driver.ResultColumn{col("id", driver.KindString)}, rs.cols...)
		}
		for i := range keys {
			row := []any{keys[i], values[i]}
			if hasID {
				row = append([]any{ids[i]}, row...)
			}
			rs.rows = append(rs.rows, row)
		}
	}
	if total, ok := reply.Values["total_rows"]; ok {
		rs.notice = fmt.Sprintf("%d of %v rows", len(rows), total)
		if off, ok := reply.Values["offset"]; ok && fmt.Sprint(off) != "0" {
			rs.notice += fmt.Sprintf(", from offset %v", off)
		}
	}
	return rs
}

func listWithFacts(x driver.Doc) (resultSet, bool) {
	field := ""
	var facts []string
	for _, k := range x.Keys {
		switch v := x.Values[k].(type) {
		case []any:
			if field != "" || len(v) == 0 {
				return resultSet{}, false
			}
			if _, ok := v[0].(driver.Doc); !ok {
				return resultSet{}, false
			}
			field = k
		case driver.Doc:
			return resultSet{}, false
		default:
			facts = append(facts, fmt.Sprintf("%s %v", strings.ReplaceAll(k, "_", " "), v))
		}
	}
	if field == "" {
		return resultSet{}, false
	}
	rs := list(x.Values[field].([]any))
	rs.notice = strings.Join(append([]string{field}, facts...), "; ")
	return rs, true
}

// list lays out an array: objects as a table, anything else as values.
func list(arr []any) resultSet {
	var docs []driver.Doc
	for _, e := range arr {
		d, ok := e.(driver.Doc)
		if !ok {
			rs := resultSet{cols: []driver.ResultColumn{col("value", driver.KindOther)}}
			for _, e := range arr {
				rs.rows = append(rs.rows, []any{cell(e)})
			}
			return rs
		}
		docs = append(docs, d)
	}
	rs := docsTable(docs, nil, nil)
	if len(rs.cols) == 0 {
		rs.cols = []driver.ResultColumn{col("value", driver.KindOther)}
	}
	return rs
}

func emit(sink driver.Sink, rs resultSet, opts driver.ExecOptions, start time.Time) error {
	if rs.notice != "" {
		if err := sink.Notice("info", rs.notice); err != nil {
			return err
		}
	}
	if rs.cols == nil {
		rs.cols = []driver.ResultColumn{col("response", driver.KindText)}
	}
	return driver.EmitRows(sink, rs.cols, rs.rows, opts.MaxRows, start)
}

// ---- explain, tasks and settings ---------------------------------------------------------

// Explain asks _explain which index a _find would use.
func (c *conn) Explain(ctx context.Context, _ driver.Scope, stmt string, _ bool) (*driver.Plan, error) {
	reqs, err := parseScript(stmt)
	if err != nil {
		return nil, err
	}
	if len(reqs) != 1 || reqs[0].method != "POST" || !strings.HasSuffix(reqs[0].endpoint(), "/_find") {
		return nil, errors.New("explain takes one Mango query, such as POST /orders/_find with its selector")
	}
	path := "/" + strings.TrimSuffix(reqs[0].endpoint(), "_find") + "_explain"
	var body any = map[string]any{}
	if reqs[0].body != nil {
		body = reqs[0].body
	}
	_, _, data, err := c.raw(ctx, "POST", path, body)
	if err != nil {
		return nil, mapError(err)
	}
	var reply struct {
		Index      mangoIndex      `json:"index"`
		Selector   json.RawMessage `json:"selector"`
		Limit      int64           `json:"limit"`
		Skip       int64           `json:"skip"`
		Fields     json.RawMessage `json:"fields"`
		Covering   bool            `json:"covering"`
		Candidates []struct {
			Index    mangoIndex `json:"index"`
			Analysis struct {
				Usable  bool `json:"usable"`
				Ranking int  `json:"ranking"`
				Reasons []struct {
					Name string `json:"name"`
				} `json:"reasons"`
			} `json:"analysis"`
		} `json:"index_candidates"`
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		return nil, err
	}
	used := &driver.PlanNode{Operation: "Index " + reply.Index.Type, Object: reply.Index.qualified(), Detail: indexFields(reply.Index.Def.Fields)}
	switch {
	case reply.Index.Name == "":
		used = &driver.PlanNode{Operation: "No usable index", Detail: "CouchDB refuses this query: no index holds every sort field and the fields it names. Add a Mango index on them."}
	case reply.Index.Type == "special":
		used.Detail = "every document, in _id order"
	}
	if reply.Covering {
		used.Props = map[string]string{"covering": "the index holds every field asked for"}
	}
	root := &driver.PlanNode{Operation: "Find", Detail: string(reply.Selector), Children: []*driver.PlanNode{used}}
	for _, cand := range reply.Candidates {
		var why []string
		for _, r := range cand.Analysis.Reasons {
			why = append(why, strings.ReplaceAll(r.Name, "_", " "))
		}
		n := &driver.PlanNode{Operation: "Not chosen", Object: cand.Index.qualified(), Detail: indexFields(cand.Index.Def.Fields)}
		if len(why) > 0 {
			n.Props = map[string]string{"why": strings.Join(why, ", ")}
		}
		root.Children = append(root.Children, n)
	}
	return &driver.Plan{Root: root, Raw: indent(data), Format: "json",
		Totals: map[string]any{"Index": reply.Index.qualified(), "Limit": reply.Limit, "Skip": reply.Skip}}, nil
}

type activeTask struct {
	PID           string  `json:"pid"`
	Type          string  `json:"type"`
	Node          string  `json:"node"`
	Database      string  `json:"database"`
	Design        string  `json:"design_document"`
	DocID         string  `json:"doc_id"`
	ReplicationID string  `json:"replication_id"`
	Source        string  `json:"source"`
	Target        string  `json:"target"`
	Progress      *int64  `json:"progress"`
	StartedOn     int64   `json:"started_on"`
	UpdatedOn     int64   `json:"updated_on"`
	ChangesDone   *int64  `json:"changes_done"`
	TotalChanges  *int64  `json:"total_changes"`
	Phase         *string `json:"phase"`
}

func (t activeTask) id() string {
	if t.ReplicationID != "" {
		return t.ReplicationID
	}
	return t.PID
}

// Processes lists active tasks: indexing, compaction, replication.
func (c *conn) Processes(ctx context.Context) (*driver.Result, error) {
	var tasks []activeTask
	if err := c.do(ctx, "GET", "/_active_tasks", nil, &tasks); err != nil {
		return nil, mapError(err)
	}
	res := &driver.Result{Columns: []driver.ResultColumn{col("id", driver.KindString), col("type", driver.KindString), col("database", driver.KindString),
		col("progress", driver.KindInt), col("seconds", driver.KindInt), col("detail", driver.KindText), col("node", driver.KindString)}, Rows: [][]any{}}
	for _, t := range tasks {
		var progress any
		switch {
		case t.Progress != nil:
			progress = *t.Progress
		case t.ChangesDone != nil && t.TotalChanges != nil && *t.TotalChanges > 0:
			progress = *t.ChangesDone * 100 / *t.TotalChanges
		}
		var detail []string
		if t.Design != "" {
			detail = append(detail, t.Design)
		}
		if t.Source != "" || t.Target != "" {
			detail = append(detail, t.Source+" → "+t.Target)
		}
		if t.DocID != "" {
			detail = append(detail, "document "+t.DocID)
		}
		if t.Phase != nil {
			detail = append(detail, *t.Phase)
		}
		db := t.Database
		if i := strings.LastIndex(db, "/"); strings.HasPrefix(db, "shards/") && i >= 0 {
			db, _, _ = strings.Cut(db[i+1:], ".")
		}
		res.Rows = append(res.Rows, []any{t.id(), t.Type, db, progress, max(0, time.Now().Unix()-t.StartedOn), strings.Join(detail, "; "), t.Node})
	}
	return res, nil
}

// KillProcess cancels a replication; CouchDB stops other tasks itself.
func (c *conn) KillProcess(ctx context.Context, id string) error {
	var tasks []activeTask
	if err := c.do(ctx, "GET", "/_active_tasks", nil, &tasks); err != nil {
		return mapError(err)
	}
	for _, t := range tasks {
		if t.id() != id {
			continue
		}
		if t.Type != "replication" {
			return fmt.Errorf("CouchDB can't stop a %s task; it ends by itself", strings.ReplaceAll(t.Type, "_", " "))
		}
		if t.DocID != "" {
			return fmt.Errorf("this replication runs from the document %s in _replicator: delete that document to stop it", t.DocID)
		}
		return mapError(c.do(ctx, "POST", "/_replicate", map[string]any{"replication_id": t.ReplicationID, "cancel": true}, nil))
	}
	return errors.New("the task has already finished")
}

// Variables shows the node's settings ("variables", admins' password hashes
// hidden) or its system figures ("status").
func (c *conn) Variables(ctx context.Context, kind string) (*driver.Result, error) {
	if kind == "status" {
		var sys map[string]any
		if err := c.do(ctx, "GET", "/_node/_local/_system", nil, &sys); err != nil {
			return nil, mapError(err)
		}
		res := &driver.Result{Columns: []driver.ResultColumn{col("name", driver.KindString), col("value", driver.KindText)}, Rows: [][]any{}}
		var flat func(prefix string, v any)
		flat = func(prefix string, v any) {
			if m, ok := v.(map[string]any); ok {
				names := make([]string, 0, len(m))
				for k := range m {
					names = append(names, k)
				}
				sort.Strings(names)
				for _, k := range names {
					flat(strings.TrimPrefix(prefix+"."+k, "."), m[k])
				}
				return
			}
			b, _ := json.Marshal(v)
			res.Rows = append(res.Rows, []any{prefix, strings.Trim(string(b), `"`)})
		}
		flat("", sys)
		return res, nil
	}
	var cfg map[string]map[string]string
	if err := c.do(ctx, "GET", "/_node/_local/_config", nil, &cfg); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403) {
			return nil, errors.New("only server admins can read CouchDB's settings")
		}
		return nil, mapError(err)
	}
	res := &driver.Result{Columns: []driver.ResultColumn{col("name", driver.KindString), col("value", driver.KindText), col("section", driver.KindString)}, Rows: [][]any{}}
	sections := make([]string, 0, len(cfg))
	for s := range cfg {
		sections = append(sections, s)
	}
	sort.Strings(sections)
	for _, s := range sections {
		keys := make([]string, 0, len(cfg[s]))
		for k := range cfg[s] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := cfg[s][k]
			if s == "admins" {
				v = "(password hash hidden)"
			}
			res.Rows = append(res.Rows, []any{s + "/" + k, v, s})
		}
	}
	return res, nil
}
