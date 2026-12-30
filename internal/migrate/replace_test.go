package migrate

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"rowsmith/internal/driver"
	_ "rowsmith/internal/driver/mssql"
	_ "rowsmith/internal/driver/mysql"
	_ "rowsmith/internal/driver/oracle"
	_ "rowsmith/internal/driver/postgres"
	_ "rowsmith/internal/driver/sqlite"
	"rowsmith/internal/export"
)

// These tests run whole migrations with "Keep it" and "Replace rows" from a
// SQLite source into a target whose tables have foreign keys. SQLite needs
// no server, so it always runs; the other engines run when their
// ROWSMITH_TEST_* variables are set, the ones the drivers' integration
// tests use:
//
//	NET=rowsmith-dev_dev GO_ENV="-e ROWSMITH_TEST_PG_HOST=postgis …" dev/go.sh test -run Integration ./internal/migrate/
//
// Each case works in a database, schema or user of its own and drops it.

type testTarget struct {
	id     string // driver
	env    string // prefix of its variables
	pwEnv  string // password variable, when it isn't env+"PASSWORD"
	params map[string]any
	// make and drop create and remove a place called %s; scope points at it.
	make, drop []string
	scope      func(name string) driver.Scope
	inDB       bool // connect to the new database rather than the first one
}

func asDatabase(n string) driver.Scope { return driver.Scope{Database: n} }

var testTargets = []testTarget{
	{id: Postgres, env: "ROWSMITH_TEST_PG_", params: map[string]any{"user": "postgres", "database": "postgres", "tls": "disable"},
		make: []string{`CREATE SCHEMA %s`}, drop: []string{`DROP SCHEMA %s CASCADE`}, scope: func(n string) driver.Scope { return driver.Scope{Schema: n} }},
	{id: MySQL, env: "ROWSMITH_TEST_MYSQL_", params: map[string]any{"user": "root", "tls": "disable"},
		make: []string{`CREATE DATABASE %s`}, drop: []string{`DROP DATABASE %s`}, scope: asDatabase},
	{id: MariaDB, env: "ROWSMITH_TEST_MARIADB_", pwEnv: "ROWSMITH_TEST_MYSQL_PASSWORD", params: map[string]any{"user": "root", "tls": "disable"},
		make: []string{`CREATE DATABASE %s`}, drop: []string{`DROP DATABASE %s`}, scope: asDatabase},
	{id: MSSQL, env: "ROWSMITH_TEST_MSSQL_", params: map[string]any{"user": "sa", "database": "master", "encrypt": "true", "trustServerCertificate": true},
		make: []string{`CREATE DATABASE %s`}, drop: []string{`ALTER DATABASE %s SET SINGLE_USER WITH ROLLBACK IMMEDIATE`, `DROP DATABASE %s`},
		scope: func(n string) driver.Scope { return driver.Scope{Database: n, Schema: "dbo"} }, inDB: true},
	{id: Oracle, env: "ROWSMITH_TEST_ORACLE_", params: map[string]any{"user": "system", "service": "FREEPDB1", "connectTimeout": 20},
		make: []string{`CREATE USER %s NO AUTHENTICATION QUOTA UNLIMITED ON USERS DEFAULT TABLESPACE USERS`}, drop: []string{`DROP USER %s CASCADE`},
		scope: func(n string) driver.Scope { return driver.Scope{Schema: strings.ToUpper(n)} }},
	{id: "tidb", env: "ROWSMITH_TEST_TIDB_", pwEnv: "ROWSMITH_TEST_MYSQL_PASSWORD", params: map[string]any{"user": "root", "tls": "disable"},
		make: []string{`CREATE DATABASE %s`}, drop: []string{`DROP DATABASE %s`}, scope: asDatabase},
	{id: "cockroachdb", env: "ROWSMITH_TEST_COCKROACH_", params: map[string]any{"user": "rowsmith", "database": "shop", "tls": "require"},
		make: []string{`CREATE SCHEMA %s`}, drop: []string{`DROP SCHEMA %s CASCADE`}, scope: func(n string) driver.Scope { return driver.Scope{Schema: n} }},
	{id: "yugabytedb", env: "ROWSMITH_TEST_YUGABYTE_", params: map[string]any{"user": "yugabyte", "database": "shop", "tls": "disable"},
		make: []string{`CREATE SCHEMA %s`}, drop: []string{`DROP SCHEMA %s CASCADE`}, scope: func(n string) driver.Scope { return driver.Scope{Schema: n} }},
}

// bench is a source and an empty target for one case.
type bench struct {
	*testing.T
	ctx      context.Context
	src, dst Endpoint
	plan     *Plan // what run repeats, once a case has set it up
	last     JobView
	admin    Endpoint // a server, outside the target
	place    string   // the target's name there
}

func openTest(t *testing.T, ctx context.Context, id string, p driver.OpenParams, scope driver.Scope) Endpoint {
	t.Helper()
	d, ok := driver.Get(id)
	if !ok {
		t.Fatalf("no driver %s", id)
	}
	p.AppName = "rowsmith-test"
	c, err := d.Open(ctx, p)
	if err != nil {
		t.Fatalf("open %s: %v", id, err)
	}
	t.Cleanup(func() { c.Close() })
	return Endpoint{Conn: c, Info: d.Info(), Scope: scope}
}

func openMemory(t *testing.T, ctx context.Context) Endpoint {
	return openTest(t, ctx, SQLite, driver.OpenParams{Params: map[string]any{"file": ":memory:"}}, driver.Scope{})
}

func localBench(t *testing.T) *bench {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return &bench{T: t, ctx: ctx, src: openMemory(t, ctx), dst: openMemory(t, ctx)}
}

var places atomic.Int64

// serverBench makes a place on a server for one case.
func serverBench(t *testing.T, tg testTarget) *bench {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	p := driver.OpenParams{Params: map[string]any{"host": os.Getenv(tg.env + "HOST")}}
	for k, v := range tg.params {
		p.Params[k] = v
	}
	for k, v := range map[string]string{"PORT": "port", "USER": "user", "DATABASE": "database", "SERVICE": "service"} {
		if s := os.Getenv(tg.env + k); s != "" && !(tg.id == Oracle && k == "USER") {
			p.Params[v] = s
		}
	}
	pwEnv := tg.pwEnv
	if pwEnv == "" {
		pwEnv = tg.env + "PASSWORD"
	}
	p.Secrets = map[string]string{"password": os.Getenv(pwEnv)}
	name := fmt.Sprintf("rsmig_%d_%d", time.Now().Unix(), places.Add(1))
	b := &bench{T: t, ctx: ctx, src: openMemory(t, ctx), place: name, admin: openTest(t, ctx, tg.id, p, driver.Scope{})}
	for _, s := range tg.make {
		b.exec(b.admin, fmt.Sprintf(s, name))
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, s := range tg.drop {
			if err := execOn(cctx, b.admin, fmt.Sprintf(s, name)); err != nil {
				t.Logf("clean up: %v", err)
			}
		}
	})
	if tg.inDB {
		p.Params["database"] = name
	}
	b.dst = openTest(t, ctx, tg.id, p, tg.scope(name))
	if family(tg.id) == Postgres { // the app names the database too
		b.dst.Scope.Database = p.String("database")
	}
	if s, err := b.dst.Conn.Server(ctx); err == nil {
		b.dst.Server = s
	}
	return b
}

func execOn(ctx context.Context, ep Endpoint, stmts ...string) error {
	s, err := ep.Conn.NewSession(ctx, ep.Scope)
	if err != nil {
		return err
	}
	defer s.Close()
	r := &run{dstSess: s}
	for _, q := range stmts {
		if err := r.exec(ctx, []string{q}); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	return nil
}

func (b *bench) exec(ep Endpoint, stmts ...string) {
	b.Helper()
	if err := execOn(b.ctx, ep, stmts...); err != nil {
		b.Fatal(err)
	}
}

func (b *bench) source(stmts ...string) { b.Helper(); b.exec(b.src, stmts...) }

// target runs statements on the target with its quoting: 'name' in square
// brackets is a table (qualified), in braces a column or key.
func (b *bench) target(stmts ...string) {
	b.Helper()
	for _, s := range stmts {
		q := []string{b.quoted(s)}
		if b.dst.engine() == Oracle { // its sessions leave changes uncommitted
			q = append(q, "COMMIT")
		}
		b.exec(b.dst, q...)
	}
}

func (b *bench) quoted(s string) string {
	q, qual := export.QuoteFor(b.dst.Info.Dialect), export.QualifyFor(b.dst.Info.Dialect)
	var out strings.Builder
	for s != "" {
		i := strings.IndexAny(s, "[{")
		if i < 0 {
			break
		}
		j := i + strings.IndexAny(s[i:], "]}")
		out.WriteString(s[:i])
		if s[i] == '[' {
			out.WriteString(qual(driver.ObjectRef{Schema: b.dst.Scope.Schema, Name: s[i+1 : j]}))
		} else {
			out.WriteString(q(s[i+1 : j]))
		}
		s = s[j+1:]
	}
	return out.String() + s
}

// set plans every source table for "Keep it" and "Replace rows".
func (b *bench) set(edit func(p *Plan)) {
	b.Helper()
	p, err := BuildPlan(b.ctx, b.src, b.dst, Options{NameCase: "keep", Existing: "keep", ExistingRows: "replace", Data: true, Indexes: true, ForeignKeys: true, Verify: "contents"})
	if err != nil {
		b.Fatal(err)
	}
	if edit != nil {
		edit(p)
	}
	if err := Validate(p, b.src, b.dst); err != nil {
		b.Fatal(err)
	}
	b.plan = p
}

func (b *bench) run() JobView {
	b.Helper()
	j := NewJob("test", b.plan)
	j.Run(b.ctx, b.plan, b.src, b.dst)
	b.last = j.View()
	return b.last
}

// ok runs the plan and checks that every table arrived whole.
func (b *bench) ok(why string) JobView {
	b.Helper()
	v := b.run()
	for _, t := range v.Tables {
		if t.Status != "done" || t.Verify == nil || t.Verify.Counts != "match" || t.Verify.Contents != "match" {
			b.Fatalf("%s: %s", why, b.show(v))
		}
	}
	if v.Status != "done" {
		b.Fatalf("%s: %s", why, b.show(v))
	}
	return v
}

// refused runs the plan and checks that it stopped before it changed anything,
// with an error that has all of these words.
func (b *bench) refused(words ...string) {
	b.Helper()
	v := b.run()
	for _, w := range append(words, "Nothing was changed") {
		if v.Status != "failed" || !strings.Contains(v.Error, w) {
			b.Fatalf("no %q in the error: %s", w, b.show(v))
		}
	}
	for _, t := range v.Tables {
		if t.Status != "skipped" {
			b.Errorf("%s: %s", t.Target, b.show(v))
		}
	}
}

// table describes a table of the target.
func (b *bench) table(name string) *driver.Table {
	b.Helper()
	t, err := b.dst.Conn.Describe(b.ctx, driver.ObjectRef{Database: b.dst.Scope.Database, Schema: b.dst.Scope.Schema, Name: name, Kind: "table"})
	if err != nil {
		b.Fatal(err)
	}
	return t
}

func (b *bench) show(v JobView) string {
	var s strings.Builder
	fmt.Fprintf(&s, "%s %s", v.Status, v.Error)
	for _, t := range v.Tables {
		fmt.Fprintf(&s, "\n  %s: %s, %d rows %s %v", t.Target, t.Status, t.Rows, t.Error, t.Notes)
		if t.Verify != nil {
			fmt.Fprintf(&s, " %+v", *t.Verify)
		}
	}
	return s.String()
}

func tableRun(v JobView, target string) *TableRun {
	for _, t := range v.Tables {
		if t.Target == target {
			return t
		}
	}
	return &TableRun{}
}

// ids are the first column's values on the target, in order.
func (b *bench) ids(table string) string {
	b.Helper()
	res, err := b.dst.Conn.Browse(b.ctx, driver.BrowseRequest{Ref: driver.ObjectRef{Database: b.dst.Scope.Database, Schema: b.dst.Scope.Schema, Name: table, Kind: "table"}, Limit: 100})
	if err != nil {
		b.Fatal(err)
	}
	var out []string
	for _, r := range res.Rows {
		out = append(out, fmt.Sprint(r[0]))
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func (b *bench) wantIDs(want map[string]string) {
	b.Helper()
	for table, ids := range want {
		if got := b.ids(table); got != ids {
			b.Errorf("%s has rows %q, want %q", table, got, ids)
		}
	}
}

func named(p *Plan, name string) *TablePlan {
	for _, t := range p.Tables {
		if t.Source.Name == name {
			return t
		}
	}
	return nil
}

// shop is three linked levels, named so that alphabetical order loads them
// the wrong way round, and one table on its own. customers becomes clients
// on the target.
func (b *bench) shop(edit func(p *Plan)) {
	b.Helper()
	b.source(`CREATE TABLE customers (id INTEGER PRIMARY KEY, name VARCHAR(40))`,
		`CREATE TABLE bills (id INTEGER PRIMARY KEY, customer_id INTEGER NOT NULL REFERENCES customers (id), total INTEGER)`,
		`CREATE TABLE amounts (id INTEGER PRIMARY KEY, bill_id INTEGER NOT NULL REFERENCES bills (id) ON DELETE CASCADE, qty INTEGER)`,
		`CREATE TABLE notes (id INTEGER PRIMARY KEY, body VARCHAR(40))`,
		`INSERT INTO customers VALUES (1, 'Ada'), (2, 'Grace')`, `INSERT INTO bills VALUES (1, 1, 10), (2, 2, 20), (3, 2, 30)`,
		`INSERT INTO amounts VALUES (1, 1, 5), (2, 3, 6)`, `INSERT INTO notes VALUES (1, 'x')`)
	b.set(func(p *Plan) {
		named(p, "customers").Target = "clients"
		if edit != nil {
			edit(p)
		}
	})
	b.ok("the first run")
}

// change gives the source other rows: customer 1 and all that hangs on it
// go, customer 3 comes.
func (b *bench) change() {
	b.Helper()
	b.source(`DELETE FROM amounts WHERE bill_id = 1`, `DELETE FROM bills WHERE customer_id = 1`, `DELETE FROM customers WHERE id = 1`,
		`INSERT INTO customers VALUES (3, 'Edsger')`, `INSERT INTO bills VALUES (4, 3, 40)`, `INSERT INTO amounts VALUES (3, 4, 7)`, `INSERT INTO notes VALUES (2, 'y')`)
}

var (
	oldRows = map[string]string{"clients": "1 2", "bills": "1 2 3", "amounts": "1 2", "notes": "1"}
	newRows = map[string]string{"clients": "2 3", "bills": "2 3 4", "amounts": "2 3", "notes": "1 2"}
)

var replaceCases = []struct {
	name string
	run  func(b *bench)
}{
	{"linked tables are replaced", func(b *bench) {
		b.shop(nil)
		b.change()
		b.ok("the second run")
		b.wantIDs(newRows)
		b.ok("a third run with nothing changed")
		b.wantIDs(newRows)
	}},
	{"a key that only the target has decides the order", func(b *bench) {
		b.source(`CREATE TABLE a_child (id INTEGER PRIMARY KEY, parent_id INTEGER)`, `CREATE TABLE z_parent (id INTEGER PRIMARY KEY, v INTEGER)`,
			`INSERT INTO z_parent VALUES (1, 1)`, `INSERT INTO a_child VALUES (1, 1)`)
		b.set(nil)
		if b.dst.engine() == SQLite {
			b.target(`CREATE TABLE z_parent (id INTEGER PRIMARY KEY, v INTEGER)`, `CREATE TABLE a_child (id INTEGER PRIMARY KEY, parent_id INTEGER REFERENCES z_parent (id))`,
				`INSERT INTO z_parent VALUES (1, 1)`, `INSERT INTO a_child VALUES (1, 1)`)
		} else {
			b.ok("the first run")
			b.target(`ALTER TABLE [a_child] ADD CONSTRAINT {added_here} FOREIGN KEY ({parent_id}) REFERENCES [z_parent] ({id})`)
		}
		b.source(`DELETE FROM a_child`, `DELETE FROM z_parent`, `INSERT INTO z_parent VALUES (2, 2)`, `INSERT INTO a_child VALUES (2, 2)`)
		b.ok("the second run")
		b.wantIDs(map[string]string{"a_child": "2", "z_parent": "2"})
	}},
	{"a parent whose first rows fail leaves every linked row", func(b *bench) {
		b.shop(func(p *Plan) { named(p, "customers").Columns[1].Nullable = false })
		b.change()
		b.source(`UPDATE customers SET name = NULL WHERE id = 3`)
		v := b.run()
		if v.Status != "failed" || tableRun(v, "clients").Status != "failed" || tableRun(v, "bills").Status != "skipped" || tableRun(v, "amounts").Status != "skipped" || tableRun(v, "notes").Status != "done" {
			b.Fatal(b.show(v))
		}
		if e := tableRun(v, "bills").Error; !strings.Contains(e, "clients") || !strings.Contains(e, "unchanged") {
			b.Errorf("bills was skipped with %q", e)
		}
		b.wantIDs(map[string]string{"clients": "1 2", "bills": "1 2 3", "amounts": "1 2", "notes": "1 2"})
	}},
	{"a child that fails after its parent says that it is empty", func(b *bench) {
		b.shop(func(p *Plan) { named(p, "bills").Columns[2].Nullable = false })
		b.change()
		b.source(`UPDATE bills SET total = NULL WHERE id = 2`)
		v := b.run()
		if tableRun(v, "clients").Status != "done" || tableRun(v, "bills").Status != "failed" || tableRun(v, "amounts").Status != "skipped" {
			b.Fatal(b.show(v))
		}
		for _, n := range []string{"bills", "amounts"} {
			if notes := strings.Join(tableRun(v, n).Notes, " "); !strings.Contains(notes, "empty") {
				b.Errorf("%s doesn't say that it is empty: %q", n, notes)
			}
		}
		b.wantIDs(map[string]string{"clients": "2 3", "bills": "", "amounts": "", "notes": "1 2"})
		b.source(`UPDATE bills SET total = 1 WHERE id = 2`)
		b.ok("the run after the source was put right")
		b.wantIDs(newRows)
	}},
	{"rows elsewhere that point at a table stop the run", func(b *bench) {
		for _, rule := range []string{" ON DELETE CASCADE", ""} {
			if rule != "" {
				b.shop(nil)
				b.change()
			}
			b.target(`CREATE TABLE [archive] ({id} ` + b.keyType() + ` NOT NULL PRIMARY KEY, {client_id} ` + b.keyType() + b.refs("archive_client", "client_id", "clients") + rule + `)`)
			before := newRows
			if rule != "" {
				before = oldRows
			}
			b.target(`INSERT INTO [archive] VALUES (1, 2)`)
			b.wantIDs(map[string]string{"archive": "1"})
			v := b.run()
			if v.Status != "failed" || !strings.Contains(v.Error, "archive") || !strings.Contains(v.Error, "clients") {
				b.Fatalf("with%s: %s", rule, b.show(v))
			}
			b.wantIDs(before)
			b.wantIDs(map[string]string{"archive": "1"})
			// Rows that point nowhere don't stand in the way.
			b.target(`UPDATE [archive] SET {client_id} = NULL`)
			b.ok("the run with nothing pointing at clients")
			b.wantIDs(newRows)
			b.wantIDs(map[string]string{"archive": "1"})
			b.target(`DROP TABLE [archive]`)
		}
	}},
	{"a linked table left out of the plan stops the run", func(b *bench) {
		b.shop(nil)
		b.change()
		named(b.plan, "amounts").Include = false
		v := b.run()
		if v.Status != "failed" || !strings.Contains(v.Error, "amounts") || !strings.Contains(v.Error, "bills") {
			b.Fatal(b.show(v))
		}
		b.wantIDs(oldRows)
	}},
	{"a table that points at itself is replaced", func(b *bench) {
		// Every row but the last points at a later one, across several batches.
		b.source(`CREATE TABLE tree (id INTEGER PRIMARY KEY, up INTEGER REFERENCES tree (id), v INTEGER)`,
			`WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1300) INSERT INTO tree SELECT i, CASE WHEN i < 1300 THEN i + 1 END, i FROM n`)
		b.set(nil)
		b.ok("the first run")
		b.source(`UPDATE tree SET v = v + 1`, `UPDATE tree SET up = id WHERE id = 7`, `UPDATE tree SET up = NULL WHERE id = 900`)
		b.ok("the second run")
		b.ok("a third run")
	}},
	{"a table that refuses to lose rows it points at is replaced", func(b *bench) {
		if b.dst.engine() == MSSQL || b.dst.engine() == Oracle {
			b.Skip("no ON DELETE RESTRICT")
		}
		b.source(`CREATE TABLE tree (id INTEGER PRIMARY KEY, up INTEGER REFERENCES tree (id))`, `INSERT INTO tree VALUES (1, NULL), (2, 1), (3, 2)`)
		b.set(nil)
		b.target(`CREATE TABLE [tree] ({id} ` + b.keyType() + ` NOT NULL PRIMARY KEY, {up} ` + b.keyType() + b.refs("tree_up", "up", "tree") + ` ON DELETE RESTRICT)`)
		b.ok("the first run")
		b.ok("the second run")
	}},
	{"a table that must point at itself", func(b *bench) {
		b.source(`CREATE TABLE tree (id INTEGER PRIMARY KEY, up INTEGER NOT NULL REFERENCES tree (id))`, `INSERT INTO tree VALUES (1, 1), (2, 1)`)
		b.set(nil)
		b.ok("the first run")
		if e := b.dst.engine(); e == MySQL || e == MariaDB {
			v := b.run()
			if v.Status != "failed" || !strings.Contains(v.Error, "tree") || !strings.Contains(v.Error, "NULL") {
				b.Fatal(b.show(v))
			}
			b.wantIDs(map[string]string{"tree": "1 2"})
			b.plan.Options.Existing = "replace" // as the error suggests
		}
		b.ok("the second run")
	}},
	{"rows that point at each other in a circle", func(b *bench) {
		b.source(`CREATE TABLE tree (id INTEGER PRIMARY KEY, up INTEGER REFERENCES tree (id))`, `INSERT INTO tree VALUES (1, 2), (2, 1), (3, 2), (4, NULL)`)
		b.set(nil)
		b.ok("the first run")
		v := b.run()
		if v.Status == "done" { // engines that check a statement's rows together take them
			b.wantIDs(map[string]string{"tree": "1 2 3 4"})
			return
		}
		if e := b.dst.engine(); family(e) != MySQL && e != Oracle {
			b.Error(b.show(v))
		}
		if !strings.Contains(v.Tables[0].Error, "3 rows of tree point at each other in a circle") {
			b.Error(b.show(v))
		}
		b.wantIDs(map[string]string{"tree": "1 2 3 4"})
	}},
	{"rows added to a table that points at itself", func(b *bench) {
		b.source(`CREATE TABLE tree (id INTEGER PRIMARY KEY, up INTEGER REFERENCES tree (id))`, `INSERT INTO tree VALUES (1, NULL)`)
		b.set(nil)
		b.ok("the first run")
		b.source(`INSERT INTO tree VALUES (2, 3), (3, 1)`, `PRAGMA foreign_keys = OFF; DELETE FROM tree WHERE id = 1`)
		b.plan.Options.ExistingRows = "append"
		if v := b.run(); v.Status != "done" {
			b.Fatal(b.show(v))
		}
		b.wantIDs(map[string]string{"tree": "1 2 3"})
	}},
	{"rows in another schema or database stop the run", func(b *bench) {
		q := export.QuoteFor(b.dst.Info.Dialect)
		place, other, on := b.dst.Scope.Schema, b.place+"_x", b.admin
		var make []string
		var drop string
		switch family(b.dst.engine()) {
		case Postgres:
			make, drop = []string{`CREATE SCHEMA ` + q(other)}, `DROP SCHEMA `+q(other)+` CASCADE`
		case MySQL:
			place = b.dst.Scope.Database
			make, drop = []string{`CREATE DATABASE ` + q(other)}, `DROP DATABASE `+q(other)
		case MSSQL: // goes with the database
			on = b.dst
			make = []string{`CREATE SCHEMA ` + q(other)}
		case Oracle:
			other = strings.ToUpper(other)
			make = []string{`CREATE USER ` + q(other) + ` NO AUTHENTICATION QUOTA UNLIMITED ON USERS DEFAULT TABLESPACE USERS`, `GRANT REFERENCES ON ` + q(place) + `.` + q("clients") + ` TO ` + q(other)}
			drop = `DROP USER ` + q(other) + ` CASCADE`
		default:
			b.Skip("one schema")
		}
		archive := q(other) + `.` + q("archive")
		b.shop(nil)
		b.change()
		b.exec(on, make...)
		if drop != "" {
			b.Cleanup(func() {
				if err := execOn(context.WithoutCancel(b.ctx), on, drop); err != nil {
					b.Logf("clean up: %v", err)
				}
			})
		}
		b.exec(on, `CREATE TABLE `+archive+` (id `+b.keyType()+` NOT NULL PRIMARY KEY, client_id `+b.keyType()+`, CONSTRAINT archive_client FOREIGN KEY (client_id) REFERENCES `+q(place)+`.`+q("clients")+` (`+q("id")+`) ON DELETE CASCADE)`)
		commit := func(stmt string) {
			if b.dst.engine() == Oracle {
				b.exec(on, stmt, "COMMIT")
				return
			}
			b.exec(on, stmt)
		}
		commit(`INSERT INTO ` + archive + ` VALUES (1, 2)`)
		if v := b.run(); v.Status != "failed" || !strings.Contains(strings.ToLower(v.Error), strings.ToLower(other)+".archive has rows that point at clients (foreign key archive_client)") {
			b.Fatal(b.show(v))
		}
		b.wantIDs(oldRows)
		commit(`DELETE FROM ` + archive)
		b.ok("the run with nothing pointing at clients")
		b.plan.Options.Existing = "replace" // which would take the key, rows or not
		if v := b.run(); v.Status != "failed" || !strings.Contains(strings.ToLower(v.Error), strings.ToLower(other)+".archive references clients (foreign key archive_client)") {
			b.Fatal(b.show(v))
		}
		b.wantIDs(newRows)
	}},
	{"tables that point at each other stop the run", func(b *bench) {
		b.loop()
		b.source(`INSERT INTO staff VALUES (3, 1)`, `INSERT INTO notes VALUES (2)`)
		b.refused("staff", "teams", "in a loop")
		b.wantIDs(map[string]string{"staff": "1 2", "teams": "1", "notes": "1"})
		b.wantKeys(map[string]string{"staff": "teams", "teams": "staff"})
	}},
	{"Replace it: a key from a table outside the run stops it", func(b *bench) {
		b.shop(nil)
		b.change()
		b.plan.Options.Existing = "replace"
		for _, rule := range []string{"", " ON DELETE CASCADE", " ON DELETE SET NULL"} {
			b.target(`CREATE TABLE [archive] ({id} ` + b.keyType() + ` NOT NULL PRIMARY KEY, {client_id} ` + b.keyType() + b.refs("archive_client", "client_id", "clients") + rule + `)`)
			key := b.table("archive").ForeignKeys[0].Name // SQLite's keys have no name of their own
			b.refused("archive", "clients", key)          // with no rows too: the key would go, or block the drop
			b.target(`INSERT INTO [archive] VALUES (1, 2)`, `INSERT INTO [archive] VALUES (2, 1)`)
			b.refused("archive", "clients", key)
			b.wantIDs(oldRows)
			b.wantIDs(map[string]string{"archive": "1 2"})
			if used, err := (&run{dst: b.dst}).anyRow(b.ctx, b.table("archive").Ref, []string{"client_id"}); err != nil || !used {
				b.Errorf("with%s: archive lost what it points at (%v)", rule, err)
			}
			for table, n := range map[string]int{"archive": 1, "bills": 1, "amounts": 1} {
				if got := len(b.table(table).ForeignKeys); got != n {
					b.Errorf("with%s: %s has %d foreign keys, want %d", rule, table, got, n)
				}
			}
			b.target(`DROP TABLE [archive]`)
		}
		b.ok("the run with nothing outside that references clients")
		b.wantIDs(newRows)
	}},
	{"Replace it: a linked table left out of the plan stops the run", func(b *bench) {
		b.shop(nil)
		b.change()
		b.plan.Options.Existing = "replace"
		b.plan.Options.Data = false // the tables would go all the same
		named(b.plan, "amounts").Include = false
		b.refused("amounts", "bills")
		b.wantIDs(oldRows)
		// Nothing outside references the last level.
		named(b.plan, "amounts").Include, named(b.plan, "bills").Include, named(b.plan, "customers").Include = true, false, false
		b.plan.Options.Data = true
		b.ok("the run with only amounts and notes")
		b.wantIDs(map[string]string{"clients": "1 2", "bills": "1 2 3", "amounts": "2 3", "notes": "1 2"})
	}},
	{"Replace it: tables that point at each other are created again", func(b *bench) {
		b.loop()
		b.plan.Options.Existing = "replace"
		b.source(`UPDATE teams SET lead_id = 2`, `INSERT INTO staff VALUES (3, 1)`, `INSERT INTO notes VALUES (2)`)
		for _, why := range []string{"the second run", "a third run"} {
			b.ok(why)
			b.wantIDs(map[string]string{"staff": "1 2 3", "teams": "1", "notes": "1 2"})
			b.wantKeys(map[string]string{"staff": "teams", "teams": "staff"})
		}
	}},
	{"Replace it: a longer loop with tables around it", func(b *bench) {
		// a → b → c → a, with two keys from a to b and one to itself; low
		// hangs on the loop, and the loop on top. b's key to top comes first, so
		// on SQLite, which numbers keys, it takes the name of the one to c.
		b.source(`CREATE TABLE top (id INTEGER PRIMARY KEY)`,
			`CREATE TABLE a (id INTEGER PRIMARY KEY, b_id INTEGER REFERENCES b (id), b_too INTEGER REFERENCES b (id), up INTEGER REFERENCES a (id))`,
			`CREATE TABLE b (id INTEGER PRIMARY KEY, top_id INTEGER REFERENCES top (id), c_id INTEGER REFERENCES c (id))`,
			`CREATE TABLE c (id INTEGER PRIMARY KEY, a_id INTEGER REFERENCES a (id))`,
			`CREATE TABLE low (id INTEGER PRIMARY KEY, a_id INTEGER NOT NULL REFERENCES a (id))`,
			`INSERT INTO top VALUES (1)`, `INSERT INTO a VALUES (1, NULL, NULL, NULL), (2, NULL, NULL, 1)`, `INSERT INTO c VALUES (1, 1)`, `INSERT INTO b VALUES (1, 1, 1)`,
			`UPDATE a SET b_id = 1, b_too = 1`, `INSERT INTO low VALUES (1, 2)`)
		b.set(nil)
		b.ok("the first run")
		b.plan.Options.Existing = "replace"
		b.ok("the second run")
		b.wantKeys(map[string]string{"a": "a b b", "b": "c top", "c": "a", "low": "a"})
	}},
	{"Replace it: a chain of keys that only the target has", func(b *bench) {
		// b → c → a: the plan knows no keys, so in its order c comes before b
		// and a before c.
		b.source(`CREATE TABLE a (id INTEGER PRIMARY KEY, v INTEGER)`, `CREATE TABLE b (id INTEGER PRIMARY KEY, v INTEGER)`, `CREATE TABLE c (id INTEGER PRIMARY KEY, v INTEGER)`,
			`INSERT INTO a VALUES (1, 1)`, `INSERT INTO b VALUES (1, 1)`, `INSERT INTO c VALUES (1, 1)`)
		b.set(nil)
		b.target(`CREATE TABLE [a] ({id} `+b.keyType()+` NOT NULL PRIMARY KEY, {v} `+b.keyType()+`)`,
			`CREATE TABLE [c] ({id} `+b.keyType()+` NOT NULL PRIMARY KEY, {v} `+b.keyType()+b.refs("c_a", "v", "a")+`)`,
			`CREATE TABLE [b] ({id} `+b.keyType()+` NOT NULL PRIMARY KEY, {v} `+b.keyType()+b.refs("b_c", "v", "c")+`)`,
			`INSERT INTO [a] VALUES (1, 1)`, `INSERT INTO [c] VALUES (1, 1)`, `INSERT INTO [b] VALUES (1, 1)`)
		b.plan.Options.Existing = "replace"
		b.ok("the run")
		b.wantKeys(map[string]string{"a": "", "b": "", "c": ""})
	}},
	{"Replace it: a looped table that can't be dropped says what it lost", func(b *bench) {
		if b.dst.engine() != MSSQL {
			b.Skip("a view that holds on to its table")
		}
		b.loop()
		b.target(`CREATE VIEW [held] WITH SCHEMABINDING AS SELECT {id} FROM [staff]`)
		b.plan.Options.Existing = "replace"
		v := b.run()
		if s := tableRun(v, "staff"); s.Status != "failed" || !strings.Contains(strings.Join(s.Notes, " "), "fk_staff_0") {
			b.Fatal(b.show(v))
		}
		if n := strings.Join(tableRun(v, "teams").Notes, " "); strings.Contains(n, "still there") {
			b.Errorf("teams was dropped, but says %q", n)
		}
		b.wantIDs(map[string]string{"staff": "1 2"})
	}},
	{"rows that don't fit a loop's key", func(b *bench) {
		b.source(`PRAGMA foreign_keys = OFF; CREATE TABLE staff (id INTEGER PRIMARY KEY, team_id INTEGER REFERENCES teams (id)); CREATE TABLE teams (id INTEGER PRIMARY KEY, lead_id INTEGER REFERENCES staff (id));
			INSERT INTO staff VALUES (1, 7), (2, 1); INSERT INTO teams VALUES (1, 1)`)
		b.set(nil)
		b.ok("the run")
		if n := strings.Join(tableRun(b.last, "staff").Notes, " "); !strings.Contains(n, "foreign key fk_staff_0 was not created") {
			b.Errorf("staff says %q", n)
		}
		b.wantKeys(map[string]string{"staff": "", "teams": "staff"})
		b.wantIDs(map[string]string{"staff": "1 2", "teams": "1"})
	}},
	{"partitions of a linked table belong to it", func(b *bench) {
		if b.dst.engine() != Postgres {
			b.Skip("PostgreSQL partitions")
		}
		b.source(`CREATE TABLE places (id INTEGER PRIMARY KEY)`, `CREATE TABLE events (id INTEGER, day INTEGER, place_id INTEGER REFERENCES places (id))`,
			`INSERT INTO places VALUES (1)`, `INSERT INTO events VALUES (1, 5, 1), (2, 15, 1)`)
		b.set(nil)
		b.target(`CREATE TABLE [places] (id bigint PRIMARY KEY)`, `CREATE TABLE [events] (id bigint, day bigint, place_id bigint REFERENCES [places] (id)) PARTITION BY RANGE (day)`,
			`CREATE TABLE [events_1] PARTITION OF [events] FOR VALUES FROM (0) TO (10)`, `CREATE TABLE [events_2] PARTITION OF [events] FOR VALUES FROM (10) TO (20) PARTITION BY RANGE (day)`,
			`CREATE TABLE [events_2a] PARTITION OF [events_2] FOR VALUES FROM (10) TO (20)`)
		b.ok("the first run")
		b.source(`UPDATE events SET day = day + 1`)
		b.ok("the second run")
		// Outside the run, its own two keys are named (the first run added one)
		// and not those of its partitions, which can't be removed on their own.
		b.plan.Options.Existing = "replace"
		named(b.plan, "events").Include = false
		b.refused("events references places")
		if v := b.run(); strings.Count(v.Error, "events references places") != 2 || strings.Count(v.Error, "references") != 2 {
			b.Error(v.Error)
		}
	}},
}

// loop runs a migration of two tables that reference each other, with rows
// that do, and of one table on its own.
func (b *bench) loop() {
	b.Helper()
	b.source(`CREATE TABLE staff (id INTEGER PRIMARY KEY, team_id INTEGER REFERENCES teams (id))`, `CREATE TABLE teams (id INTEGER PRIMARY KEY, lead_id INTEGER REFERENCES staff (id))`,
		`CREATE TABLE notes (id INTEGER PRIMARY KEY)`,
		`INSERT INTO staff VALUES (1, NULL)`, `INSERT INTO teams VALUES (1, 1)`, `UPDATE staff SET team_id = 1`, `INSERT INTO staff VALUES (2, 1)`, `INSERT INTO notes VALUES (1)`)
	b.set(nil)
	b.ok("the first run")
	b.wantKeys(map[string]string{"staff": "teams", "teams": "staff"})
}

// wantKeys checks which tables each table references.
func (b *bench) wantKeys(want map[string]string) {
	b.Helper()
	for table, refs := range want {
		var got []string
		for _, fk := range b.table(table).ForeignKeys {
			got = append(got, fk.RefTable.Name)
		}
		slices.Sort(got)
		if s := strings.Join(got, " "); s != refs {
			b.Errorf("%s references %q, want %q", table, s, refs)
		}
	}
}

// keyType is the type a source INTEGER gets on the target.
func (b *bench) keyType() string {
	return typeFor(targetOf(b.dst), canon{T: "int", Bits: 64}, use{}).Type
}

// refs writes a foreign key inside CREATE TABLE.
func (b *bench) refs(name, col, table string) string {
	return `, CONSTRAINT {` + name + `} FOREIGN KEY ({` + col + `}) REFERENCES [` + table + `] ({id})`
}

func TestReplaceLinkedRows(t *testing.T) {
	for _, c := range replaceCases {
		t.Run(c.name, func(t *testing.T) { c.run(localBench(t)) })
	}
}

func TestIntegrationReplaceLinkedRows(t *testing.T) {
	for _, tg := range testTargets {
		t.Run(tg.id, func(t *testing.T) {
			if os.Getenv(tg.env+"HOST") == "" {
				t.Skip(tg.env + "HOST not set")
			}
			t.Parallel()
			turns := make(chan struct{}, 3) // cases at a time on one server
			if tg.id == "yugabytedb" {
				turns = make(chan struct{}, 1) // schema changes at the same time fail there
			}
			for _, c := range replaceCases {
				t.Run(c.name, func(t *testing.T) {
					t.Parallel()
					turns <- struct{}{}
					t.Cleanup(func() { <-turns })
					c.run(serverBench(t, tg))
				})
			}
		})
	}
}

// TestReplaceEmptiesAndSaysSo covers runs that end after a table was emptied
// with the one it references, before its own turn.
func TestReplaceEmptiesAndSaysSo(t *testing.T) {
	empty := func(b *bench, v JobView, table string) {
		b.Helper()
		if n := strings.Join(tableRun(v, table).Notes, " "); !strings.Contains(n, "removed together with those of clients") || b.ids(table) != "" {
			b.Errorf("%s: %s", table, b.show(v))
		}
	}
	t.Run("a parent fails after its first rows are saved", func(t *testing.T) {
		b := localBench(t)
		b.shop(func(p *Plan) { named(p, "customers").Columns[1].Nullable = false })
		b.source(`WITH RECURSIVE n (i) AS (SELECT 3 UNION ALL SELECT i + 1 FROM n WHERE i < 20600) INSERT INTO customers SELECT i, CASE WHEN i < 20600 THEN 'x' END FROM n`)
		v := b.run()
		if c := tableRun(v, "clients"); c.Status != "failed" || !strings.Contains(c.Error, "the first 20000 rows were copied") {
			t.Fatal(b.show(v))
		}
		for _, n := range []string{"bills", "amounts"} {
			if s := tableRun(v, n); s.Status != "skipped" || strings.Contains(s.Error, "unchanged") {
				t.Errorf("%s: %s", n, b.show(v))
			}
			empty(b, v, n)
		}
	})
	t.Run("someone stops the run", func(t *testing.T) {
		b := localBench(t)
		b.shop(nil)
		b.source(`WITH RECURSIVE n (i) AS (SELECT 4 UNION ALL SELECT i + 1 FROM n WHERE i < 400000) INSERT INTO bills SELECT i, 1, i FROM n`)
		j := NewJob("test", b.plan)
		done := make(chan struct{})
		go func() { defer close(done); j.Run(b.ctx, b.plan, b.src, b.dst) }()
		for tableRun(j.View(), "clients").Status != "indexing" {
			select {
			case <-done:
				t.Fatal(b.show(j.View()))
			case <-time.After(time.Millisecond):
			}
		}
		j.Cancel()
		<-done
		v := j.View()
		if v.Status != "cancelled" || tableRun(v, "amounts").Status != "cancelled" {
			t.Fatal(b.show(v))
		}
		empty(b, v, "amounts")
	})
	t.Run("another table fails and the run stops", func(t *testing.T) {
		b := localBench(t)
		b.shop(func(p *Plan) { named(p, "bills").Columns[2].Nullable = false })
		b.source(`UPDATE bills SET total = NULL`)
		b.plan.Options.StopOnError = true
		v := b.run()
		if tableRun(v, "bills").Status != "failed" || tableRun(v, "amounts").Status != "skipped" {
			t.Fatal(b.show(v))
		}
		empty(b, v, "bills")
		empty(b, v, "amounts")
	})
}

// Two tables with one target name: the second finds what the first made.
func TestReplaceSharedTarget(t *testing.T) {
	b := localBench(t)
	b.source(`CREATE TABLE a (id INTEGER PRIMARY KEY)`, `CREATE TABLE b (id INTEGER PRIMARY KEY)`, `INSERT INTO a VALUES (1)`, `INSERT INTO b VALUES (2)`)
	b.set(func(p *Plan) { p.Tables[0].Target, p.Tables[1].Target = "both", "both" })
	b.run()
	b.wantIDs(map[string]string{"both": "2"})
}

// Past its limits, holding back stops: what waits goes in as it came, and so
// do all later rows, for the server to judge.
func TestHoldsBackOnlySoMuch(t *testing.T) {
	cols := []copyCol{{target: "id", sk: canon{T: "int"}}, {target: "up", sk: canon{T: "int"}}}
	ref := driver.ObjectRef{Name: "tree"}
	tree := &driver.Table{ForeignKeys: []driver.ForeignKey{{Table: &ref, RefTable: ref, Columns: []string{"up"}, RefColumns: []string{"ID"}}}}
	arrive := func(w *waiting, id, up any) string {
		var out []string
		for _, h := range w.arrive([]any{id, up}, []any{id, up}, cols, 100) {
			out = append(out, fmt.Sprint(h.row[0]))
		}
		return strings.Join(out, " ")
	}
	check := func(w *waiting, rows [][3]any) {
		t.Helper()
		for _, r := range rows {
			if got := arrive(w, r[0], r[1]); got != r[2] {
				t.Errorf("row %v let in %q, want %q", r[:2], got, r[2])
			}
		}
		if rest, _ := w.rest(); len(rest) != 0 || w.bytes != 0 {
			t.Errorf("%d rows and %d bytes were left", len(rest), w.bytes)
		}
	}
	w := newWaiting(tree, cols)
	check(w, [][3]any{{1, 3, ""}, {2, 3, ""}, {3, nil, "3 1 2"}, {4, 1, "4"}})
	w = newWaiting(tree, cols)
	w.maxBytes = 3 * (100 + heldOverhead)
	check(w, [][3]any{{1, 9, ""}, {2, 8, ""}, {3, 9, ""}, {4, 7, "1 2 3 4"}, {5, 6, "5"}})
	w = newWaiting(tree, cols)
	w.maxSeen = 2
	check(w, [][3]any{{1, nil, "1"}, {2, 9, ""}, {3, 1, "3"}, {4, 1, "4 2"}, {5, 6, "5"}})
}

// The SQL shown for a looped table on SQLite adds its key as the run does.
func TestPreviewLoop(t *testing.T) {
	b := localBench(t)
	b.source(`CREATE TABLE staff (id INTEGER PRIMARY KEY, team_id INTEGER REFERENCES teams (id), boss_id INTEGER REFERENCES staff (id))`,
		`CREATE TABLE teams (id INTEGER PRIMARY KEY, lead_id INTEGER REFERENCES staff (id))`, `CREATE INDEX staff_team ON staff (team_id)`)
	b.set(nil)
	for _, name := range []string{"staff", "teams"} {
		stmts, err := Preview(b.plan, name, b.dst)
		if err != nil {
			t.Fatal(err)
		}
		if err := execOn(b.ctx, b.dst, stmts...); err != nil {
			t.Fatalf("%v\n%s", err, strings.Join(stmts, ";\n"))
		}
	}
	b.wantKeys(map[string]string{"staff": "staff teams", "teams": "staff"})
	if n := len(b.table("staff").Indexes); n != 1 {
		t.Errorf("staff has %d indexes", n)
	}
}
