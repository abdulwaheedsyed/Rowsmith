package couchdb

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"rowsmith/internal/driver"
)

// request is one console request in Dev Tools syntax:
//
//	POST /orders/_find
//	{ "selector": { "status": "paid" } }
type request struct {
	method, path string
	body         []byte
	text         string
	start        int
	line         int
}

var methodLine = regexp.MustCompile(`^(?i)(GET|POST|PUT|DELETE|HEAD|COPY)\s+(\S+)\s*$`)

// SyntaxError reports where a script stops parsing.
type SyntaxError struct {
	Line int
	Msg  string
}

func (e *SyntaxError) Error() string { return fmt.Sprintf("line %d: %s", e.Line, e.Msg) }

// tripleQuoted turns """multi-line strings""" (map functions) into JSON strings.
var tripleQuoted = regexp.MustCompile(`(?s)"""(.*?)"""`)

func parseScript(script string) ([]request, error) {
	var out []request
	var cur *request
	var body []string
	bodyLine := 0
	flush := func(end int) error {
		if cur == nil {
			return nil
		}
		cur.text = strings.TrimRight(script[cur.start:end], " \t\r\n")
		text := strings.TrimSpace(strings.Join(body, ""))
		text = tripleQuoted.ReplaceAllStringFunc(text, func(m string) string {
			b, _ := json.Marshal(m[3 : len(m)-3])
			return string(b)
		})
		if text != "" {
			var v json.RawMessage
			dec := json.NewDecoder(strings.NewReader(text))
			if err := dec.Decode(&v); err != nil {
				return &SyntaxError{Line: bodyLine, Msg: "the body is not valid JSON: " + err.Error()}
			}
			if dec.More() {
				return &SyntaxError{Line: bodyLine, Msg: "the body must be one JSON value; put a blank line and a method before the next request"}
			}
			var b bytes.Buffer
			json.Compact(&b, v)
			cur.body = b.Bytes()
		}
		out = append(out, *cur)
		cur, body = nil, nil
		return nil
	}
	offset := 0
	inTriple := false
	for i, line := range strings.SplitAfter(script, "\n") {
		trimmed := strings.TrimSpace(line)
		if inTriple {
			body = append(body, line)
			inTriple = strings.Count(line, `"""`)%2 == 0
		} else if m := methodLine.FindStringSubmatch(trimmed); m != nil {
			if err := flush(offset); err != nil {
				return nil, err
			}
			cur = &request{method: strings.ToUpper(m[1]), path: m[2], start: offset + strings.Index(line, strings.TrimLeft(line, " \t")), line: i + 1}
			bodyLine = i + 2
		} else if cur == nil {
			if trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, "//") {
				return nil, &SyntaxError{Line: i + 1, Msg: "expected a request such as GET /orders/_all_docs"}
			}
		} else if !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, "//") {
			body = append(body, line)
			inTriple = strings.Count(line, `"""`)%2 == 1
		}
		offset += len(line)
	}
	if err := flush(len(script)); err != nil {
		return nil, err
	}
	return out, nil
}

// endpoint is the path without its query string and leading slash.
func (r request) endpoint() string {
	p, _, _ := strings.Cut(r.path, "?")
	return strings.Trim(p, "/")
}

// segments splits the endpoint, keeping each part's escapes.
func (r request) segments() []string {
	ep := r.endpoint()
	if ep == "" {
		return nil
	}
	return strings.Split(ep, "/")
}

// readEndpoints answer POST without changing anything.
var readEndpoints = []string{"_find", "_explain", "_all_docs", "_design_docs", "_local_docs", "_dbs_info", "_bulk_get", "_revs_diff", "_missing_revs", "_view", "_all_dbs"}

func (r request) kind() driver.StatementKind {
	switch r.method {
	case "GET", "HEAD":
		return driver.StmtRead
	}
	segs := r.segments()
	if r.method == "POST" {
		for _, s := range segs {
			for _, e := range readEndpoints {
				if s == e {
					return driver.StmtRead
				}
			}
		}
	}
	ep := r.endpoint()
	switch {
	case len(segs) >= 1 && (segs[0] == "_users" || strings.HasPrefix(segs[0], "_node") && strings.Contains(ep, "_config/admins")):
		return driver.StmtDCL
	case len(segs) == 2 && segs[1] == "_security":
		return driver.StmtDCL
	case len(segs) == 1 && !strings.HasPrefix(segs[0], "_") && (r.method == "PUT" || r.method == "DELETE"):
		return driver.StmtDDL // a database
	case len(segs) >= 2 && (segs[1] == "_design" || segs[1] == "_index"):
		return driver.StmtDDL
	case strings.Contains(ep, "_config"):
		return driver.StmtDDL
	}
	return driver.StmtWrite
}

func (r request) danger(k driver.StatementKind) driver.Danger {
	segs := r.segments()
	switch {
	case k == driver.StmtRead:
		return driver.Danger{}
	case r.method == "DELETE" && len(segs) == 1:
		return driver.Danger{Level: "destructive", Reason: "deletes the database and all its documents"}
	case len(segs) == 2 && segs[1] == "_purge":
		return driver.Danger{Level: "destructive", Reason: "purges documents and their history for good"}
	case len(segs) == 2 && segs[1] == "_bulk_docs":
		return driver.Danger{Level: "caution", Reason: "writes or deletes many documents"}
	case k == driver.StmtDCL:
		return driver.Danger{Level: "caution", Reason: "changes users and permissions"}
	case k == driver.StmtDDL:
		return driver.Danger{Level: "caution", Reason: "changes databases, design documents, indexes or settings"}
	}
	return driver.Danger{Level: "caution", Reason: "modifies data"}
}

// SplitScript implements driver.ScriptSplitter for the console language.
func (couchDriver) SplitScript(script string) ([]driver.ScriptStatement, error) {
	reqs, err := parseScript(script)
	if err != nil {
		return nil, err
	}
	out := make([]driver.ScriptStatement, len(reqs))
	for i, r := range reqs {
		k := r.kind()
		out[i] = driver.ScriptStatement{SQL: r.text, Start: r.start, End: r.start + len(r.text), Line: r.line, Kind: k, Danger: r.danger(k)}
	}
	return out, nil
}

func (c *conn) Classify(stmt string) driver.StatementKind {
	reqs, err := parseScript(stmt)
	if err != nil || len(reqs) == 0 {
		return driver.StmtUnknown
	}
	return reqs[0].kind()
}
