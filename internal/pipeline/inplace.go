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
				if strings.EqualFold(planned[i].Name, k) {
					return fmt.Errorf("table %s: column %s is part of the primary key and cannot be changed in place (other tables point at it and rows are located by it). Leave it as keep, or sanitize this table with a copy-mode run", tbl.Name, k)
				}
			}
		}
		plans = append(plans, p)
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

	if !opts.DryRun {
		if err := tgt.SetState(ctx, "running"); err != nil {
			return err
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
				return fmt.Errorf("table %s: %w. The database is now partly sanitized: start again from a fresh clone", p.tbl.Name, err)
			}
			tr.Columns = p.tr.Stats
		}
		if opts.Progress != nil {
			opts.Progress(p.tbl.Name, tr.Rows, tr.Rows)
		}
		rep.Tables = append(rep.Tables, tr)
	}
	if !opts.DryRun {
		if err := tgt.SetState(ctx, "complete"); err != nil {
			return err
		}
	}
	return nil
}

func rewriteTable(ctx context.Context, tgt *store.Target, p *inPlacePlan, opts Options) (rows, updated int64, err error) {
	total, _ := tgt.Count(ctx, p.tbl.Name)
	set := make([]store.Column, len(p.set))
	for i, idx := range p.set {
		set[i] = p.cols[idx]
	}
	n := len(p.cols)
	var after []any
	for {
		batch, err := tgt.ReadBatch(ctx, p.tbl.Name, p.cols, p.keys, after, inPlaceBatch)
		if err != nil {
			return rows, updated, err
		}
		if len(batch) == 0 {
			return rows, updated, nil
		}
		changes := make([]store.Change, 0, len(batch))
		for _, row := range batch {
			out := p.tr.Apply(row[:n])
			ch := store.Change{Values: make([]any, len(p.set)), Key: row[n:]}
			differs := false
			for i, idx := range p.set {
				ch.Values[i] = out[idx]
				if out[idx] == nil != (row[idx] == nil) || store.Text(out[idx]) != store.Text(row[idx]) {
					differs = true
				}
			}
			if differs {
				changes = append(changes, ch)
			}
		}
		rows += int64(len(batch))
		if !opts.DryRun {
			if err := tgt.Update(ctx, p.tbl.Name, set, p.keys, changes); err != nil {
				return rows, updated, err
			}
		}
		updated += int64(len(changes))
		after = batch[len(batch)-1][n:]
		if opts.Progress != nil {
			opts.Progress(p.tbl.Name, rows, total)
		}
		if err := ctx.Err(); err != nil {
			return rows, updated, err
		}
	}
}
