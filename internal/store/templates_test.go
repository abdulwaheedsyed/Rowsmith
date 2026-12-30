package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func addUser(t *testing.T, s *Store, id string) {
	t.Helper()
	if err := s.CreateUser(context.Background(), &User{ID: id, Email: id + "@example.com", Name: "User " + id, PasswordHash: "x", Role: RoleMember}); err != nil {
		t.Fatal(err)
	}
}

func addConn(t *testing.T, s *Store, id, owner string) {
	t.Helper()
	if err := s.CreateConnection(context.Background(), &Connection{ID: id, OwnerID: owner, Name: "Conn " + id, Driver: "sqlite", Environment: "development"}); err != nil {
		t.Fatal(err)
	}
}

func addTemplate(t *testing.T, s *Store, id, owner, visibility string) *MigrationTemplate {
	t.Helper()
	x := &MigrationTemplate{ID: id, OwnerID: owner, Name: "Template " + id, Description: "Monthly", Visibility: visibility,
		Source: TemplateSide{ConnectionID: "src", Name: "Conn src", Engine: "sqlite", Database: "main", Schema: "s"},
		Target: TemplateSide{ConnectionID: "dst", Name: "Conn dst", Engine: "sqlite"}, Tables: 3, NewTables: true, Choices: `{"tables":[]}`}
	if err := s.SaveTemplate(context.Background(), x); err != nil {
		t.Fatal(err)
	}
	return x
}

func TestTemplates(t *testing.T) {
	ctx, s := context.Background(), testStore(t)
	for _, u := range []string{"ann", "bob"} {
		addUser(t, s, u)
	}
	addConn(t, s, "src", "ann")
	addConn(t, s, "dst", "ann")
	mine := addTemplate(t, s, "mine", "ann", "private")
	addTemplate(t, s, "ours", "ann", "team")

	got, err := s.TemplateByID(ctx, "mine")
	if err != nil {
		t.Fatal(err)
	}
	if got.OwnerName != "User ann" || got.Source != mine.Source || got.Target != mine.Target || got.Tables != 3 || !got.NewTables || got.Choices != mine.Choices ||
		got.Description != "Monthly" || got.CreatedAt == 0 || got.UpdatedAt != got.CreatedAt {
		t.Fatalf("read back %+v", got)
	}
	names := func(user string) (out []string) {
		list, err := s.TemplatesFor(ctx, user)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range list {
			out = append(out, x.ID)
		}
		return out
	}
	if a, b := names("ann"), names("bob"); len(a) != 2 || len(b) != 1 || b[0] != "ours" {
		t.Fatalf("ann sees %v, bob sees %v", a, b)
	}

	got.Name, got.Visibility, got.Tables, got.NewTables, got.Choices, got.Target.Database = "Renamed", "team", 4, false, `{"tables":[1]}`, "other"
	if err := s.SaveTemplate(ctx, got); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.TemplateByID(ctx, "mine"); again.Name != "Renamed" || again.Visibility != "team" || again.Tables != 4 || again.NewTables || again.Choices != `{"tables":[1]}` ||
		again.Target.Database != "other" || again.CreatedAt != mine.CreatedAt {
		t.Fatalf("after an update: %+v", again)
	}

	// A template outlives its connections, and remembers what they were.
	if err := s.DeleteConnection(ctx, "src"); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.TemplateByID(ctx, "mine"); again.Source.ConnectionID != "" || again.Source.Name != "Conn src" || again.Target.ConnectionID != "dst" {
		t.Fatalf("after deleting its source: %+v", again)
	}

	if err := s.DeleteTemplate(ctx, "mine"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TemplateByID(ctx, "mine"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after deleting: %v", err)
	}
	if err := s.DeleteTemplate(ctx, "mine"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleting twice: %v", err)
	}
}

func TestTemplateRuns(t *testing.T) {
	ctx, s := context.Background(), testStore(t)
	addUser(t, s, "ann")
	addUser(t, s, "bob")
	addConn(t, s, "src", "ann")
	addConn(t, s, "dst", "ann")
	addTemplate(t, s, "tpl", "ann", "team")
	for _, m := range []*Migration{
		{ID: "one", UserID: "ann", TemplateID: "tpl", StartedAt: 10, Status: "done"},
		{ID: "two", UserID: "ann", TemplateID: "tpl", StartedAt: 20, Status: "failed"},
		{ID: "bobs", UserID: "bob", TemplateID: "tpl", StartedAt: 30, Status: "done"},
		{ID: "plain", UserID: "ann", StartedAt: 40, Status: "done"},
	} {
		if err := s.CreateMigration(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	last, err := s.LastTemplateRuns(ctx, "ann")
	if err != nil {
		t.Fatal(err)
	}
	if len(last) != 1 || last["tpl"] == nil || last["tpl"].ID != "two" {
		t.Fatalf("last runs: %+v", last)
	}
	if m, _ := s.MigrationByID(ctx, "two"); m.TemplateID != "tpl" || m.TemplateName != "Template tpl" {
		t.Fatalf("run: %+v", m)
	}
	if err := s.DeleteTemplate(ctx, "tpl"); err != nil {
		t.Fatal(err)
	}
	if m, err := s.MigrationByID(ctx, "two"); err != nil || m.TemplateID != "" || m.TemplateName != "" {
		t.Fatalf("a run after its template was deleted: %+v, %v", m, err)
	}
	if list, _ := s.ListMigrations(ctx, "", 10); len(list) != 4 {
		t.Fatalf("%d runs left", len(list))
	}
}

func TestTemplatesGoWithTheirOwner(t *testing.T) {
	ctx, s := context.Background(), testStore(t)
	addUser(t, s, "ann")
	addUser(t, s, "bob")
	addConn(t, s, "src", "bob")
	addConn(t, s, "dst", "bob")
	addTemplate(t, s, "tpl", "ann", "team")
	if err := s.DeleteUser(ctx, "ann"); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.TemplatesFor(ctx, "bob"); len(list) != 0 {
		t.Fatalf("%d templates left", len(list))
	}
}

// An existing database gets the new table and keeps its runs.
func TestUpgradeFromVersion4(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "rowsmith.db"))
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`}
	for i, name := range []string{"0001_init", "0002_schedules", "0003_shares", "0004_migrations"} {
		body, err := migrations.ReadFile("migrations/" + name + ".sql")
		if err != nil {
			t.Fatal(err)
		}
		stmts = append(stmts, string(body), `INSERT INTO schema_migrations VALUES (`+string(rune('1'+i))+`, 1)`)
	}
	stmts = append(stmts, `INSERT INTO users (id, email, name, password_hash, role, created_at, updated_at) VALUES ('ann', 'a@example.com', 'Ann', 'x', 'owner', 1, 1)`,
		`INSERT INTO migrations (id, user_id, source_label, target_label, status, started_at) VALUES ('old', 'ann', 'A', 'B', 'done', 5)`)
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%v in %.80s", err, q)
		}
	}
	db.Close()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if m, err := s.MigrationByID(ctx, "old"); err != nil || m.SourceLabel != "A" || m.TemplateID != "" {
		t.Fatalf("the old run: %+v, %v", m, err)
	}
	if list, err := s.TemplatesFor(ctx, "ann"); err != nil || len(list) != 0 {
		t.Fatalf("templates: %v, %v", list, err)
	}
}

// A run names its template only while the person who ran it may see it.
func TestRunNamesVisibleTemplates(t *testing.T) {
	s, ctx := testStore(t), context.Background()
	addUser(t, s, "ann")
	addUser(t, s, "bob")
	addConn(t, s, "src", "ann")
	addConn(t, s, "dst", "ann")
	x := &MigrationTemplate{ID: "tpl", OwnerID: "ann", Name: "Shared", Visibility: "team", Source: TemplateSide{ConnectionID: "src", Name: "s", Engine: "sqlite"},
		Target: TemplateSide{ConnectionID: "dst", Name: "d", Engine: "sqlite"}, Choices: "{}"}
	if err := s.SaveTemplate(ctx, x); err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"ann", "bob"} {
		if err := s.CreateMigration(ctx, &Migration{ID: "run-" + who, UserID: who, Status: "done", Plan: "{}", TemplateID: "tpl"}); err != nil {
			t.Fatal(err)
		}
	}
	name := func(run string) string {
		m, err := s.MigrationByID(ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		return m.TemplateName + "/" + m.TemplateID
	}
	if a, b := name("run-ann"), name("run-bob"); a != "Shared/tpl" || b != "Shared/tpl" {
		t.Fatalf("shared: %q, %q", a, b)
	}
	x.Name, x.Visibility = "Mine again", "private"
	if err := s.SaveTemplate(ctx, x); err != nil {
		t.Fatal(err)
	}
	if a, b := name("run-ann"), name("run-bob"); a != "Mine again/tpl" || b != "/" {
		t.Fatalf("private: %q, %q", a, b)
	}
}
