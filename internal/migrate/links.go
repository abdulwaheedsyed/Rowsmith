package migrate

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"slices"
	"strings"
	"sync"

	"rowsmith/internal/driver"
)

// links are the foreign keys between the kept tables whose rows a run
// replaces. They are read from the target, not the plan: its keys are the
// ones that refuse a delete or an insert, wherever they came from.
//
// A table is emptied in the transaction that loads its first rows, together
// with the tables that reference it, so either all of them keep their old
// rows or the new ones are on their way in.
type links struct {
	tables   map[string]*driver.Table // the target's tables, by source name
	parents  map[string][]string      // the tables each one references
	children map[string][]string      // the tables that reference each one
	unlink   map[string][]string      // columns to clear before a table can be emptied
	order    []string                 // parents first
	with     map[string]string        // emptied tables → the table whose turn emptied them
	loaded   map[string]bool          // tables whose first new rows are saved
	keys     map[string][]linkKey     // the keys behind parents, for tables to drop
}

type linkKey struct{ name, parent string }

// readLinks reads the links of the kept tables, and refuses the run when
// emptying them would fail or change rows that the plan doesn't mention.
// Nothing on the target has changed at that point.
func (r *run) readLinks(ctx context.Context, order []*TablePlan) error {
	if o := r.p.Options; o.Existing != "keep" || o.ExistingRows != "replace" || !o.Data {
		return nil
	}
	if _, ok := r.dst.Conn.(driver.LinkedImporter); !ok {
		return nil
	}
	r.phase("Reading the target's foreign keys")
	l := &links{parents: map[string][]string{}, children: map[string][]string{}, unlink: map[string][]string{}, with: map[string]string{}, loaded: map[string]bool{}}
	var err error
	if l.tables, err = r.existingTables(ctx, order); err != nil {
		return err
	}
	byRef := catalogNames(l.tables)
	var problems []string
	for _, tp := range order {
		name := tp.Source.Name
		t := l.tables[name]
		if t == nil {
			continue
		}
		for _, fk := range t.Referenced {
			child, _, err := r.referrer(ctx, byRef, fk)
			if err != nil {
				return err
			}
			switch {
			case child == name:
				col, problem, err := r.selfLink(ctx, t, fk)
				if err != nil {
					return err
				}
				if problem != "" {
					problems = append(problems, problem)
				} else if col != "" && !slices.Contains(l.unlink[name], col) {
					l.unlink[name] = append(l.unlink[name], col)
				}
			case child != "":
				if !slices.Contains(l.children[name], child) {
					l.children[name] = append(l.children[name], child)
					l.parents[child] = append(l.parents[child], name)
				}
			default:
				other := outsideName(fk)
				used, err := r.anyRow(ctx, *fk.Table, fk.Columns)
				if err != nil {
					return fmt.Errorf("could not check whether rows of %s point at %s: %w", other, t.Ref.Name, err)
				}
				if used {
					problems = append(problems, fmt.Sprintf("%s has rows that point at %s (foreign key %s), and this run doesn't replace them. Remove that key or those rows first, or copy %s too.",
						other, t.Ref.Name, fk.Name, other))
				}
			}
		}
	}
	for _, loop := range l.loops(order) {
		var names []string
		for _, n := range loop {
			names = append(names, l.tables[n].Ref.Name)
		}
		problems = append(problems, fmt.Sprintf("%s reference each other in a loop, so none of them can be emptied first. Remove one of the keys between them, run the migration, and add the key back.", list(names)))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, " ") + " Nothing was changed on the target.")
	}
	r.links = l
	return nil
}

// checkDrops reads the links between the tables to drop, and refuses the run
// when one outside it references them, with rows or without. Dropping a table
// would take the other one's key along or, where the server refuses that, end
// the run halfway; SQLite would apply the key's ON DELETE rule to the other
// table's rows. Nothing on the target has changed at that point.
func (r *run) checkDrops(ctx context.Context, order []*TablePlan) (*links, error) {
	if _, ok := r.dst.Conn.(driver.LinkedImporter); !ok {
		return nil, nil
	}
	r.phase("Reading the target's foreign keys")
	l := &links{parents: map[string][]string{}, children: map[string][]string{}, keys: map[string][]linkKey{}}
	var err error
	if l.tables, err = r.existingTables(ctx, order); err != nil {
		return nil, err
	}
	byRef := catalogNames(l.tables)
	var problems []string
	for _, tp := range order {
		name := tp.Source.Name
		t := l.tables[name]
		if t == nil {
			continue
		}
		for _, fk := range t.Referenced {
			child, top, err := r.referrer(ctx, byRef, fk)
			if err != nil {
				return nil, err
			}
			switch {
			case child == name:
			case child != "":
				l.children[name] = append(l.children[name], child)
				l.parents[child] = append(l.parents[child], name)
				l.keys[child] = append(l.keys[child], linkKey{fk.Name, name})
			case refKey(&top) != refKey(fk.Table) && slices.ContainsFunc(t.Referenced, func(o driver.ForeignKey) bool { return refKey(o.Table) == refKey(&top) }):
				// A partition's key comes from the table it belongs to.
			default:
				other := outsideName(fk)
				problems = append(problems, fmt.Sprintf("%s references %s (foreign key %s), and this run doesn't replace it. Remove that key first, or copy %s too.",
					other, t.Ref.Name, fk.Name, other))
			}
		}
	}
	if len(problems) > 0 {
		return nil, errors.New(strings.Join(problems, " ") + " Nothing was changed on the target.")
	}
	return l, nil
}

// openLoops makes tables that reference each other droppable where the server
// has no CASCADE: it drops the keys between them, or on SQLite, which can't,
// turns key checks off until done is called.
func (r *run) openLoops(ctx context.Context, order []*TablePlan, l *links) (done func()) {
	done = func() {}
	e := r.dst.engine()
	loops := l.loops(order)
	if len(loops) == 0 || family(e) == Postgres || e == Oracle {
		return done
	}
	if e == SQLite {
		if err := r.exec(ctx, []string{"PRAGMA foreign_keys = OFF"}); err != nil {
			r.j.log("warn", "could not turn off key checks to drop tables that reference each other: %v", err)
		}
		return func() {
			if err := r.exec(context.WithoutCancel(ctx), []string{"PRAGMA foreign_keys = ON"}); err != nil {
				r.j.log("warn", "could not turn key checks back on: %v", err)
			}
		}
	}
	gen := r.dst.Conn.(driver.DDLGenerator)
	for _, loop := range loops {
		for _, name := range loop {
			t := l.tables[name]
			var keys []string
			for _, k := range l.keys[name] {
				if k.parent != name && slices.Contains(loop, k.parent) {
					keys = append(keys, k.name)
				}
			}
			to := defFrom(t)
			to.ForeignKeys = slices.DeleteFunc(to.ForeignKeys, func(fk driver.ForeignKey) bool { return slices.Contains(keys, fk.Name) })
			if err := r.alter(ctx, gen, t, to); err != nil {
				r.j.log("warn", "%s: could not drop its foreign keys to tables that reference it: %v", t.Ref.Name, err)
				continue
			}
			r.unkeyed[strings.ToLower(t.Ref.Name)] = keys
			r.j.log("info", "%s: dropped its foreign keys (%s) first, because these tables reference each other", t.Ref.Name, list(keys))
		}
	}
	return done
}

// noteUnkeyed tells, when a run ends, which tables lost keys to openLoops and
// are still there.
func (r *run) noteUnkeyed() {
	for name, tp := range r.byName {
		keys, what := r.unkeyed[strings.ToLower(tp.Target)], "foreign key %s, which was"
		if len(keys) == 0 {
			continue
		}
		if len(keys) > 1 {
			what = "foreign keys %s, which were"
		}
		r.note(name, "the existing "+tp.Target+" could not be dropped and is still there, without its "+fmt.Sprintf(what, list(keys))+" dropped first")
	}
}

// inLoop says whether a planned key is part of a loop of tables: the table it
// references leads back to its own through the plan's keys.
func (r *run) inLoop(tp *TablePlan, fk *FKPlan) bool {
	name := tp.Source.Name
	if fk.RefTable == name {
		return false
	}
	seen := map[string]bool{fk.RefTable: true}
	next := []string{fk.RefTable}
	for len(next) > 0 {
		t := r.byName[next[0]]
		next = next[1:]
		if t == nil {
			continue
		}
		for _, k := range t.ForeignKeys {
			if !k.Include || seen[k.RefTable] {
				continue
			}
			if k.RefTable == name {
				return true
			}
			seen[k.RefTable] = true
			next = append(next, k.RefTable)
		}
	}
	return false
}

// catalogNames finds a table's source name by the way the target's keys, which
// name both of their tables as its catalog does, refer to it.
func catalogNames(tables map[string]*driver.Table) map[string]string {
	out := map[string]string{}
	for name, t := range tables {
		for _, fk := range t.ForeignKeys {
			out[refKey(fk.Table)] = name
		}
		for _, fk := range t.Referenced {
			out[refKey(&fk.RefTable)] = name
		}
	}
	return out
}

// existingTables describes the plan's tables that exist on the target.
func (r *run) existingTables(ctx context.Context, order []*TablePlan) (map[string]*driver.Table, error) {
	out := map[string]*driver.Table{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var first error
	sem := make(chan struct{}, 4)
	for _, tp := range order {
		name, ok := r.existing[strings.ToLower(tp.Target)]
		if !ok {
			continue
		}
		ref := r.targetRef(tp)
		ref.Name = name
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			t, err := r.dst.Conn.Describe(ctx, ref)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if first == nil {
					first = fmt.Errorf("could not read %s on the target: %w", ref.Name, err)
				}
				return
			}
			out[tp.Source.Name] = t
		}()
	}
	wg.Wait()
	return out, first
}

// linked says whether a table was there when the run started, to be replaced.
func (r *run) linked(tp *TablePlan) bool {
	return r.links != nil && r.links.tables[tp.Source.Name] != nil
}

func refKey(ref *driver.ObjectRef) string {
	return ref.Database + "\x00" + ref.Schema + "\x00" + ref.Name
}

// referrer is the plan's table that an incoming key comes from, or "" when it
// is not one of them. A partition stands for the table it belongs to, which
// is top.
func (r *run) referrer(ctx context.Context, byRef map[string]string, fk driver.ForeignKey) (name string, top driver.ObjectRef, err error) {
	top = *fk.Table
	if name, ok := byRef[refKey(fk.Table)]; ok {
		return name, top, nil
	}
	if family(r.dst.engine()) != Postgres {
		return "", top, nil
	}
	ref := r.inTarget(*fk.Table)
	for {
		t, err := r.dst.Conn.Describe(ctx, ref)
		if err != nil {
			return "", top, fmt.Errorf("could not read %s, which references %s: %w", ref.Name, fk.RefTable.Name, err)
		}
		of := t.Options["partition_of"]
		if of == "" {
			return "", top, nil
		}
		// The parent holds the same key, so it is named there too.
		ref.Schema, ref.Name = splitQualified(of)
		top = driver.ObjectRef{Schema: ref.Schema, Name: ref.Name}
		if name, ok := byRef[refKey(&top)]; ok {
			return name, top, nil
		}
	}
}

// splitQualified reads a schema and name written by PostgreSQL's quote_ident.
func splitQualified(s string) (schema, name string) {
	part := func() string {
		if !strings.HasPrefix(s, `"`) {
			p, rest, _ := strings.Cut(s, ".")
			s = rest
			return p
		}
		for i := 1; i < len(s); i++ {
			if s[i] != '"' {
				continue
			}
			if i+1 < len(s) && s[i+1] == '"' {
				i++
				continue
			}
			p := strings.ReplaceAll(s[1:i], `""`, `"`)
			s = strings.TrimPrefix(s[i+1:], ".")
			return p
		}
		return s
	}
	schema = part()
	return schema, part()
}

// inTarget adds the target's database to a table that a key names without one.
func (r *run) inTarget(ref driver.ObjectRef) driver.ObjectRef {
	if ref.Database == "" {
		ref.Database = r.dst.Scope.Database
	}
	return ref
}

// outsideName names the table an incoming key comes from, with its schema or
// database when that isn't the one of the table it points at.
func outsideName(fk driver.ForeignKey) string {
	switch from := fk.Table; {
	case from.Schema != fk.RefTable.Schema:
		return from.Schema + "." + from.Name
	case from.Database != fk.RefTable.Database:
		return from.Database + "." + from.Name
	default:
		return from.Name
	}
}

// anyRow says whether a table has a row with a value in all of these columns.
func (r *run) anyRow(ctx context.Context, ref driver.ObjectRef, notNull []string) (bool, error) {
	req := driver.BrowseRequest{Ref: r.inTarget(ref), Limit: 1}
	for _, c := range notNull {
		req.Filters = append(req.Filters, driver.Filter{Column: c, Op: "notnull"})
	}
	res, err := r.dst.Conn.Browse(ctx, req)
	if err != nil {
		return false, queryErr(err)
	}
	return len(res.Rows) > 0, nil
}

// selfLink says what emptying a table that references itself takes: a
// column to clear first, or nothing. MySQL and MariaDB check the key at each
// deleted row rather than once all are gone, and so does ON DELETE RESTRICT
// on SQLite.
func (r *run) selfLink(ctx context.Context, t *driver.Table, fk driver.ForeignKey) (col, problem string, err error) {
	e := r.dst.engine()
	if e != MySQL && e != MariaDB && !(e == SQLite && fk.OnDelete == "RESTRICT") {
		return "", "", nil
	}
	for _, n := range fk.Columns {
		for _, c := range t.Columns {
			if c.Name == n && c.Nullable && c.Generated == "" {
				return n, "", nil
			}
		}
	}
	used, err := r.anyRow(ctx, t.Ref, nil)
	if err != nil {
		return "", "", fmt.Errorf("could not check whether %s has rows: %w", t.Ref.Name, err)
	}
	if !used {
		return "", "", nil
	}
	return "", fmt.Sprintf("Rows of %s point at other rows of %s through %s, which can't be NULL, so %s refuses to delete them. Allow NULL there, or choose “Replace it” to create %s again.",
		t.Ref.Name, t.Ref.Name, strings.Join(fk.Columns, ", "), r.dst.Info.Name, t.Ref.Name), nil
}

// below are the tables that reference a table, directly or through others.
func (l *links) below(name string) map[string]bool {
	seen := map[string]bool{}
	next := slices.Clone(l.children[name])
	for len(next) > 0 {
		n := next[0]
		next = next[1:]
		if !seen[n] {
			seen[n] = true
			next = append(next, l.children[n]...)
		}
	}
	return seen
}

// loops are the groups of tables that reference each other.
func (l *links) loops(order []*TablePlan) [][]string {
	var out [][]string
	done := map[string]bool{}
	for _, tp := range order {
		name := tp.Source.Name
		below := l.below(name)
		if done[name] || !below[name] {
			continue
		}
		var loop []string
		for _, o := range order {
			if n := o.Source.Name; below[n] && l.below(n)[name] {
				loop = append(loop, n)
				done[n] = true
			}
		}
		out = append(out, loop)
	}
	return out
}

// emptying lists what to empty for a table's first rows: the tables that
// reference it and still have their old rows, children first, then itself.
func (l *links) emptying(name string) []string {
	below := l.below(name)
	var out []string
	for _, n := range slices.Backward(l.order) {
		if n == name || below[n] && l.with[n] == "" {
			out = append(out, n)
		}
	}
	return out
}

// beginReplacing starts loading a kept table and empties it, along with the
// tables that reference it. Its result's Commit makes that final.
func (r *run) beginReplacing(ctx context.Context, tp *TablePlan, t *driver.Table, cols []string) (driver.RowImporter, error) {
	var empty []driver.Emptying
	for _, n := range r.links.emptying(tp.Source.Name) {
		empty = append(empty, driver.Emptying{Ref: r.links.tables[n].Ref, Unlink: r.links.unlink[n]})
	}
	return r.dst.Conn.(driver.LinkedImporter).BeginImportEmptying(ctx, t, cols, empty)
}

// replaced notes that a table's first rows are saved, and with them the
// emptying of the tables that reference it.
func (r *run) replaced(tp *TablePlan) {
	name := tp.Source.Name
	var others []string
	for _, n := range r.links.emptying(name) {
		if n != name {
			r.links.with[n] = tp.Target
			others = append(others, r.byName[n].Target)
		}
	}
	r.links.loaded[name] = true
	if len(others) > 0 {
		r.j.log("info", "%s: its old rows were removed, along with those of %s, which reference it", tp.Target, list(others))
	}
}

// blocked says why a kept table can't load now: a table that it references
// wasn't loaded, so its own new rows would point at nothing.
func (r *run) blocked(tp *TablePlan) string {
	if r.links == nil {
		return ""
	}
	name := tp.Source.Name
	for _, p := range r.links.parents[name] {
		what := "failed"
		if r.skipped[p] {
			what = "was skipped"
		} else if !r.failed[p] {
			continue
		}
		s := fmt.Sprintf("skipped because %s, which it references, %s", r.byName[p].Target, what)
		if r.links.with[name] == "" {
			s += "; its rows are unchanged"
		}
		return s
	}
	return ""
}

// noteEmptied tells, when a run ends, which tables lost their old rows and
// got no new ones.
func (r *run) noteEmptied() {
	if r.links == nil {
		return
	}
	for _, n := range r.links.order {
		if with := r.links.with[n]; with != "" && !r.links.loaded[n] {
			r.note(n, "its old rows were removed together with those of "+with+", so it is empty until a run copies its new ones")
		}
	}
}

func list(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// ---- rows that point at rows of their own table -----------------------------------------

// waiting holds back rows of a table that references itself until the row
// they point at is in. The source returns rows in any order, and no engine
// takes a row that points at one from a later statement. Past its limits it
// stops, and rows go in as they come.
type waiting struct {
	keys     []selfKey
	seed     maphash.Seed
	seen     map[uint64]struct{}
	held     map[uint64][]heldRow
	n        int // rows so far
	bytes    int
	maxBytes int
	maxSeen  int
	off      bool
}

const (
	heldBytes    = 256 << 20
	heldOverhead = 400        // what a waiting row takes besides its values
	seenRows     = 10_000_000 // about 290 MB
)

// selfKey is one key of the table to itself, as positions in the copied row.
type selfKey struct{ cols, refs []int }

type heldRow struct {
	n    int
	row  []any
	size int
	want []uint64 // the rows it points at, 0 for none
	has  []uint64 // itself, as other rows would point at it
}

func newWaiting(t *driver.Table, cols []copyCol) *waiting {
	w := &waiting{seed: maphash.MakeSeed(), seen: map[uint64]struct{}{}, held: map[uint64][]heldRow{}, maxBytes: heldBytes, maxSeen: seenRows}
	find := func(names []string) []int {
		var out []int
		for _, n := range names {
			i := slices.IndexFunc(cols, func(c copyCol) bool { return strings.EqualFold(c.target, n) })
			if i < 0 {
				return nil
			}
			out = append(out, i)
		}
		return out
	}
	for _, fk := range t.ForeignKeys {
		if fk.Table == nil || refKey(fk.Table) != refKey(&fk.RefTable) {
			continue
		}
		k := selfKey{cols: find(fk.Columns), refs: find(fk.RefColumns)}
		if len(k.cols) > 0 && len(k.cols) == len(k.refs) {
			w.keys = append(w.keys, k)
		}
	}
	if len(w.keys) == 0 {
		return nil
	}
	return w
}

// hash identifies a row by the values of some columns; 0 when one is NULL.
func (w *waiting) hash(key int, src []any, cols []copyCol, at, as []int) uint64 {
	var h maphash.Hash
	h.SetSeed(w.seed)
	h.WriteByte(byte(key))
	for i, p := range at {
		v := normalize(src[p], cols[as[i]].sk)
		if v == normalize(nil, canon{}) {
			return 0
		}
		h.WriteString(v)
		h.WriteByte(0)
	}
	return max(h.Sum64(), 1)
}

// arrive takes a row (src holds its source values) and returns the rows that
// can go in now, in order: none, or itself and those that waited for it.
func (w *waiting) arrive(row, src []any, cols []copyCol, size int) []heldRow {
	w.n++
	h := heldRow{n: w.n, row: row, size: size}
	if w.off {
		return []heldRow{h}
	}
	for i, k := range w.keys {
		h.want = append(h.want, w.hash(i, src, cols, k.cols, k.refs))
		h.has = append(h.has, w.hash(i, src, cols, k.refs, k.refs))
	}
	out := w.settle([]heldRow{h})
	if w.bytes > w.maxBytes || len(w.seen) > w.maxSeen {
		var rows []heldRow
		for k := range w.held {
			rows = append(rows, w.take(k)...)
		}
		slices.SortFunc(rows, func(a, b heldRow) int { return a.n - b.n })
		out = append(out, rows...)
		w.off, w.seen = true, nil
	}
	return out
}

func (w *waiting) settle(next []heldRow) []heldRow {
	var out []heldRow
	for len(next) > 0 {
		h := next[0]
		next = next[1:]
		if i := slices.IndexFunc(h.want, func(k uint64) bool { return k != 0 && !w.came(k) && !slices.Contains(h.has, k) }); i >= 0 {
			w.held[h.want[i]] = append(w.held[h.want[i]], h)
			w.bytes += h.size + heldOverhead
			continue
		}
		out = append(out, h)
		for _, k := range h.has {
			w.seen[k] = struct{}{}
			next = append(next, w.take(k)...)
		}
	}
	return out
}

func (w *waiting) came(k uint64) bool {
	_, ok := w.seen[k]
	return ok
}

func (w *waiting) take(k uint64) []heldRow {
	rows := w.held[k]
	delete(w.held, k)
	for _, h := range rows {
		w.bytes -= h.size + heldOverhead
	}
	return rows
}

// rest returns the rows that still wait once the source has ended, and how
// many of them point at each other in a circle. The others wait for a row
// that the source doesn't have; the target may, or refuses them.
func (w *waiting) rest() (rows []heldRow, circle int) {
	has := map[uint64]bool{}
	for _, rows := range w.held {
		for _, h := range rows {
			for _, k := range h.has {
				has[k] = true
			}
		}
	}
	release := func(k uint64) {
		w.seen[k] = struct{}{}
		rows = append(rows, w.settle(w.take(k))...)
	}
	for k := range w.held {
		if !has[k] {
			release(k)
		}
	}
	plain := len(rows)
	for len(w.held) > 0 {
		for k := range w.held {
			release(k)
			break
		}
	}
	return rows, len(rows) - plain
}
