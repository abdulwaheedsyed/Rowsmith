// Package couchdb implements the Apache CouchDB driver over its HTTP API,
// which IBM Cloudant shares: databases with their design documents, views
// and Mango indexes; a grid that pages through _all_docs or a Mango _find
// and edits documents checked against their _rev; a console in Dev Tools
// syntax; _explain as plans; active tasks as processes; and node settings.
package couchdb

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"rowsmith/internal/driver"
)

type couchDriver struct{}

func init() { driver.Register(couchDriver{}) }

var kinds = []driver.KindInfo{
	{Kind: "table", Label: "Databases", Icon: "table", Browse: true, Children: true},
	{Kind: "system", Label: "System databases", Icon: "table", Browse: true, Children: true},
	{Kind: "view", Label: "Views", Icon: "view", Browse: true},
	{Kind: "design", Label: "Design documents", Icon: "routine"},
	{Kind: "index", Label: "Mango indexes", Icon: "index"},
}

// fieldTypes are the value types documents hold, offered as hints.
var fieldTypes = []string{"string", "integer", "number", "boolean", "object", "array"}

const iamTokenURL = "https://iam.cloud.ibm.com/identity/token"

func (couchDriver) Info() driver.Info {
	fields := []driver.Field{
		{Key: "host", Label: "Host", Type: driver.FieldText, Required: true, Placeholder: "couch.example.com", Span: 4},
		{Key: "port", Label: "Port", Type: driver.FieldNumber, Default: 5984, Span: 2},
		{Key: "auth", Label: "Sign in with", Type: driver.FieldSelect, Default: "basic", Section: "auth", Options: []driver.Option{
			{Value: "basic", Label: "User and password"}, {Value: "iam", Label: "IBM Cloud IAM API key (Cloudant)"}, {Value: "none", Label: "Nothing"}}},
		{Key: "user", Label: "User", Type: driver.FieldText, Section: "auth", Span: 3, Placeholder: "admin", ShowIf: map[string][]string{"auth": {"basic"}}},
		{Key: "password", Label: "Password", Type: driver.FieldPassword, Secret: true, Section: "auth", Span: 3, ShowIf: map[string][]string{"auth": {"basic"}}},
		{Key: "apiKey", Label: "API key", Type: driver.FieldPassword, Secret: true, Section: "auth", ShowIf: map[string][]string{"auth": {"iam"}},
			Help: "An IBM Cloud API key or a Cloudant service credential's apikey. Cloudant listens on port 443: set TLS to Verify full."},
		{Key: "iamURL", Label: "IAM token URL", Type: driver.FieldText, Section: "advanced", Placeholder: iamTokenURL, ShowIf: map[string][]string{"auth": {"iam"}},
			Help: "Where the API key is exchanged for a token. Rowsmith reaches it directly, not through the SSH tunnel."},
		{Key: "databases", Label: "Databases", Type: driver.FieldText, Placeholder: "optional — every database is listed",
			Help: "CouchDB 3 lets only server admins list all databases. Other users can name theirs here, separated by commas."},
		{Key: "pathPrefix", Label: "Path prefix", Type: driver.FieldText, Section: "advanced", Placeholder: "/",
			Help: "For a server behind a proxy at a sub-path."},
	}
	fields = append(fields, driver.TLSFields("disable")...)
	fields = append(fields, driver.Field{Key: "timeout", Label: "Request timeout (seconds)", Type: driver.FieldNumber, Default: 60, Section: "advanced", Span: 3})
	return driver.Info{
		ID: "couchdb", Name: "CouchDB", Order: 61, Description: "Apache CouchDB 3, and IBM Cloudant",
		Dialect: "couchdb", DefaultPort: 5984, SSH: true, QuoteChar: "",
		Fields: fields,
		Caps:   driver.Caps{Documents: true, EditRows: true, DDL: true, Explain: true, Processes: true, Variables: true},
		Kinds:  kinds, Types: fieldTypes,
		Levels: &driver.Levels{Table: "database"},
		Ports:  []driver.PortRule{{When: map[string][]string{"auth": {"iam"}}, Port: 443}},
		Design: &driver.TableDesign{
			Indexes: true,
			Options: []driver.Field{{Key: "partitioned", Label: "Partitioned", Type: driver.FieldBool, Span: 3,
				Help: "Documents are grouped by the part of their _id before a colon (sensor-1:reading-7); set only when the database is created."}},
			Note: "Documents take any fields, so a database has no columns to design: add Mango indexes for the fields you filter and sort by. Mango indexes speed up queries but don't make values unique.",
		},
	}
}

type conn struct {
	base     string // scheme://host:port[/prefix]
	hc       *http.Client
	auth     authorizer
	ro       bool
	product  string // CouchDB or Cloudant
	version  string
	vendor   string
	features []string
	user     string
	roles    []string
	listed   []string // databases named in the connection, when the user can't list them
	shapes   shapeCache
}

// hostURL reads a host given as a URL (https://account.cloudant.com/),
// returning the bare host, the port it names and whether it asked for TLS.
func hostURL(host string) (h string, port int, https bool) {
	if i := strings.Index(host, "://"); i > 0 {
		https = strings.EqualFold(host[:i], "https")
		host = host[i+3:]
	}
	if i := strings.IndexAny(host, "/?#"); i >= 0 {
		host = host[:i]
	}
	if i := strings.LastIndex(host, "@"); i >= 0 {
		host = host[i+1:]
	}
	if hh, p, err := net.SplitHostPort(host); err == nil {
		host = hh
		port, _ = strconv.Atoi(p)
	}
	return host, port, https
}

// pickPort chooses between the Port field and a host given as a URL: a
// port in the URL wins over the default, and an https:// URL without one
// (https://acme.cloudant.com) means 443, as it would in a browser.
func pickPort(field, inURL int, https bool) int {
	switch {
	case inURL != 0 && field == 5984:
		return inURL
	case inURL == 0 && https && field == 5984:
		return 443
	}
	return field
}

func (couchDriver) Open(ctx context.Context, p driver.OpenParams) (driver.Conn, error) {
	raw, port := driver.HostPort(p, 5984)
	host, urlPort, https := hostURL(raw)
	if host == "" {
		return nil, errors.New("host is required")
	}
	port = pickPort(port, urlPort, https)
	if https && (p.String("tls") == "" || p.String("tls") == "disable") {
		// A host given as https://… asks for TLS.
		params := maps.Clone(p.Params)
		params["tls"] = "verify-full"
		p.Params = params
	}
	tc, err := driver.TLSConfig(p, host)
	if err != nil {
		return nil, err
	}
	scheme := "http"
	if tc != nil {
		scheme = "https"
	}
	tr := &http.Transport{TLSClientConfig: tc, MaxIdleConnsPerHost: 8, IdleConnTimeout: 90 * time.Second, ForceAttemptHTTP2: tc != nil}
	if p.Dial != nil {
		dial := p.Dial
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) { return dial(ctx, network, addr) }
	}
	timeout := time.Duration(p.Int("timeout", 60)) * time.Second
	c := &conn{
		base: strings.TrimSuffix(scheme+"://"+net.JoinHostPort(host, strconv.Itoa(port))+"/"+strings.Trim(strings.TrimSpace(p.String("pathPrefix")), "/"), "/"),
		hc:   &http.Client{Transport: tr, Timeout: timeout},
		ro:   p.ReadOnly,
	}
	for _, n := range strings.Split(p.String("databases"), ",") {
		if n = strings.TrimSpace(n); n != "" {
			c.listed = append(c.listed, n)
		}
	}
	switch p.String("auth") {
	case "", "basic":
		if u := strings.TrimSpace(p.String("user")); u != "" {
			c.auth = staticAuth("Basic " + base64.StdEncoding.EncodeToString([]byte(u+":"+p.Secret("password"))))
		}
	case "iam":
		key := strings.TrimSpace(p.Secret("apiKey"))
		if key == "" {
			return nil, errors.New("enter the IBM Cloud API key")
		}
		tokenURL := strings.TrimSpace(p.String("iamURL"))
		if tokenURL == "" {
			tokenURL = iamTokenURL
		}
		c.auth = &iamAuth{url: tokenURL, key: key, hc: &http.Client{Timeout: 30 * time.Second}}
	}
	var root struct {
		CouchDB  string   `json:"couchdb"`
		Version  string   `json:"version"`
		Features []string `json:"features"`
		Vendor   struct {
			Name string `json:"name"`
		} `json:"vendor"`
	}
	if err := c.do(ctx, "GET", "/", nil, &root); err != nil {
		return nil, err
	}
	if root.CouchDB == "" {
		return nil, fmt.Errorf("%s does not answer like CouchDB", host)
	}
	c.version, c.vendor, c.features = root.Version, root.Vendor.Name, root.Features
	c.product = "CouchDB"
	if strings.Contains(strings.ToLower(c.vendor), "cloudant") {
		c.product = "Cloudant"
	}
	var sess struct {
		UserCtx struct {
			Name  *string  `json:"name"`
			Roles []string `json:"roles"`
		} `json:"userCtx"`
	}
	if err := c.do(ctx, "GET", "/_session", nil, &sess); err == nil {
		if sess.UserCtx.Name != nil {
			c.user = *sess.UserCtx.Name
		}
		c.roles = sess.UserCtx.Roles
	} else if ae := (*apiError)(nil); errors.As(err, &ae) && ae.Status == 401 {
		return nil, err
	}
	return c, nil
}

func (c *conn) Close() error {
	c.hc.CloseIdleConnections()
	return nil
}

func (c *conn) Ping(ctx context.Context) error { return c.do(ctx, "GET", "/_up", nil, nil) }

// ---- requests ---------------------------------------------------------------------

// apiError is an error reply: {"error": "conflict", "reason": "Document update conflict."}.
type apiError struct {
	Status int
	Code   string
	Reason string
	Body   string
}

func (e *apiError) Error() string {
	switch {
	case e.Reason != "":
		return e.Reason
	case e.Code != "":
		return e.Code
	case e.Body != "":
		return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

func replyError(status int, data []byte) error {
	e := &apiError{Status: status}
	var r struct {
		Error  any    `json:"error"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal(data, &r) == nil && r.Error != nil {
		e.Code, _ = r.Error.(string)
		e.Reason = r.Reason
		if e.Code == "" {
			b, _ := json.Marshal(r.Error)
			e.Code = string(b)
		}
	} else {
		e.Body = strings.TrimSpace(string(data))
		if len(e.Body) > 300 {
			e.Body = e.Body[:300] + "…"
		}
	}
	switch status {
	case 401:
		e.Reason = strings.TrimSpace("Sign-in failed: check the user and password or API key. " + e.Reason)
	case 403:
		if e.Reason == "" {
			e.Reason = "Not allowed for this user"
		}
	}
	return e
}

// raw sends a request and returns the reply's status, headers and body;
// replies of 400 and above become errors. body is JSON bytes or a value to
// encode as JSON. A rejected IAM token is renewed and the request tried once
// more.
func (c *conn) raw(ctx context.Context, method, path string, body any) (int, http.Header, []byte, error) {
	var enc []byte
	switch b := body.(type) {
	case nil:
	case []byte:
		enc = b
	default:
		var err error
		if enc, err = json.Marshal(b); err != nil {
			return 0, nil, nil, err
		}
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	for attempt := 0; ; attempt++ {
		var rd io.Reader
		if enc != nil {
			rd = bytes.NewReader(enc)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
		if err != nil {
			return 0, nil, nil, err
		}
		if enc != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "application/json")
		if c.auth != nil {
			h, err := c.auth.header(ctx)
			if err != nil {
				return 0, nil, nil, err
			}
			req.Header.Set("Authorization", h)
		}
		resp, err := c.hc.Do(req)
		if err != nil {
			var ue *url.Error
			if errors.As(err, &ue) && ue.Timeout() {
				return 0, nil, nil, fmt.Errorf("the request timed out: %w", err)
			}
			return 0, nil, nil, err
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 512<<20))
		resp.Body.Close()
		if err != nil {
			return resp.StatusCode, resp.Header, nil, err
		}
		if resp.StatusCode == 401 && attempt == 0 && c.auth != nil && c.auth.renewable() {
			c.auth.invalidate()
			continue
		}
		if resp.StatusCode >= 400 {
			return resp.StatusCode, resp.Header, data, replyError(resp.StatusCode, data)
		}
		return resp.StatusCode, resp.Header, data, nil
	}
}

// do sends a request and decodes a JSON reply into out, numbers kept exact.
func (c *conn) do(ctx context.Context, method, path string, body, out any) error {
	_, _, data, err := c.raw(ctx, method, path, body)
	if err != nil || out == nil || len(data) == 0 {
		return err
	}
	return decode(data, out)
}

func decode(data []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(out)
}

// escDB escapes a database name for a path: / becomes %2F, and + is kept
// from turning into a space.
func escDB(name string) string {
	return strings.ReplaceAll(url.PathEscape(name), "+", "%2B")
}

// escID escapes a document id; design and local documents keep their
// prefix's slash.
func escID(id string) string {
	for _, p := range []string{"_design/", "_local/"} {
		if strings.HasPrefix(id, p) {
			return p + escDB(id[len(p):])
		}
	}
	return escDB(id)
}

func docPath(db, id string) string { return "/" + escDB(db) + "/" + escID(id) }

func mapError(err error) error {
	var ae *apiError
	if errors.As(err, &ae) {
		return &driver.QueryError{Message: ae.Error(), Code: ae.Code}
	}
	return err
}

// notFound says whether err is a 404.
func notFound(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == 404
}

// ---- server -----------------------------------------------------------------------

func (c *conn) Server(ctx context.Context) (*driver.ServerInfo, error) {
	info := &driver.ServerInfo{Product: c.product, Version: c.version, User: c.user, Extras: map[string]string{}}
	if c.vendor != "" {
		info.Extras["Vendor"] = c.vendor
	}
	if len(c.roles) > 0 {
		info.Extras["Roles"] = strings.Join(c.roles, ", ")
	}
	if len(c.features) > 0 {
		info.Extras["Features"] = strings.Join(c.features, ", ")
	}
	var m struct {
		AllNodes []string `json:"all_nodes"`
	}
	if c.do(ctx, "GET", "/_membership", nil, &m) == nil && len(m.AllNodes) > 0 {
		info.Extras["Nodes"] = strconv.Itoa(len(m.AllNodes))
	}
	if c.ro {
		info.Extras["Session"] = "read-only"
	}
	return info, nil
}

func (c *conn) Databases(context.Context) ([]driver.Database, error)     { return nil, nil }
func (c *conn) Schemas(context.Context, string) ([]driver.Schema, error) { return nil, nil }
