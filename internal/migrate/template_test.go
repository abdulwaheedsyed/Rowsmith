package migrate

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"rowsmith/internal/driver"
)

// shopPlan is a freshly proposed plan for two tables, as BuildPlan makes it.
func shopPlan() *Plan {
	col := func(name, from, to string, null bool) *ColumnPlan {
		return &ColumnPlan{Source: name, SourceType: from, SourceNullable: null, Target: name, Type: to, Nullable: null, Include: true, Notes: []string{}}
	}
	return &Plan{SourceEngine: MySQL, TargetEngine: Postgres, Options: Options{NameCase: "keep", Existing: "replace", ExistingRows: "append", Data: true,
		Indexes: true, ForeignKeys: true, Verify: "contents"},
		Tables: []*TablePlan{
			{Source: driver.ObjectRef{Name: "customers"}, Target: "customers", Include: true, PrimaryKey: []string{"id"},
				Columns: []*ColumnPlan{col("id", "int", "integer", false), col("name", "varchar(80)", "character varying(80)", false), col("notes", "text", "text", true)},
				Indexes: []*IndexPlan{{Name: "by_name", Columns: []string{"name"}, Include: true}}},
			{Source: driver.ObjectRef{Name: "orders"}, Target: "orders", Include: true, PrimaryKey: []string{"id"},
				Columns:     []*ColumnPlan{col("id", "int", "integer", false), col("customer_id", "int", "integer", false), col("total", "decimal(10,2)", "numeric(10,2)", false)},
				Indexes:     []*IndexPlan{{Name: "by_customer", Columns: []string{"customer_id"}, Include: true}},
				ForeignKeys: []*FKPlan{{Name: "orders_customer", Columns: []string{"customer_id"}, RefTable: "customers", RefColumns: []string{"id"}, Include: true}}},
		}}
}

// reviewed is the same plan after someone changed it.
func reviewed() *Plan {
	p := shopPlan()
	p.Tables[0].Target = "clients"
	p.Tables[0].Columns[1].Target, p.Tables[0].Columns[1].Type, p.Tables[0].Columns[1].Nullable = "full_name", "text", true
	p.Tables[0].Columns[2].Include = false
	p.Tables[0].Indexes[0].Include = false
	p.Tables[1].ForeignKeys[0].Include = false
	return p
}

func kinds(changes []Change) string {
	out := []string{}
	for _, c := range changes {
		s := c.Kind + ":" + c.Table
		if c.Name != "" {
			s += "." + c.Name
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func TestChoicesRoundTrip(t *testing.T) {
	c := ChoicesOf(reviewed())
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var back Choices
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	p := shopPlan()
	if got := back.Apply(p, false); got == nil || len(got) != 0 {
		t.Fatalf("an unchanged source reported %v", got)
	}
	if want := reviewed(); !reflect.DeepEqual(p, want) {
		got, _ := json.Marshal(p)
		exp, _ := json.Marshal(want)
		t.Fatalf("the review did not come back:\n got %s\nwant %s", got, exp)
	}
	if back.Included() != 2 {
		t.Fatalf("included = %d", back.Included())
	}
}

// Definitions read from a database can hold credentials (a ClickHouse
// engine clause, for one), so only what the review edits is kept.
func TestChoicesHoldNoDefinitions(t *testing.T) {
	const secret = "s3cr3t-key"
	p, def := shopPlan(), "'"+secret+"'"
	p.Warnings, p.TypeChoices = []string{secret}, []string{secret}
	p.Skipped, p.Objects = []ObjectNote{{Name: secret, Reason: secret}}, []ObjectNote{{Name: secret}}
	tp := p.Tables[0]
	tp.Options = map[string]string{"engine": "S3('https://bucket/x', 'id', " + def + ")"}
	tp.Comment, tp.Notes, tp.Checks = secret, []string{secret}, []driver.Check{{Name: secret, Expression: secret}}
	c := tp.Columns[1]
	c.Default, c.Comment, c.Generated, c.OnUpdate, c.Collation, c.Values, c.Notes = &def, secret, secret, secret, secret, []string{secret}, []string{secret}
	tp.Indexes[0].Where, tp.Indexes[0].Note, tp.Indexes[0].Type = secret, secret, secret
	b, _ := json.Marshal(ChoicesOf(p))
	if strings.Contains(string(b), secret) {
		t.Fatalf("a template kept a definition from the database: %s", b)
	}
}

func TestApplyReportsChanges(t *testing.T) {
	find := func(p *Plan, table, col string) *ColumnPlan {
		for _, tp := range p.Tables {
			for _, c := range tp.Columns {
				if tp.Source.Name == table && c.Source == col {
					return c
				}
			}
		}
		t.Fatalf("no column %s.%s", table, col)
		return nil
	}
	extra := func() *TablePlan {
		return &TablePlan{Source: driver.ObjectRef{Name: "refunds"}, Target: "refunds", Include: true, PrimaryKey: []string{"id"},
			Columns: []*ColumnPlan{{Source: "id", SourceType: "int", Target: "id", Type: "integer", Include: true}}}
	}
	cases := []struct {
		name      string
		save      func(p *Plan)
		newTables bool
		now       func(p *Plan)
		want      string
		check     func(t *testing.T, p *Plan, ch []Change)
	}{
		{name: "table gone", now: func(p *Plan) { p.Tables = p.Tables[1:] }, want: "table_missing:customers"},
		{name: "table left out and gone", save: func(p *Plan) { p.Tables[0].Include = false }, now: func(p *Plan) { p.Tables = p.Tables[1:] }},
		{name: "table there but unreadable", now: func(p *Plan) {
			p.Tables = p.Tables[1:]
			p.Skipped = append(p.Skipped, ObjectNote{"customers", "table", "could not be read: permission denied"})
		}, want: "table_unreadable:customers", check: func(t *testing.T, p *Plan, ch []Change) {
			if ch[0].Reason != "could not be read: permission denied" {
				t.Errorf("reason = %q", ch[0].Reason)
			}
		}},
		{name: "new table, left out", now: func(p *Plan) { p.Tables = append(p.Tables, extra()) }, want: "table_new:refunds",
			check: func(t *testing.T, p *Plan, ch []Change) {
				if p.Tables[2].Include || ch[0].Included {
					t.Error("a new table was included without being asked for")
				}
			}},
		{name: "new table, wanted", newTables: true, now: func(p *Plan) { p.Tables = append(p.Tables, extra()) }, want: "table_new:refunds",
			check: func(t *testing.T, p *Plan, ch []Change) {
				if !p.Tables[2].Include || !ch[0].Included {
					t.Error("a new table was left out")
				}
			}},
		{name: "new table whose name is taken", newTables: true, save: func(p *Plan) { p.Tables[1].Target = "Refunds" },
			now: func(p *Plan) { p.Tables = append(p.Tables, extra()) }, want: "table_new:refunds",
			check: func(t *testing.T, p *Plan, ch []Change) {
				if p.Tables[2].Include || ch[0].Included || !strings.Contains(ch[0].Reason, "orders") {
					t.Errorf("two tables would go into one name: %+v", ch[0])
				}
			}},
		{name: "new table the target can't take", newTables: true, now: func(p *Plan) {
			x := extra()
			x.Include, x.Notes = false, []string{"no primary key"}
			p.Tables = append(p.Tables, x)
		}, want: "table_new:refunds", check: func(t *testing.T, p *Plan, ch []Change) {
			if p.Tables[2].Include || ch[0].Reason != "no primary key" {
				t.Errorf("got %+v", ch[0])
			}
		}},
		{name: "table the target no longer takes", now: func(p *Plan) { p.Tables[0].Include, p.Tables[0].Notes = false, []string{"no primary key"} },
			want: "table_blocked:customers", check: func(t *testing.T, p *Plan, ch []Change) {
				if p.Tables[0].Include || ch[0].Reason != "no primary key" {
					t.Errorf("got %+v", ch[0])
				}
			}},
		{name: "column gone", now: func(p *Plan) { p.Tables[0].Columns = p.Tables[0].Columns[:2] }, want: "column_missing:customers.notes"},
		{name: "column left out and gone", save: func(p *Plan) { p.Tables[0].Columns[2].Include = false },
			now: func(p *Plan) { p.Tables[0].Columns = p.Tables[0].Columns[:2] }},
		{name: "new column", now: func(p *Plan) {
			p.Tables[0].Columns = append(p.Tables[0].Columns, &ColumnPlan{Source: "email", Target: "email", Type: "text", Include: true})
		}, want: "column_new:customers.email", check: func(t *testing.T, p *Plan, ch []Change) {
			if !find(p, "customers", "email").Include || !ch[0].Included {
				t.Error("a new column was left out")
			}
		}},
		{name: "new column in a table that is kept", save: func(p *Plan) { p.Options.Existing = "keep" }, now: func(p *Plan) {
			p.Options.Existing, p.Tables[0].Exists = "keep", true
			p.Tables[0].Columns = append(p.Tables[0].Columns, &ColumnPlan{Source: "email", Target: "email", Type: "text", Include: true})
			p.Tables[1].Columns = append(p.Tables[1].Columns, &ColumnPlan{Source: "paid", Target: "paid", Type: "boolean", Include: true})
		}, want: "column_new:customers.email column_new:orders.paid", check: func(t *testing.T, p *Plan, ch []Change) {
			if find(p, "customers", "email").Include || ch[0].Included || ch[0].Reason != "" {
				t.Errorf("rows would go into a column the kept table doesn't have: %+v", ch[0])
			}
			if !find(p, "orders", "paid").Include || !ch[1].Included {
				t.Error("a new column of a table that will be created was left out")
			}
		}},
		{name: "new field in a collection that is kept", save: func(p *Plan) { p.TargetEngine = MongoDB }, now: func(p *Plan) {
			p.TargetEngine, p.Options.Existing, p.Tables[0].Exists = MongoDB, "keep", true
			p.Tables[0].Columns = append(p.Tables[0].Columns, &ColumnPlan{Source: "email", Target: "email", Type: "string", Include: true})
		}, want: "column_new:customers.email", check: func(t *testing.T, p *Plan, ch []Change) {
			if !find(p, "customers", "email").Include {
				t.Error("documents take any field, and this one was left out")
			}
		}},
		{name: "new column whose name is taken", save: func(p *Plan) { p.Tables[0].Columns[1].Target = "Email" }, now: func(p *Plan) {
			p.Tables[0].Columns = append(p.Tables[0].Columns, &ColumnPlan{Source: "email", Target: "email", Type: "text", Include: true})
		}, want: "column_new:customers.email", check: func(t *testing.T, p *Plan, ch []Change) {
			if find(p, "customers", "email").Include || ch[0].Included || !strings.Contains(ch[0].Reason, "name") {
				t.Errorf("two columns would share a name: %+v", ch[0])
			}
		}},
		{name: "new column in a table left out", save: func(p *Plan) { p.Tables[0].Include = false }, now: func(p *Plan) {
			p.Tables[0].Columns = append(p.Tables[0].Columns, &ColumnPlan{Source: "email", Target: "email", Type: "text", Include: true})
		}},
		{name: "type changed", now: func(p *Plan) {
			c := find(p, "customers", "name")
			c.SourceType, c.Type = "varchar(200)", "character varying(200)"
		}, want: "column_type:customers.name", check: func(t *testing.T, p *Plan, ch []Change) {
			want := Change{Kind: "column_type", Table: "customers", Name: "name", Was: "varchar(80)", Now: "varchar(200)", Kept: "character varying(80)",
				Proposed: "character varying(200)", Included: true}
			if ch[0] != want || find(p, "customers", "name").Type != "character varying(80)" {
				t.Errorf("got %+v", ch[0])
			}
		}},
		{name: "column now allows NULL", now: func(p *Plan) {
			c := find(p, "customers", "name")
			c.SourceNullable, c.Nullable = true, true
		}, want: "column_nullable:customers.name", check: func(t *testing.T, p *Plan, ch []Change) {
			if find(p, "customers", "name").Nullable {
				t.Error("the saved choice was overridden")
			}
		}},
		{name: "NULL allowed on both sides already", save: func(p *Plan) { p.Tables[0].Columns[1].Nullable = true }, now: func(p *Plan) {
			c := find(p, "customers", "name")
			c.SourceNullable, c.Nullable = true, true
		}},
		{name: "column joined the primary key", save: func(p *Plan) { p.Tables[1].Columns[1].Include = false }, now: func(p *Plan) {
			p.Tables[1].PrimaryKey = []string{"id", "customer_id"}
		}, check: func(t *testing.T, p *Plan, ch []Change) {
			if !find(p, "orders", "customer_id").Include {
				t.Error("a primary key column was left out")
			}
		}},
		{name: "index and foreign key gone", now: func(p *Plan) { p.Tables[1].Indexes, p.Tables[1].ForeignKeys = nil, nil },
			want: "index_missing:orders.by_customer key_missing:orders.orders_customer"},
		{name: "index under another generated name", save: func(p *Plan) { p.Tables[1].Indexes[0].Include = false },
			now: func(p *Plan) { p.Tables[1].Indexes[0].Name = "orders_by_customer" }, check: func(t *testing.T, p *Plan, ch []Change) {
				if p.Tables[1].Indexes[0].Include {
					t.Error("the choice for the index was lost")
				}
			}},
		{name: "new index", now: func(p *Plan) {
			p.Tables[1].Indexes = append(p.Tables[1].Indexes, &IndexPlan{Name: "by_total", Columns: []string{"total"}, Include: true})
		}, want: "index_new:orders.by_total"},
		{name: "index the target no longer takes", now: func(p *Plan) { p.Tables[1].Indexes[0].Include, p.Tables[1].Indexes[0].Note = false, "a partial index" },
			want: "index_missing:orders.by_customer", check: func(t *testing.T, p *Plan, ch []Change) {
				if p.Tables[1].Indexes[0].Include || ch[0].Reason != "a partial index" {
					t.Errorf("got %+v", ch[0])
				}
			}},
		{name: "document stores have no types to keep", save: func(p *Plan) { p.TargetEngine = MongoDB }, now: func(p *Plan) {
			p.TargetEngine = MongoDB
			c := find(p, "customers", "name")
			c.SourceType, c.Type = "json", "object"
		}, check: func(t *testing.T, p *Plan, ch []Change) {
			if find(p, "customers", "name").Type != "object" {
				t.Error("an old type was kept where the review shows none")
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			was := shopPlan()
			if tc.save != nil {
				tc.save(was)
			}
			c := ChoicesOf(was)
			p := shopPlan()
			tc.now(p)
			ch := c.Apply(p, tc.newTables)
			if got := kinds(ch); got != tc.want {
				t.Fatalf("changes = %q, want %q", got, tc.want)
			}
			if tc.check != nil {
				tc.check(t, p, ch)
			}
		})
	}
}

// The badge for tables that exist on the target follows the saved name.
func TestApplyChecksRenamedTargets(t *testing.T) {
	p := shopPlan()
	p.existing = map[string]bool{"clients": true, "orders": true}
	p.Tables[0].Exists, p.Tables[1].Exists = false, true
	ChoicesOf(reviewed()).Apply(p, false)
	if !p.Tables[0].Exists || !p.Tables[1].Exists {
		t.Fatalf("exists = %v, %v", p.Tables[0].Exists, p.Tables[1].Exists)
	}
}
