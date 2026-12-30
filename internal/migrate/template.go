package migrate

import (
	"slices"
	"strings"
)

// Choices are what a person decided while reviewing a plan, kept so the
// migration can be repeated. They hold only what the review lets them edit:
// defaults, comments, checks, table options and notes come from the database
// and are read again each time, because a definition can hold a credential
// (a ClickHouse engine clause, for one) and goes stale.
type Choices struct {
	Options Options       `json:"options"`
	Tables  []TableChoice `json:"tables"`
}

type TableChoice struct {
	Source      string         `json:"source"`
	Target      string         `json:"target"`
	Include     bool           `json:"include"`
	Columns     []ColumnChoice `json:"columns"`
	Indexes     []KeyChoice    `json:"indexes,omitempty"`
	ForeignKeys []KeyChoice    `json:"foreignKeys,omitempty"`
}

type ColumnChoice struct {
	Source         string `json:"source"`
	SourceType     string `json:"sourceType"`
	SourceNullable bool   `json:"sourceNullable"`
	Target         string `json:"target"`
	Type           string `json:"type"`
	Nullable       bool   `json:"nullable"`
	Include        bool   `json:"include"`
}

// KeyChoice is an index or a foreign key. Names are generated for the
// target and can change with its other tables, so the columns identify it.
type KeyChoice struct {
	Name    string `json:"name"`
	Columns string `json:"columns"`
	Refs    string `json:"refs,omitempty"` // foreign keys: the table and columns they point to
	Include bool   `json:"include"`
}

func (k KeyChoice) label() string {
	if k.Name == "" {
		return "(" + k.Columns + ")" // MongoDB indexes have no name in the plan
	}
	return k.Name
}

// Change is a difference between the source when the choices were saved and
// the source now. The kinds are table_missing, table_unreadable, table_new,
// table_blocked, column_missing, column_new, column_type, column_nullable,
// index_missing, index_new, key_missing and key_new.
type Change struct {
	Kind     string `json:"kind"`
	Table    string `json:"table"`
	Name     string `json:"name,omitempty"` // the column, index or foreign key
	Was      string `json:"was,omitempty"`
	Now      string `json:"now,omitempty"`
	Kept     string `json:"kept,omitempty"`     // the saved type, which stays
	Proposed string `json:"proposed,omitempty"` // the type a new plan would use
	Reason   string `json:"reason,omitempty"`
	Included bool   `json:"included"` // it is part of the plan
}

// ChoicesOf extracts the decisions from a reviewed plan.
func ChoicesOf(p *Plan) *Choices {
	c := &Choices{Options: p.Options, Tables: []TableChoice{}}
	c.Options.normalize()
	for _, t := range p.Tables {
		tc := TableChoice{Source: t.Source.Name, Target: t.Target, Include: t.Include, Columns: []ColumnChoice{}}
		for _, col := range t.Columns {
			tc.Columns = append(tc.Columns, ColumnChoice{Source: col.Source, SourceType: col.SourceType, SourceNullable: col.SourceNullable,
				Target: col.Target, Type: col.Type, Nullable: col.Nullable, Include: col.Include})
		}
		for _, ix := range t.Indexes {
			tc.Indexes = append(tc.Indexes, indexKey(ix))
		}
		for _, fk := range t.ForeignKeys {
			tc.ForeignKeys = append(tc.ForeignKeys, foreignKey(fk))
		}
		c.Tables = append(c.Tables, tc)
	}
	return c
}

func indexKey(ix *IndexPlan) KeyChoice {
	return KeyChoice{Name: ix.Name, Columns: strings.Join(ix.Columns, ", "), Include: ix.Include}
}

func foreignKey(fk *FKPlan) KeyChoice {
	return KeyChoice{Name: fk.Name, Columns: strings.Join(fk.Columns, ", "), Refs: fk.RefTable + "(" + strings.Join(fk.RefColumns, ", ") + ")", Include: fk.Include}
}

// Included counts the tables the choices copy.
func (c *Choices) Included() int {
	n := 0
	for _, t := range c.Tables {
		if t.Include {
			n++
		}
	}
	return n
}

// Apply lays the choices over a plan just made from the source as it is
// now, and reports what changed since they were saved. Tables added to the
// source since are copied only if newTables is set. Changes to tables and
// columns the choices leave out are not reported.
func (c *Choices) Apply(p *Plan, newTables bool) []Change {
	changes := []Change{}
	present, skipped := map[string]bool{}, map[string]string{}
	for _, t := range p.Tables {
		present[t.Source.Name] = true
	}
	for _, s := range p.Skipped {
		skipped[s.Name] = s.Reason
	}
	saved, taken := map[string]*TableChoice{}, map[string]string{}
	for i := range c.Tables {
		tc := &c.Tables[i]
		saved[tc.Source] = tc
		if !tc.Include {
			continue
		}
		if present[tc.Source] {
			taken[strings.ToLower(tc.Target)] = tc.Source
		} else if reason, ok := skipped[tc.Source]; ok {
			changes = append(changes, Change{Kind: "table_unreadable", Table: tc.Source, Reason: reason})
		} else {
			changes = append(changes, Change{Kind: "table_missing", Table: tc.Source})
		}
	}
	for _, t := range p.Tables {
		tc := saved[t.Source.Name]
		if tc == nil {
			ch := Change{Kind: "table_new", Table: t.Source.Name}
			if !t.Include {
				ch.Reason = strings.Join(t.Notes, "; ")
			} else if by := taken[strings.ToLower(t.Target)]; by != "" && newTables {
				ch.Reason = "its name on the target is taken by " + by
			}
			t.Include = t.Include && newTables && ch.Reason == ""
			if ch.Included = t.Include; t.Include {
				taken[strings.ToLower(t.Target)] = t.Source.Name
			}
			changes = append(changes, ch)
			continue
		}
		t.Target = tc.Target
		if p.existing != nil {
			t.Exists = p.existing[strings.ToLower(t.Target)]
		}
		if tc.Include && !t.Include {
			changes = append(changes, Change{Kind: "table_blocked", Table: t.Source.Name, Reason: strings.Join(t.Notes, "; ")})
		}
		t.Include = t.Include && tc.Include
		// The choices inside a table left out are kept too, for whoever ticks it.
		untyped := docStore(p.TargetEngine)
		inside := tc.columns(t, untyped, t.Exists && p.Options.Existing == "keep" && !untyped)
		inside = append(inside, tc.keys(t)...)
		if t.Include {
			changes = append(changes, inside...)
		}
	}
	return changes
}

// columns applies the column choices. With fixed, the table on the target
// stays as it is, so a column added to the source is left out: copying it
// would fail, unless someone added it there too.
func (tc *TableChoice) columns(t *TablePlan, untyped, fixed bool) []Change {
	var changes []Change
	present := map[string]bool{}
	for _, c := range t.Columns {
		present[c.Source] = true
	}
	saved, taken := map[string]ColumnChoice{}, map[string]string{}
	for _, s := range tc.Columns {
		saved[s.Source] = s
		if s.Include && present[s.Source] {
			taken[strings.ToLower(s.Target)] = s.Source
		} else if s.Include {
			changes = append(changes, Change{Kind: "column_missing", Table: t.Source.Name, Name: s.Source})
		}
	}
	for _, c := range t.Columns {
		s, ok := saved[c.Source]
		if !ok {
			ch := Change{Kind: "column_new", Table: t.Source.Name, Name: c.Source, Now: c.SourceType}
			if !c.Include {
				ch.Reason = strings.Join(c.Notes, "; ")
			} else if by := taken[strings.ToLower(c.Target)]; by != "" {
				c.Include, ch.Reason = false, "its name on the target is taken by "+by
			} else if fixed {
				c.Include = false
			} else {
				taken[strings.ToLower(c.Target)] = c.Source
			}
			ch.Included = c.Include
			changes = append(changes, ch)
			continue
		}
		c.Target = s.Target
		// The review fixes these for key columns, so they aren't choices.
		if !slices.Contains(t.PrimaryKey, c.Source) {
			c.Include = s.Include
		}
		if untyped {
			continue // the review shows no types or nullability: values keep the source's
		}
		if !slices.Contains(t.PrimaryKey, c.Source) {
			c.Nullable = s.Nullable
		}
		proposed := c.Type
		if s.Type != c.Type {
			c.Type, c.Lossy = s.Type, false
		}
		if c.Include && s.SourceType != c.SourceType {
			changes = append(changes, Change{Kind: "column_type", Table: t.Source.Name, Name: c.Source, Was: s.SourceType, Now: c.SourceType,
				Kept: s.Type, Proposed: proposed, Included: true})
		}
		if c.Include && c.SourceNullable && !s.SourceNullable && !c.Nullable {
			changes = append(changes, Change{Kind: "column_nullable", Table: t.Source.Name, Name: c.Source, Included: true})
		}
	}
	return changes
}

func (tc *TableChoice) keys(t *TablePlan) []Change {
	var changes []Change
	match := func(kind string, saved []KeyChoice, now []KeyChoice, set func(i int, include bool), note func(i int) string) {
		used := make([]bool, len(saved))
		find := func(k KeyChoice) int {
			for i, s := range saved {
				if !used[i] && s.Columns == k.Columns && s.Refs == k.Refs && s.Name == k.Name {
					return i
				}
			}
			for i, s := range saved {
				if !used[i] && s.Columns == k.Columns && s.Refs == k.Refs && k.Columns != "" {
					return i
				}
			}
			return -1
		}
		for i, k := range now {
			j := find(k)
			if j < 0 {
				if k.Include {
					changes = append(changes, Change{Kind: kind + "_new", Table: t.Source.Name, Name: k.label(), Included: true})
				}
				continue
			}
			used[j] = true
			if saved[j].Include && !k.Include && note(i) != "" {
				changes = append(changes, Change{Kind: kind + "_missing", Table: t.Source.Name, Name: k.label(), Reason: note(i)})
				continue
			}
			set(i, saved[j].Include)
		}
		for i, s := range saved {
			if !used[i] && s.Include {
				changes = append(changes, Change{Kind: kind + "_missing", Table: t.Source.Name, Name: s.label()})
			}
		}
	}
	indexes, fks := []KeyChoice{}, []KeyChoice{}
	for _, ix := range t.Indexes {
		indexes = append(indexes, indexKey(ix))
	}
	for _, fk := range t.ForeignKeys {
		fks = append(fks, foreignKey(fk))
	}
	match("index", tc.Indexes, indexes, func(i int, v bool) { t.Indexes[i].Include = v }, func(i int) string { return t.Indexes[i].Note })
	match("key", tc.ForeignKeys, fks, func(i int, v bool) { t.ForeignKeys[i].Include = v }, func(i int) string { return t.ForeignKeys[i].Note })
	return changes
}
