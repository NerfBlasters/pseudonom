package pipeline

import (
	"context"
	"fmt"
	"strings"

	"github.com/NerfBlasters/pseudonom/internal/config"
	"github.com/NerfBlasters/pseudonom/internal/engine"
	"github.com/NerfBlasters/pseudonom/internal/store"
)

// In-place runs rewrite a database where it is. The intended use is a
// disposable clone: copy production to a staging database, sanitize that
// clone, then promote it to the development environment.
//
// Because this destroys the original values, it is fenced in:
//
//   - the connection comes from PSEUDONOM_TARGET_*, never the source's;
//   - the caller names the database it means to modify and the server must
//     agree that this is the one connected;
//   - every table has to be accounted for, since an unlisted table would
//     stay exactly as it was;
//   - a marker table refuses a second run, which would otherwise replace
//     replacements and break consistency between tables.

const inPlaceBatch = 1000

type inPlacePlan struct {
	tbl     config.Table
	cols    []store.Column
	keys    []string
	tr      *Transformer
	set     []int // indexes of the columns that are rewritten
	kept    []string
	skipped bool
	// keyChanges is set when a primary key column is itself rewritten.
	keyChanges bool
}

const whyNotValueOnly = "its result depends on the rest of the row or is not unique per value, so the same key would not get the same replacement everywhere. Use a pattern that depends only on the value, such as scramble, uuid, email, username, ssn or token"

// linkedColumns checks every foreign key that touches a rewritten column and
// returns the ones that must be suspended for the run.
//
// A link survives when both ends get the same replacement for the same
// value. That holds when both columns use the same pattern with the same
// options and the pattern depends on the value alone. Anything else is
// refused here, before a single row is changed.
func linkedColumns(ctx context.Context, tgt *store.Target, cfg *config.Config, plans []*inPlacePlan) ([]store.ForeignKey, error) {
	fks, err := tgt.ForeignKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading foreign keys: %w", err)
	}
	byTable := map[string]*inPlacePlan{}
	for _, p := range plans {
		byTable[p.tbl.Name] = p
	}
	column := func(table, name string) (config.Column, bool) {
		p := byTable[table]
		if p == nil || p.tr == nil {
			return config.Column{}, false
		}
		for _, c := range p.tr.cols {
			if strings.EqualFold(c.Name, name) {
				return c, true
			}
		}
		return config.Column{}, false
	}
	changes := func(c config.Column) bool { return c.Pattern != "" && c.Pattern != engine.Keep && c.Pattern != "state" }
	sameOptions := func(a, b map[string]string) bool {
		if len(a) != len(b) {
			return false
		}
		for k, v := range a {
			if b[k] != v {
				return false
			}
		}
		return true
	}
	involved := map[string]bool{}
	for _, fk := range fks {
		child, parent := byTable[fk.Table], byTable[fk.RefTable]
		cc, _ := column(fk.Table, fk.Column)
		pc, _ := column(fk.RefTable, fk.RefColumn)
		childGone := child != nil && child.tbl.Truncate
		parentGone := parent != nil && parent.tbl.Truncate
		link := fmt.Sprintf("%s.%s references %s.%s", fk.Table, fk.Column, fk.RefTable, fk.RefColumn)
		switch {
		case parentGone && !childGone:
			return nil, fmt.Errorf("%s: emptying %s would orphan the rows of %s. Truncate %s as well", link, fk.RefTable, fk.Table, fk.Table)
		case childGone:
			if parentGone || changes(pc) {
				involved[fk.Table+"\x00"+fk.Name] = true
			}
			continue
		case !changes(cc) && !changes(pc):
			continue
		case child == nil || parent == nil:
			return nil, fmt.Errorf("%s: one of these columns is being replaced but the other table is not in the config, so the link would break. List both tables", link)
		case !changes(cc) || !changes(pc):
			return nil, fmt.Errorf("%s: one column is being replaced (%s) and the other is not (%s), so the link would break. Give both the same pattern, or keep both",
				link, patternName(cc, pc, true), patternName(cc, pc, false))
		case cc.Pattern != pc.Pattern || !sameOptions(cc.Options, pc.Options):
			return nil, fmt.Errorf("%s: the two columns use different patterns or options (%s and %s), so the same value would be replaced differently on each side. Give both the same pattern and options", link, cc.Pattern, pc.Pattern)
		case !engine.ValueOnly(cc.Pattern, cc.Options):
			return nil, fmt.Errorf("%s: pattern %s cannot be used on linked columns: %s", link, cc.Pattern, whyNotValueOnly)
		}
		involved[fk.Table+"\x00"+fk.Name] = true
	}
	var out []store.ForeignKey
	for _, fk := range fks {
		if involved[fk.Table+"\x00"+fk.Name] {
			out = append(out, fk)
		}
	}
	return out, nil
}

func patternName(a, b config.Column, changed bool) string {
	for _, c := range []config.Column{a, b} {
		if (c.Pattern != "" && c.Pattern != engine.Keep && c.Pattern != "state") == changed {
			if c.Pattern == "" {
				return "not listed"
			}
			return c.Pattern
		}
	}
	return ""
}

func runInPlace(ctx context.Context, cfg *config.Config, eng *engine.Engine, opts Options, rep *Report) error {
	var conn store.Conn
	var err error
	if opts.Target != nil {
		conn = *opts.Target
	} else {
		ep := cfg.Target
		if conn, err = store.ConnFromEnv(ep, "PSEUDONOM_TARGET", opts.Getenv); err != nil {
			return fmt.Errorf("target: %w", err)
		}
	}
	conn.Type = cfg.Target.Type
	tgt, err := store.OpenTarget(ctx, conn)
	if err != nil {
		return fmt.Errorf("opening the target: %w", err)
	}
	defer tgt.Close()

	name, err := tgt.DatabaseName(ctx)
	if err != nil {
		return err
	}
	rep.InPlace, rep.Database = true, name
	if !opts.DryRun {
		switch opts.ConfirmDatabase {
		case "":
			return fmt.Errorf("an in-place run permanently replaces data in the database %q. To go ahead, name that database: --confirm-database %s (or PSEUDONOM_CONFIRM_DATABASE)", name, name)
		case name:
		default:
			return fmt.Errorf("refusing to run: you confirmed the database %q but the connection is to %q", opts.ConfirmDatabase, name)
		}
	}

	all, err := tgt.Tables(ctx)
	if err != nil {
		return fmt.Errorf("listing tables: %w", err)
	}
	present := map[string]bool{}
	for _, t := range all {
		present[t] = true
	}
	listed := map[string]bool{}
	for _, t := range cfg.Tables {
		listed[t.Name] = true
		if !present[t.Name] {
			return fmt.Errorf("table %s is in the config but not in the database", t.Name)
		}
	}
	var unlisted []string
	for _, t := range all {
		if !listed[t] && t != store.StateTable {
			unlisted = append(unlisted, t)
		}
	}
	if len(unlisted) > 0 {
		if cfg.Options.OnUnknownTable != "keep" {
			return fmt.Errorf("the database has tables the config does not list: %s. In an in-place run they would be left exactly as they are. List each one (all columns keep if it is harmless, or truncate: true), or set options.on_unknown_table: keep",
				strings.Join(unlisted, ", "))
		}
		rep.SkippedTables = unlisted
		rep.Warnings = append(rep.Warnings, "left untouched, with whatever they contain: "+strings.Join(unlisted, ", "))
	}

	// Plan everything before changing anything.
	policy := cfg.UnknownColumnPolicy()
	var plans []*inPlacePlan
	for _, tbl := range cfg.Tables {
		if tbl.Truncate {
			plans = append(plans, &inPlacePlan{tbl: tbl})
			continue
		}
		cols, err := tgt.Columns(ctx, tbl.Name)
		if err != nil {
			return fmt.Errorf("table %s: %w", tbl.Name, err)
		}
		planned, drop, _, kept, err := plan(tbl, cols, policy)
		if err != nil {
			return err
		}
		p := &inPlacePlan{tbl: tbl, cols: cols, tr: NewTransformer(eng, planned, drop, tbl.DateAnchor), kept: kept}
		for i, c := range planned {
			if c.Pattern != engine.Keep && c.Pattern != "state" {
				p.set = append(p.set, i)
			}
		}
		if len(p.set) == 0 {
			p.skipped = true
			plans = append(plans, p)
			continue
		}
		if p.keys, err = tgt.PrimaryKey(ctx, tbl.Name); err != nil {
			return fmt.Errorf("table %s: %w", tbl.Name, err)
		}
		if len(p.keys) == 0 {
			return fmt.Errorf("table %s has no primary key, so its rows cannot be updated one by one. Add a key to the clone, or use truncate: true, or sanitize it with a copy-mode run", tbl.Name)
		}
		for _, i := range p.set {
			for _, k := range p.keys {
				if !strings.EqualFold(planned[i].Name, k) {
					continue
				}
				if !engine.ValueOnly(planned[i].Pattern, planned[i].Options) {
					return fmt.Errorf("table %s: column %s is part of the primary key, and pattern %s cannot be used on a key: %s", tbl.Name, k, planned[i].Pattern, whyNotValueOnly)
				}
				p.keyChanges = true
			}
		}
		plans = append(plans, p)
	}

	affected, err := linkedColumns(ctx, tgt, cfg, plans)
	if err != nil {
		return err
	}

	if !opts.DryRun {
		state, _ := tgt.State(ctx)
		switch {
		case state == "" || opts.Force:
		case state == "complete":
			return fmt.Errorf("the database %q has already been sanitized. Running again would replace the replacements. Start from a fresh clone (or pass --force if you are sure)", name)
		default:
			return fmt.Errorf("an earlier in-place run on %q did not finish, so the database is partly sanitized. Start again from a fresh clone (or pass --force to continue regardless; rows already replaced will be replaced a second time)", name)
		}
	}

	// Learning pass, read-only: see Engine.recall.
	for _, p := range plans {
		if p.tr == nil || p.skipped || !p.tr.NeedsLearning() {
			continue
		}
		var rows int64
		err := tgt.Read(ctx, p.tbl.Name, func(row []any) error {
			p.tr.Learn(row)
			rows++
			if opts.Progress != nil && rows%5000 == 0 {
				opts.Progress(p.tbl.Name+" (reading names)", rows, -1)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("table %s: %w", p.tbl.Name, err)
		}
	}

	var orphansBefore int64
	if !opts.DryRun {
		if err := tgt.SetState(ctx, "running"); err != nil {
			return err
		}
		if len(affected) > 0 {
			if orphansBefore, err = tgt.Orphans(ctx, affected); err != nil {
				return fmt.Errorf("checking foreign keys: %w", err)
			}
			if err := tgt.SuspendForeignKeys(ctx, affected); err != nil {
				return err
			}
		}
	}
	for _, p := range plans {
		tr := TableReport{Name: p.tbl.Name, KeptUnlisted: p.kept}
		switch {
		case p.tbl.Truncate:
			tr.Truncated = true
			if opts.DryRun {
				tr.Rows, _ = tgt.Count(ctx, p.tbl.Name)
			} else if tr.Rows, err = tgt.Truncate(ctx, p.tbl.Name); err != nil {
				return fmt.Errorf("emptying table %s: %w", p.tbl.Name, err)
			}
		case p.skipped:
			tr.Rows, _ = tgt.Count(ctx, p.tbl.Name)
			tr.Columns = p.tr.Stats
		default:
			if tr.Rows, tr.Updated, err = rewriteTable(ctx, tgt, p, opts); err != nil {
				note := ""
				if len(affected) > 0 && !opts.DryRun {
					note = " (its foreign keys were suspended for the run and have not been restored)"
				}
				return fmt.Errorf("table %s: %w. The database is now partly sanitized%s: start again from a fresh clone", p.tbl.Name, err, note)
			}
			tr.Columns = p.tr.Stats
		}
		if opts.Progress != nil {
			opts.Progress(p.tbl.Name, tr.Rows, tr.Rows)
		}
		if why, slow := tgt.RowByRow()[p.tbl.Name]; slow {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s was updated one row per statement, which is slow, because the server refused the multi-row form: %s", p.tbl.Name, why))
		}
		rep.Tables = append(rep.Tables, tr)
	}
	if !opts.DryRun && len(affected) > 0 {
		// Putting the constraints back makes PostgreSQL and SQL Server
		// re-check every row; the orphan count covers the engines that do
		// not. Either failing means a link was broken, and the run fails.
		if err := tgt.RestoreForeignKeys(ctx, affected); err != nil {
			return fmt.Errorf("%w. The data was rewritten but a link between tables no longer holds: start again from a fresh clone", err)
		}
		after, err := tgt.Orphans(ctx, affected)
		if err != nil {
			return fmt.Errorf("checking foreign keys: %w", err)
		}
		if after > orphansBefore {
			return fmt.Errorf("%d rows no longer match the row their foreign key points at. Start again from a fresh clone", after-orphansBefore)
		}
	}
	seen := map[string]bool{}
	for _, fk := range affected {
		if !seen[fk.Table+"\x00"+fk.Name] {
			seen[fk.Table+"\x00"+fk.Name] = true
			rep.ForeignKeys++
		}
	}
	if !opts.DryRun {
		if err := tgt.SetState(ctx, "complete"); err != nil {
			return err
		}
	}
	return nil
}

// pendingRow is a row with at least one value that could not be written yet.
type pendingRow struct {
	key []any // how to find the row now
}

// pendingCell is one value of such a row: the column it belongs to, what it
// must become, and what it is now.
type pendingCell struct {
	row    *pendingRow
	c      int // index among the rewritten columns
	final  any
	cur    any
	parked bool
}

func rewriteTable(ctx context.Context, tgt *store.Target, p *inPlacePlan, opts Options) (rows, updated int64, err error) {
	total, _ := tgt.Count(ctx, p.tbl.Name)
	set := make([]store.Column, len(p.set))
	for i, idx := range p.set {
		set[i] = p.cols[idx]
	}
	n := len(p.cols)
	// When the key itself is replaced, paging by key could meet a row
	// again under its new key. The keys are fixed up front instead.
	var snapshot [][]any
	if p.keyChanges {
		if snapshot, err = tgt.Keys(ctx, p.tbl.Name, p.keys); err != nil {
			return 0, 0, err
		}
	}
	chunk := tgt.KeyChunk(len(p.keys))
	var waiting []*pendingCell
	var after []any
	for {
		var batch [][]any
		if p.keyChanges {
			if len(snapshot) == 0 {
				break
			}
			take := min(chunk, len(snapshot))
			batch, err = tgt.ReadByKeys(ctx, p.tbl.Name, p.cols, p.keys, snapshot[:take])
			if err == nil && len(batch) != take {
				err = fmt.Errorf("%d of %d rows could not be found again by their key", take-len(batch), take)
			}
			snapshot = snapshot[take:]
		} else {
			batch, err = tgt.ReadBatch(ctx, p.tbl.Name, p.cols, p.keys, after, inPlaceBatch)
		}
		if err != nil {
			return rows, updated, err
		}
		if len(batch) == 0 {
			break
		}
		changes := make([]store.Change, 0, len(batch))
		olds := make([][]any, 0, len(batch))
		for _, row := range batch {
			out := p.tr.Apply(row[:n])
			ch := store.Change{Values: make([]any, len(p.set)), Key: row[n:]}
			old := make([]any, len(p.set))
			differs := false
			for i, idx := range p.set {
				ch.Values[i], old[i] = out[idx], row[idx]
				if out[idx] == nil != (row[idx] == nil) || store.Text(out[idx]) != store.Text(row[idx]) {
					differs = true
				}
			}
			if differs {
				changes = append(changes, ch)
				olds = append(olds, old)
			}
		}
		rows += int64(len(batch))
		if !opts.DryRun {
			taken, err := tgt.Update(ctx, p.tbl.Name, set, p.keys, changes)
			if err != nil {
				return rows, updated, err
			}
			if taken {
				// Some new value in this batch is still another row's old
				// value. Apply what can be applied and hold the rest back.
				if err := tgt.Begin(ctx); err != nil {
					return rows, updated, err
				}
				for i, ch := range changes {
					taken, err := tgt.UpdateOne(ctx, p.tbl.Name, set, p.keys, ch)
					if err != nil {
						return rows, updated, err
					}
					updated++
					if !taken {
						continue
					}
					// Hold back each value on its own: a row with two
					// unique columns must not wait for both to be free.
					row := &pendingRow{key: ch.Key}
					for c := range set {
						if ch.Values[c] == nil == (olds[i][c] == nil) && store.Text(ch.Values[c]) == store.Text(olds[i][c]) {
							continue
						}
						waiting = append(waiting, &pendingCell{row: row, c: c, final: ch.Values[c], cur: olds[i][c]})
					}
				}
				if err := tgt.Flush(); err != nil {
					return rows, updated, err
				}
			} else {
				updated += int64(len(changes))
			}
		} else {
			updated += int64(len(changes))
		}
		after = batch[len(batch)-1][n:]
		if opts.Progress != nil {
			opts.Progress(p.tbl.Name, rows, total)
		}
		if err := ctx.Err(); err != nil {
			return rows, updated, err
		}
	}
	if len(waiting) > 0 {
		if err := tgt.Begin(ctx); err != nil {
			return rows, updated, err
		}
		err := settle(ctx, tgt, p, set, waiting)
		if ferr := tgt.Flush(); err == nil {
			err = ferr
		}
		if err != nil {
			return rows, updated, err
		}
	}
	return rows, updated, nil
}

// settle writes the values that were held back because another row still
// had them.
//
// A unique column is being permuted: row A may be due the value row B still
// has. Once B has moved, A can follow, so each success wakes whoever was
// waiting for the value it just gave up. What that cannot resolve is a
// cycle, where A waits for B and B waits for A. A cycle is broken by parking
// one of its values on a temporary one, which frees the old value and lets
// the rest of the cycle unwind; the parked value is written last.
//
// Each column is settled on its own. A row with two unique columns takes
// part in two unrelated permutations, and moving it as a unit would make
// each wait on the other.
func settle(ctx context.Context, tgt *store.Target, p *inPlacePlan, set []store.Column, waiting []*pendingCell) error {
	table := p.tbl.Name
	// keyOf[c] is the position in the key of rewritten column c, or -1.
	keyOf := make([]int, len(set))
	for c, idx := range p.set {
		keyOf[c] = -1
		for i, k := range p.keys {
			if strings.EqualFold(p.cols[idx].Name, k) {
				keyOf[c] = i
			}
		}
	}
	// wants[c][v] lists the cells of column c that are due the value v.
	wants := make([]map[string][]*pendingCell, len(set))
	for c := range wants {
		wants[c] = map[string][]*pendingCell{}
	}
	left := map[*pendingCell]bool{}
	for _, cell := range waiting {
		left[cell] = true
		wants[cell.c][store.Text(cell.final)] = append(wants[cell.c][store.Text(cell.final)], cell)
	}
	move := func(cell *pendingCell, value any) (bool, error) {
		taken, err := tgt.UpdateOne(ctx, table, set[cell.c:cell.c+1], p.keys, store.Change{Values: []any{value}, Key: cell.row.key})
		if err != nil || taken {
			return false, err
		}
		cell.cur = value
		if i := keyOf[cell.c]; i >= 0 {
			key := append([]any(nil), cell.row.key...)
			key[i] = value
			cell.row.key = key
		}
		return true, nil
	}
	// drain tries each queued cell and, on success, queues the cells that
	// were waiting for the value it released.
	drain := func(queue []*pendingCell) error {
		for len(queue) > 0 {
			cell := queue[0]
			queue = queue[1:]
			if !left[cell] {
				continue
			}
			released := cell.cur
			ok, err := move(cell, cell.final)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			delete(left, cell)
			queue = append(queue, wants[cell.c][store.Text(released)]...)
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		return nil
	}
	if err := drain(waiting); err != nil {
		return err
	}
	for parks := 0; len(left) > 0; parks++ {
		var cell *pendingCell
		for _, cand := range waiting {
			if left[cand] && !cand.parked {
				cell = cand
				break
			}
		}
		if cell == nil {
			return fmt.Errorf("%d values of table %s are parked on temporary values and their real values never became free", len(left), table)
		}
		released := cell.cur
		parked := false
		for attempt := 0; attempt < 12 && !parked; attempt++ {
			var err error
			if parked, err = move(cell, parkValue(p, cell, parks, attempt)); err != nil {
				return fmt.Errorf("moving a value of column %s to a temporary one: %w", set[cell.c].Name, err)
			}
		}
		if !parked {
			return fmt.Errorf("the replacement values of column %s form a cycle with the values still in the table, and no temporary value could be found to break it. Sanitize this table with a copy-mode run instead", set[cell.c].Name)
		}
		cell.parked = true
		if err := drain(wants[cell.c][store.Text(released)]); err != nil {
			return err
		}
		if left[cell] {
			// The cycle did not come back round to the parked value, which
			// happens when uniqueness spans several columns. Sweep once.
			var rest []*pendingCell
			for _, cand := range waiting {
				if left[cand] {
					rest = append(rest, cand)
				}
			}
			if err := drain(rest); err != nil {
				return err
			}
		}
	}
	return nil
}

// parkValue proposes a temporary value for a cell. Early attempts are other
// replacements of the same shape, which satisfy the column's type, length
// and checks; later ones leave the shape, for columns whose every value of
// that shape is in use.
func parkValue(p *inPlacePlan, cell *pendingCell, park, attempt int) any {
	col := p.tr.cols[p.set[cell.c]]
	if attempt < 8 {
		opts := map[string]string{}
		for k, v := range col.Options {
			opts[k] = v
		}
		opts["namespace"] = fmt.Sprintf("pseudonom-park-%d-%d", park, attempt)
		var discard ColStat
		return applyValue(p.tr.eng, col.Pattern, &engine.Ctx{Options: opts}, cell.cur, &discard)
	}
	switch v := cell.final.(type) {
	case int64:
		return -int64(park*16+attempt) - 1
	case string:
		if v == "" {
			return v
		}
		runes := []rune(v)
		runes[len(runes)-1] = []rune("~^!|")[attempt-8]
		return string(runes)
	}
	return cell.final
}
