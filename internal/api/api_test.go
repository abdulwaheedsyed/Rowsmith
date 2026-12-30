package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"rowsmith/internal/auth"
	"rowsmith/internal/config"
	_ "rowsmith/internal/driver/sqlite"
	"rowsmith/internal/session"
	"rowsmith/internal/store"
	"rowsmith/internal/tunnel"
	"rowsmith/internal/vault"
)

// testAPI is a whole server over an empty workspace. Connections in tests
// are SQLite files, so nothing else has to run.
type testAPI struct {
	t      *testing.T
	server *Server
	store  *store.Store
	url    string
	dir    string // where SQLite connections find their files
}

type noHostKeys struct{}

func (noHostKeys) HostKeys(context.Context, string, int) ([]tunnel.KnownKey, error) { return nil, nil }

func newTestAPI(t *testing.T) *testAPI {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("ROWSMITH_SQLITE_DIR", dir)
	cfg := &config.Config{DataDir: t.TempDir(), BasePath: "/", Insecure: true, SessionIdle: time.Hour, SessionAbsolute: time.Hour, MaxUpload: 1 << 20}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	v, err := vault.New(vault.GenerateKey())
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	tunnels := tunnel.NewManager(noHostKeys{}, log)
	sessions := session.New(st, v, tunnels, log)
	s := New(Deps{Config: cfg, Store: st, Vault: v, Sessions: sessions, Tunnels: tunnels, Log: log})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(func() {
		srv.Close()
		s.StopMigrations()
		sessions.Shutdown()
		st.Close()
	})
	return &testAPI{t: t, server: s, store: st, url: srv.URL, dir: dir}
}

// person is someone signed in.
type person struct {
	*testAPI
	id, token string
}

func (a *testAPI) signIn(name string, role store.Role) *person {
	a.t.Helper()
	ctx, now := context.Background(), time.Now().UnixMilli()
	if err := a.store.CreateUser(ctx, &store.User{ID: name, Email: name + "@example.com", Name: name, PasswordHash: "x", Role: role}); err != nil {
		a.t.Fatal(err)
	}
	token := "token-of-" + name
	if err := a.store.CreateSession(ctx, &store.Session{IDHash: auth.HashToken(token), UserID: name, CSRF: "csrf", Stage: store.StageFull,
		CreatedAt: now, LastSeenAt: now, ExpiresAt: now + time.Hour.Milliseconds()}); err != nil {
		a.t.Fatal(err)
	}
	return &person{testAPI: a, id: name, token: token}
}

// call makes a request, checks its status and returns the raw reply,
// decoded into out when that isn't nil.
func (p *person) call(method, path string, body any, status int, out any) string {
	p.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			p.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, p.url+"/api/"+path, rd)
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", "csrf")
	req.AddCookie(&http.Cookie{Name: p.server.cookieName, Value: p.token})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != status {
		p.t.Fatalf("%s %s: status %d, want %d: %s", method, path, resp.StatusCode, status, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			p.t.Fatalf("%s %s: %v in %s", method, path, err, raw)
		}
	}
	return string(raw)
}

// file runs statements on a SQLite file, behind Rowsmith's back.
func (a *testAPI) file(name string, stmts ...string) {
	a.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(a.dir, name)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		a.t.Fatal(err)
	}
	defer db.Close()
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			a.t.Fatalf("%s: %v in %s", name, err, q)
		}
	}
}

// count returns how many rows a table of a SQLite file has, or -1 without one.
func (a *testAPI) count(name, table string) int {
	a.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(a.dir, name)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		a.t.Fatal(err)
	}
	defer db.Close()
	n := -1
	_ = db.QueryRow(`SELECT COUNT(*) FROM "` + table + `"`).Scan(&n)
	return n
}

// connect saves a connection to a SQLite file.
func (p *person) connect(name, file, environment string) string {
	p.t.Helper()
	var c struct{ ID string }
	p.call("POST", "connections", map[string]any{"name": name, "driver": "sqlite", "environment": environment,
		"params": map[string]any{"file": file, "create": true}}, 201, &c)
	return c.ID
}
