package api

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"rowsmith/internal/migrate"
	"rowsmith/internal/store"
)

type planReply struct {
	Plan    *migrate.Plan
	Changes []migrate.Change
}

type sideReply struct{ ConnectionID, Name, Engine, Database, Schema, State string }

type templateReply struct {
	ID, Name, Description, Visibility, OwnerID, OwnerName string
	Source, Target                                        sideReply
	Tables                                                int
	NewTables, CanEdit, CanRun                            bool
	LastRun                                               *struct{ ID, Status string }
}

type errorReply struct {
	Error struct {
		Message, Code string
		Detail        struct{ Reason, Name string }
	}
}

// shop is a workspace with a source of three tables, an empty target, and a
// template that copies two of the tables with a rename and a changed type.
type shop struct {
	*testAPI
	ann      *person
	src, dst string
	tpl      templateReply
}

func newShop(t *testing.T, existing string) *shop {
	t.Helper()
	a := newTestAPI(t)
	x := &shop{testAPI: a, ann: a.signIn("ann", store.RoleMember)}
	a.file("shop.db", `CREATE TABLE customers (id INTEGER PRIMARY KEY, name TEXT NOT NULL, notes TEXT)`,
		`CREATE TABLE orders (id INTEGER PRIMARY KEY, customer_id INTEGER REFERENCES customers (id), total INTEGER NOT NULL)`,
		`CREATE TABLE secret_log (id INTEGER PRIMARY KEY, line TEXT)`,
		`INSERT INTO customers VALUES (1, 'Ada', 'x'), (2, 'Grace', NULL)`, `INSERT INTO orders VALUES (1, 1, 10), (2, 2, 20), (3, 2, 30)`)
	a.file("copy.db", `CREATE TABLE unrelated (id INTEGER PRIMARY KEY)`)
	x.src, x.dst = x.ann.connect("Shop", "shop.db", "development"), x.ann.connect("Copy", "copy.db", "development")
	p := x.plan(existing)
	x.ann.call("POST", "migration-templates", map[string]any{"name": "  Monthly copy ", "description": "For the report", "source": x.end(x.src), "target": x.end(x.dst), "plan": p}, 201, &x.tpl)
	return x
}

func (x *shop) end(id string) map[string]any { return map[string]any{"connectionId": id} }

func (x *shop) plan(existing string) *migrate.Plan {
	x.t.Helper()
	var r planReply
	x.ann.call("POST", "migrations/plan", map[string]any{"source": x.end(x.src), "target": x.end(x.dst),
		"options": map[string]any{"data": true, "indexes": true, "foreignKeys": true, "existing": existing}}, 200, &r)
	for _, t := range r.Plan.Tables {
		switch t.Source.Name {
		case "customers":
			t.Target = "clients"
			t.Columns[1].Target, t.Columns[1].Type = "full_name", "VARCHAR(80)"
		case "secret_log":
			t.Include = false
		}
	}
	return r.Plan
}

func (x *shop) path(rest string) string { return "migration-templates/" + x.tpl.ID + rest }

// wait follows a run to its end.
func (p *person) wait(id string) store.Migration {
	p.t.Helper()
	for range 200 {
		var m store.Migration
		p.call("GET", "migrations/"+id, nil, 200, &m)
		if m.Status != "running" {
			return m
		}
		time.Sleep(25 * time.Millisecond)
	}
	p.t.Fatal("the run didn't finish")
	return store.Migration{}
}

func table(p *migrate.Plan, name string) *migrate.TablePlan {
	for _, t := range p.Tables {
		if t.Source.Name == name {
			return t
		}
	}
	return nil
}

func TestTemplateSaveAndOpen(t *testing.T) {
	x := newShop(t, "replace")
	want := templateReply{ID: x.tpl.ID, Name: "Monthly copy", Description: "For the report", Visibility: "private", OwnerID: "ann", OwnerName: "ann",
		Source: sideReply{ConnectionID: x.src, Name: "Shop", Engine: "sqlite", State: "ok"}, Target: sideReply{ConnectionID: x.dst, Name: "Copy", Engine: "sqlite", State: "ok"},
		Tables: 2, CanEdit: true, CanRun: true}
	if x.tpl != want {
		t.Fatalf("saved %+v\nwant %+v", x.tpl, want)
	}
	var list []templateReply
	raw := x.ann.call("GET", "migration-templates", nil, 200, &list)
	if len(list) != 1 || list[0] != want {
		t.Fatalf("listed %+v", list)
	}
	if strings.Contains(raw, "clients") || strings.Contains(raw, "choices") {
		t.Fatalf("the list carries the choices: %s", raw)
	}
	var r planReply
	x.ann.call("POST", x.path("/plan"), map[string]any{}, 200, &r)
	c := table(r.Plan, "customers")
	if len(r.Changes) != 0 || c.Target != "clients" || c.Columns[1].Target != "full_name" || c.Columns[1].Type != "VARCHAR(80)" ||
		table(r.Plan, "secret_log").Include || r.Plan.Options.Existing != "replace" {
		t.Fatalf("opened with changes %v and %+v", r.Changes, c)
	}
}

func TestTemplateSaveChecks(t *testing.T) {
	x := newShop(t, "fail")
	body := func(name string, dst string, edit func(p *migrate.Plan)) map[string]any {
		p := x.plan("fail")
		if edit != nil {
			edit(p)
		}
		return map[string]any{"name": name, "source": x.end(x.src), "target": x.end(dst), "plan": p}
	}
	x.ann.call("POST", "migration-templates", body(" ", x.dst, nil), 400, nil)
	x.ann.call("POST", "migration-templates", body(strings.Repeat("x", 201), x.dst, nil), 400, nil)
	x.ann.call("POST", "migration-templates", body(strings.Repeat("ن", 200), x.dst, nil), 201, nil)
	x.ann.call("POST", "migration-templates", body("Same", x.src, nil), 400, nil)
	x.ann.call("POST", "migration-templates", body("Nothing", x.dst, func(p *migrate.Plan) {
		for _, t := range p.Tables {
			t.Include = false
		}
	}), 400, nil)
	x.ann.call("POST", "migration-templates", body("Bad type", x.dst, func(p *migrate.Plan) { p.Tables[0].Columns[1].Type = "TEXT); DROP TABLE x" }), 400, nil)
	x.ann.call("POST", "migration-templates", body("Gone", "no-such-connection", nil), 404, nil)
	x.ann.call("POST", "migration-templates", map[string]any{"name": "No plan"}, 400, nil)
}

func TestTemplateChangedSource(t *testing.T) {
	x := newShop(t, "replace")
	x.file("shop.db", `ALTER TABLE customers DROP COLUMN notes`, `ALTER TABLE customers ADD COLUMN email TEXT`, `DROP TABLE orders`,
		`CREATE TABLE refunds (id INTEGER PRIMARY KEY)`)
	var r planReply
	x.ann.call("POST", x.path("/plan"), map[string]any{}, 200, &r)
	got := map[string]migrate.Change{}
	for _, c := range r.Changes {
		got[c.Kind+" "+c.Table+" "+c.Name] = c
	}
	if len(got) != 4 || got["table_missing orders "].Included || got["table_new refunds "].Included || !got["column_new customers email"].Included ||
		got["column_missing customers notes"].Table == "" || got["table_missing orders "].Table == "" || got["table_new refunds "].Table == "" {
		t.Fatalf("changes: %+v", r.Changes)
	}
	if c := table(r.Plan, "customers"); c.Target != "clients" || !c.Include || table(r.Plan, "refunds").Include {
		t.Fatalf("plan: %+v", c)
	}
	// A template can ask for tables added later.
	x.ann.call("PATCH", x.path(""), map[string]any{"newTables": true}, 200, nil)
	x.ann.call("POST", x.path("/plan"), map[string]any{}, 200, &r)
	if !table(r.Plan, "refunds").Include {
		t.Fatal("the new table was left out")
	}
	// Run now stops at a changed source.
	var e errorReply
	x.ann.call("POST", x.path("/run"), map[string]any{}, 409, &e)
	if e.Error.Code != "review_required" || e.Error.Detail.Reason != "changed" {
		t.Fatalf("run now: %+v", e)
	}
	if x.count("copy.db", "clients") != -1 {
		t.Fatal("something was copied")
	}
	// Saving the reviewed plan accepts the source as it is.
	x.ann.call("PATCH", x.path(""), map[string]any{"source": x.end(x.src), "target": x.end(x.dst), "plan": r.Plan}, 200, &x.tpl)
	if x.tpl.Tables != 2 || x.tpl.Name != "Monthly copy" || !x.tpl.NewTables {
		t.Fatalf("updated: %+v", x.tpl)
	}
	x.ann.call("POST", x.path("/plan"), map[string]any{}, 200, &r)
	if len(r.Changes) != 0 {
		t.Fatalf("changes after updating: %+v", r.Changes)
	}
}

func TestTemplateRunNow(t *testing.T) {
	x := newShop(t, "fail")
	var started struct{ ID string }
	x.ann.call("POST", x.path("/run"), map[string]any{}, 202, &started)
	m := x.ann.wait(started.ID)
	if m.Status != "done" || m.TemplateID != x.tpl.ID || m.TemplateName != "Monthly copy" {
		t.Fatalf("run: %+v", m)
	}
	if x.count("copy.db", "clients") != 2 || x.count("copy.db", "orders") != 3 || x.count("copy.db", "secret_log") != -1 {
		t.Fatal("the copy is wrong")
	}
	x.ann.call("GET", x.path(""), nil, 200, &x.tpl)
	if x.tpl.LastRun == nil || x.tpl.LastRun.ID != started.ID || x.tpl.LastRun.Status != "done" {
		t.Fatalf("last run: %+v", x.tpl.LastRun)
	}
	// Admins see everyone's runs, but not what someone calls a private template.
	adam := x.signIn("adam", store.RoleAdmin)
	for _, path := range []string{"migrations/" + started.ID, "migrations?all=1"} {
		if raw := adam.call("GET", path, nil, 200, nil); strings.Contains(raw, "Monthly copy") || strings.Contains(raw, x.tpl.ID) {
			t.Fatalf("%s shows an admin a private template: %s", path, raw)
		}
	}
	// The first run made the tables, so with "Stop" the second needs a look.
	var e errorReply
	x.ann.call("POST", x.path("/run"), map[string]any{}, 409, &e)
	if e.Error.Code != "review_required" || e.Error.Detail.Reason != "exists" {
		t.Fatalf("second run: %+v", e)
	}
}

func TestTemplateRunNowNeedsConfirmation(t *testing.T) {
	x := newShop(t, "replace")
	run := func(status int) (e errorReply) {
		x.ann.call("POST", x.path("/run"), map[string]any{}, status, &e)
		return e
	}
	// Nothing to replace yet, so nothing to confirm.
	var started struct{ ID string }
	x.ann.call("POST", x.path("/run"), map[string]any{}, 202, &started)
	x.ann.wait(started.ID)
	if e := run(409); e.Error.Code != "review_required" || e.Error.Detail.Reason != "confirm" {
		t.Fatalf("replacing tables: %+v", e)
	}
	x.ann.call("PATCH", "connections/"+x.dst, map[string]any{"environment": "production"}, 200, nil)
	x.file("copy.db", `DROP TABLE orders`, `DROP TABLE clients`)
	if e := run(409); e.Error.Code != "review_required" || e.Error.Detail.Reason != "confirm" {
		t.Fatalf("a production target: %+v", e)
	}
	// The review's own start asks for the name, as for any migration.
	var r planReply
	x.ann.call("POST", x.path("/plan"), map[string]any{}, 200, &r)
	start := map[string]any{"source": x.end(x.src), "target": x.end(x.dst), "plan": r.Plan, "template": x.tpl.ID}
	var e errorReply
	x.ann.call("POST", "migrations", start, 409, &e)
	if e.Error.Code != "confirm_required" || e.Error.Detail.Name != "Copy" {
		t.Fatalf("start: %+v", e)
	}
	start["confirm"] = "Copy"
	x.ann.call("POST", "migrations", start, 202, &started)
	if m := x.ann.wait(started.ID); m.Status != "done" || m.TemplateID != x.tpl.ID {
		t.Fatalf("run: %+v", m)
	}
}

func TestTemplateManaging(t *testing.T) {
	x := newShop(t, "fail")
	x.ann.call("PATCH", x.path(""), map[string]any{"name": ""}, 400, nil)
	x.ann.call("PATCH", x.path(""), map[string]any{"name": "Renamed", "description": "", "visibility": "team"}, 200, &x.tpl)
	if x.tpl.Name != "Renamed" || x.tpl.Description != "" || x.tpl.Visibility != "team" || x.tpl.Tables != 2 {
		t.Fatalf("renamed: %+v", x.tpl)
	}
	var cp templateReply
	x.ann.call("POST", x.path("/duplicate"), map[string]any{}, 201, &cp)
	if cp.ID == x.tpl.ID || cp.Name != "Renamed (copy)" || cp.Visibility != "private" || cp.Tables != 2 {
		t.Fatalf("copy: %+v", cp)
	}
	x.ann.call("DELETE", x.path(""), nil, 200, nil)
	x.ann.call("GET", x.path(""), nil, 404, nil)
	x.ann.call("POST", x.path("/run"), map[string]any{}, 404, nil)
	var r planReply
	x.ann.call("POST", "migration-templates/"+cp.ID+"/plan", map[string]any{}, 200, &r)
	if table(r.Plan, "customers").Target != "clients" {
		t.Fatal("the copy lost the choices")
	}
	// A template deleted while its plan is being reviewed doesn't stop the run.
	var started struct{ ID string }
	x.ann.call("POST", "migrations", map[string]any{"source": x.end(x.src), "target": x.end(x.dst), "plan": r.Plan, "template": x.tpl.ID}, 202, &started)
	if m := x.ann.wait(started.ID); m.Status != "done" || m.TemplateID != "" {
		t.Fatalf("run: %+v", m)
	}
	entries, err := x.store.ListAudit(context.Background(), store.AuditFilter{Action: "migration.template"})
	if err != nil || len(entries) != 4 {
		t.Fatalf("audit log: %+v, %v", entries, err)
	}
	for _, e := range entries {
		if want := map[bool]string{true: "Renamed", false: "private template"}[strings.Contains(string(e.Detail), `"team"`) || e.Action == "migration.template_deleted"]; e.Target != want {
			t.Errorf("audited %s as %q, want %q", e.Action, e.Target, want)
		}
	}
}

func TestTemplateAccess(t *testing.T) {
	x := newShop(t, "fail")
	bob, vic, adam := x.signIn("bob", store.RoleMember), x.signIn("vic", store.RoleViewer), x.signIn("adam", store.RoleAdmin)
	for _, p := range []*person{bob, adam} {
		var list []templateReply
		if p.call("GET", "migration-templates", nil, 200, &list); len(list) != 0 {
			t.Fatalf("%s sees a private template", p.id)
		}
		p.call("GET", x.path(""), nil, 404, nil)
		p.call("POST", x.path("/plan"), map[string]any{}, 404, nil)
		p.call("PATCH", x.path(""), map[string]any{"name": "Mine now"}, 404, nil)
		p.call("DELETE", x.path(""), nil, 404, nil)
	}
	x.ann.call("PATCH", x.path(""), map[string]any{"visibility": "team"}, 200, nil)

	// Without access to the connections, a teammate learns neither their
	// names nor any table's, whatever they ask for.
	secret := func(raw string) {
		t.Helper()
		for _, s := range []string{"Shop", "Copy", x.src, x.dst, "customers", "clients", "orders", "secret_log"} {
			if strings.Contains(strings.ReplaceAll(raw, "Monthly copy", ""), s) {
				t.Fatalf("a teammate without access sees %q in %s", s, raw)
			}
		}
	}
	var tpl templateReply
	secret(bob.call("GET", "migration-templates", nil, 200, nil))
	secret(bob.call("GET", x.path(""), nil, 200, &tpl))
	if tpl.Source.State != "no_access" || tpl.Target.State != "no_access" || tpl.CanRun || tpl.CanEdit || tpl.Source.Engine != "sqlite" {
		t.Fatalf("bob sees %+v", tpl)
	}
	x.file("own.db", `CREATE TABLE t (id INTEGER PRIMARY KEY)`)
	own, own2 := bob.connect("Own", "own.db", "development"), bob.connect("Own 2", "own2.db", "development")
	secret(bob.call("POST", x.path("/plan"), map[string]any{}, 403, nil))
	secret(bob.call("POST", x.path("/plan"), map[string]any{"source": x.end(own), "target": x.end(own2)}, 403, nil))
	secret(bob.call("POST", x.path("/run"), map[string]any{}, 403, nil))
	if err := x.server.claimTarget(&migrationJob{userID: "ann", target: x.dst + "||"}, "busy"); err != nil {
		t.Fatal(err)
	}
	bob.call("POST", x.path("/run"), map[string]any{}, 403, nil) // not that the target is busy
	x.ann.call("POST", x.path("/run"), map[string]any{}, 409, nil)
	x.server.releaseTarget("busy")
	secret(bob.call("POST", x.path("/duplicate"), map[string]any{}, 403, nil))
	bob.call("PATCH", x.path(""), map[string]any{"name": "Mine now"}, 403, nil)
	bob.call("DELETE", x.path(""), nil, 403, nil)

	// Reading both isn't enough to write to the target.
	share := func(conn, user, access string) {
		x.ann.call("PUT", "connections/"+conn+"/shares", map[string]any{"shares": []map[string]any{{"userId": user, "access": access}}}, 200, nil)
	}
	share(x.src, "bob", "read")
	share(x.dst, "bob", "read")
	bob.call("GET", x.path(""), nil, 200, &tpl)
	if tpl.Source.State != "ok" || tpl.Target.State != "read_only" || tpl.CanRun || tpl.Target.Name != "Copy" {
		t.Fatalf("bob, reading: %+v", tpl)
	}
	bob.call("POST", x.path("/plan"), map[string]any{}, 403, nil)
	bob.call("POST", x.path("/duplicate"), map[string]any{}, 403, nil)

	share(x.dst, "bob", "write")
	bob.call("GET", x.path(""), nil, 200, &tpl)
	if !tpl.CanRun || tpl.CanEdit {
		t.Fatalf("bob, writing: %+v", tpl)
	}
	var r planReply
	bob.call("POST", x.path("/plan"), map[string]any{}, 200, &r)
	bob.call("PATCH", x.path(""), map[string]any{"source": x.end(x.src), "target": x.end(x.dst), "plan": r.Plan}, 403, nil)
	bob.call("POST", x.path("/duplicate"), map[string]any{}, 201, &tpl)
	if tpl.OwnerID != "bob" || !tpl.CanEdit {
		t.Fatalf("bob's copy: %+v", tpl)
	}
	var started struct{ ID string }
	bob.call("POST", x.path("/run"), map[string]any{}, 202, &started)
	bob.wait(started.ID)
	x.ann.call("GET", x.path(""), nil, 200, &tpl)
	if tpl.LastRun != nil {
		t.Fatalf("ann is shown bob's run: %+v", tpl.LastRun)
	}

	// Viewers can't write anywhere, so they can't save one either.
	x.ann.call("PUT", "connections/"+x.dst+"/shares", map[string]any{"shares": []map[string]any{{"userId": "vic", "access": "write"}}}, 200, nil)
	x.ann.call("PUT", "connections/"+x.src+"/shares", map[string]any{"shares": []map[string]any{{"userId": "vic", "access": "write"}}}, 200, nil)
	vic.call("GET", x.path(""), nil, 200, &tpl)
	if tpl.CanRun || tpl.Target.State != "read_only" {
		t.Fatalf("a viewer: %+v", tpl)
	}
	vic.call("POST", "migration-templates", map[string]any{"name": "V", "source": x.end(x.src), "target": x.end(x.dst), "plan": r.Plan}, 403, nil)

	// Admins manage what is shared.
	adam.call("PATCH", x.path(""), map[string]any{"name": "Tidied"}, 200, &tpl)
	if tpl.Name != "Tidied" || tpl.OwnerID != "ann" || !tpl.CanEdit {
		t.Fatalf("an admin: %+v", tpl)
	}
	adam.call("DELETE", x.path(""), nil, 200, nil)
}

func TestTemplateLostConnection(t *testing.T) {
	x := newShop(t, "fail")
	bob := x.signIn("bob", store.RoleMember)
	x.ann.call("PATCH", x.path(""), map[string]any{"visibility": "team"}, 200, nil)
	x.ann.call("PUT", "connections/"+x.dst+"/shares", map[string]any{"shares": []map[string]any{{"userId": "bob", "access": "write"}}}, 200, nil)
	x.ann.call("DELETE", "connections/"+x.src, nil, 200, nil)
	var tpl templateReply
	x.ann.call("GET", x.path(""), nil, 200, &tpl)
	if tpl.Source.State != "deleted" || tpl.Source.Name != "Shop" || tpl.CanRun || !tpl.CanEdit {
		t.Fatalf("ann sees %+v", tpl)
	}
	if raw := bob.call("GET", x.path(""), nil, 200, &tpl); tpl.Source.State != "deleted" || strings.Contains(raw, "Shop") {
		t.Fatalf("bob sees %s", raw)
	}
	var e errorReply
	x.ann.call("POST", x.path("/plan"), map[string]any{}, 409, &e)
	if !strings.Contains(e.Error.Message, "source") {
		t.Fatalf("message: %s", e.Error.Message)
	}
	x.ann.call("POST", x.path("/run"), map[string]any{}, 409, nil)

	// The owner points it at another file with the same tables; someone
	// without access to the old source may not try table names out on theirs.
	x.file("shop2.db", `CREATE TABLE customers (id INTEGER PRIMARY KEY, name TEXT NOT NULL, notes TEXT)`)
	again := x.ann.connect("Shop again", "shop2.db", "development")
	bobs := bob.connect("Bob's", "shop2.db", "development")
	if raw := bob.call("POST", x.path("/plan"), map[string]any{"source": x.end(bobs)}, 409, nil); strings.Contains(raw, "orders") {
		t.Fatalf("bob learns %s", raw)
	}
	var r planReply
	x.ann.call("POST", x.path("/plan"), map[string]any{"source": x.end(again)}, 200, &r)
	if len(r.Changes) != 1 || r.Changes[0].Kind != "table_missing" || r.Changes[0].Table != "orders" || table(r.Plan, "customers").Target != "clients" {
		t.Fatalf("on another source: %+v", r.Changes)
	}
	x.ann.call("PATCH", x.path(""), map[string]any{"source": x.end(again), "target": x.end(x.dst), "plan": r.Plan}, 200, &tpl)
	if tpl.Source.State != "ok" || tpl.Source.Name != "Shop again" || tpl.Tables != 1 || !tpl.CanRun {
		t.Fatalf("after pointing it elsewhere: %+v", tpl)
	}
}

// A template only fits the engines it was made for.
func TestTemplateOtherEngine(t *testing.T) {
	x := newShop(t, "fail")
	c := &store.Connection{ID: "pg", OwnerID: "ann", Name: "Postgres", Driver: "postgres", Environment: "development"}
	if err := x.store.CreateConnection(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	var e errorReply
	x.ann.call("POST", x.path("/plan"), map[string]any{"source": x.end("pg")}, 400, &e)
	if !strings.Contains(e.Error.Message, "SQLite") {
		t.Fatalf("message: %s", e.Error.Message)
	}
	src, err := x.store.ConnectionByID(context.Background(), x.src)
	if err != nil {
		t.Fatal(err)
	}
	src.Driver = "postgres"
	if err := x.store.UpdateConnection(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	var tpl templateReply
	x.ann.call("GET", x.path(""), nil, 200, &tpl)
	if tpl.Source.State != "other_engine" || tpl.CanRun {
		t.Fatalf("got %+v", tpl)
	}
	x.ann.call("POST", x.path("/plan"), map[string]any{}, 400, nil)
}

// Of several starts at once, only one may write to a target.
func TestClaimTarget(t *testing.T) {
	s := newTestAPI(t).server
	results := make(chan error, 20)
	for i := range 20 {
		go func() {
			results <- s.claimTarget(&migrationJob{userID: fmt.Sprint("user", i), target: "dst"}, fmt.Sprint("job", i))
		}()
	}
	won := 0
	for range 20 {
		if err := <-results; err == nil {
			won++
		} else if se, ok := err.(statusErr); !ok || se.code != 409 {
			t.Errorf("refused with %v", err)
		}
	}
	if won != 1 || len(s.migs.jobs) != 1 {
		t.Fatalf("%d starts went ahead", won)
	}
	for id, j := range s.migs.jobs {
		if err := s.claimTarget(&migrationJob{userID: j.userID, target: "elsewhere"}, "another"); err == nil {
			t.Error("one person started two migrations")
		}
		delete(s.migs.jobs, id) // nothing runs behind it
	}
}
