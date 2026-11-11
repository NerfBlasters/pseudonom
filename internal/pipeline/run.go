package pipeline

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/NerfBlasters/pseudonom/internal/config"
	"github.com/NerfBlasters/pseudonom/internal/engine"
	"github.com/NerfBlasters/pseudonom/internal/store"
)

// TableReport summarizes one table of a run.
type TableReport struct {
	Name    string    `json:"name"`
	Rows    int64     `json:"rows"`
	Output  string    `json:"output,omitempty"`
	Columns []ColStat `json:"columns"`
	// Updated and Truncated are set by in-place runs: the rows actually
	// rewritten, and whether the table was emptied instead.
	Updated   int64 `json:"updated,omitempty"`
	Truncated bool  `json:"truncated,omitempty"`
	// Dropped and KeptUnlisted name source columns that the config did not
	// mention and that on_unknown_column removed or let through.
	Dropped      []string `json:"dropped,omitempty"`
	KeptUnlisted []string `json:"kept_unlisted,omitempty"`
}

// Report summarizes a run.
type Report struct {
	Tables []TableReport `json:"tables"`
	// SkippedTables exist in the source but not in the config; they were
	// not read and are not in the output.
	SkippedTables []string `json:"skipped_tables,omitempty"`
	// Collisions counts values for which no unused replacement existed, so
	// two different inputs share one output.
	Collisions int64    `json:"collisions"`
	Warnings   []string `json:"warnings,omitempty"`
	Key        string   `json:"key"`
	DryRun     bool     `json:"dry_run"`
	// InPlace and Database are set when a database was rewritten in place.
	InPlace  bool   `json:"in_place,omitempty"`
	Database string `json:"database,omitempty"`
	// ForeignKeys counts the constraints whose columns were rewritten on
	// both ends and re-verified afterwards.
	ForeignKeys int     `json:"foreign_keys,omitempty"`
	Seconds     float64 `json:"seconds"`
}

// Options control a run.
type Options struct {
	Getenv func(string) string
	// Key overrides the key from the environment.
	Key []byte
	// Source and Output, when set, are used instead of the environment.
	// The UI sets them from what the user typed in.
	Source, Output *store.Conn
	// Target is the in-place counterpart of Source and Output.
	Target *store.Conn
	// ConfirmDatabase must name the database an in-place run is connected
	// to. Force overrides the refusal to run on a database that an earlier
	// in-place run already touched.
	ConfirmDatabase string
	Force           bool
	// Progress is called periodically with the rows written so far; total
	// is -1 when unknown.
	Progress func(table string, rows, total int64)
	// DryRun reads and transforms everything but writes nothing.
	DryRun bool
}

// ResolveKey returns the key for a run and a description of where it came
// from. Without a configured key a random one is used: the output is still
// consistent within the run, but the next run will choose differently.
func ResolveKey(cfg *config.Config, opts Options) ([]byte, string, error) {
	if len(opts.Key) > 0 {
		return opts.Key, "provided", nil
	}
	if opts.Getenv != nil {
		if v := opts.Getenv(cfg.KeyVar()); v != "" {
			if len(v) < 16 {
				return nil, "", fmt.Errorf("%s is too short: use at least 16 characters (generate one with `pseudonom keygen`)", cfg.KeyVar())
			}
			return []byte(v), "from " + cfg.KeyVar(), nil
		}
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, "", err
	}
	return k, "random for this run (set " + cfg.KeyVar() + " for repeatable output)", nil
}

// plan aligns the config's columns with the source's.
func plan(tbl config.Table, src []store.Column, policy string) (cols []config.Column, drop map[int]bool, dropped, kept []string, err error) {
	byName := map[string]config.Column{}
	for _, c := range tbl.Columns {
		byName[c.Name] = c
	}
	have := map[string]bool{}
	drop = map[int]bool{}
	var unknown []string
	for i, sc := range src {
		have[sc.Name] = true
		c, ok := byName[sc.Name]
		if !ok {
			unknown = append(unknown, sc.Name)
			c = config.Column{Name: sc.Name, Pattern: engine.Keep}
			if policy == "drop" {
				drop[i] = true
				dropped = append(dropped, sc.Name)
			} else {
				kept = append(kept, sc.Name)
			}
		}
		cols = append(cols, c)
	}
	var missing []string
	for _, c := range tbl.Columns {
		if !have[c.Name] {
			missing = append(missing, c.Name)
		}
	}
	if len(missing) > 0 {
		return nil, nil, nil, nil, fmt.Errorf("table %s: the config lists columns that are not in the source: %s", tbl.Name, strings.Join(missing, ", "))
	}
	if len(unknown) > 0 && policy == "fail" {
		return nil, nil, nil, nil, fmt.Errorf("table %s: the source has columns the config does not mention: %s. Review them and add each to the config (pattern keep if harmless), or set options.on_unknown_column to keep or drop",
			tbl.Name, strings.Join(unknown, ", "))
	}
	return cols, drop, dropped, kept, nil
}

type nullSink struct{}

func (nullSink) Begin(context.Context, string, []store.Column, []string) error { return nil }
func (nullSink) Write([]any) error                                             { return nil }
func (nullSink) End() error                                                    { return nil }
func (nullSink) Close() error                                                  { return nil }

func samePath(a, b string) bool {
	aa, err1 := filepath.Abs(a)
	bb, err2 := filepath.Abs(b)
	if err1 != nil || err2 != nil {
		return a == b
	}
	if ra, err := filepath.EvalSymlinks(aa); err == nil {
		aa = ra
	}
	if rb, err := filepath.EvalSymlinks(bb); err == nil {
		bb = rb
	}
	return aa == bb
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// fileTarget decides whether a file output is one file or a directory of
// files, and refuses to overwrite anything unless if_exists allows it.
func fileTarget(cfg *config.Config, out, src store.Conn) (multi bool, err error) {
	ext := strings.ToLower(filepath.Ext(out.Path))
	single := ext == ".csv" || ext == ".json" || ext == ".jsonl" || ext == ".ndjson" || ext == ".tsv" || ext == ".txt"
	if !single {
		multi = true
	} else if len(cfg.Tables) > 1 {
		return false, fmt.Errorf("the output path %s is a single file but %d tables are configured: give a directory instead", out.Path, len(cfg.Tables))
	}
	sink := store.FileSink{Kind: cfg.Output.Type, Path: out.Path, Multi: multi}
	for _, t := range cfg.Tables {
		p := sink.TargetPath(t.Name)
		if config.IsFile(src.Type) && samePath(p, src.Path) {
			return false, fmt.Errorf("the output %s is the source file: writing there would destroy the original", p)
		}
		if exists(p) && cfg.Output.IfExists != "replace" {
			return false, fmt.Errorf("the output file %s already exists: set output.if_exists to replace to overwrite it", p)
		}
	}
	return multi, nil
}

// Run executes a config.
func Run(ctx context.Context, cfg *config.Config, opts Options) (*Report, error) {
	start := time.Now()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	key, keySource, err := ResolveKey(cfg, opts)
	if err != nil {
		return nil, err
	}
	eng := engine.New(key)
	rep := &Report{Key: keySource, DryRun: opts.DryRun}

	if cfg.Mode == config.InPlace {
		if err := runInPlace(ctx, cfg, eng, opts, rep); err != nil {
			return nil, err
		}
		finish(rep, eng, start)
		return rep, nil
	}

	var srcConn, outConn store.Conn
	if opts.Source != nil {
		srcConn = *opts.Source
	} else if srcConn, err = store.ConnFromEnv(cfg.Source, "PSEUDONOM_SOURCE", opts.Getenv); err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	src, err := store.OpenSource(ctx, srcConn)
	if err != nil {
		return nil, fmt.Errorf("opening the source: %w", err)
	}
	defer src.Close()

	if !opts.DryRun {
		if opts.Output != nil {
			outConn = *opts.Output
		} else if outConn, err = store.ConnFromEnv(cfg.Output, "PSEUDONOM_OUTPUT", opts.Getenv); err != nil {
			return nil, fmt.Errorf("output: %w", err)
		}
	}

	srcTables, err := src.Tables(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing source tables: %w", err)
	}
	inSource := map[string]bool{}
	for _, t := range srcTables {
		inSource[t] = true
	}
	configured := map[string]bool{}
	for _, t := range cfg.Tables {
		configured[t.Name] = true
		if !inSource[t.Name] {
			if _, isFile := src.(*store.SQLSource); !isFile && len(cfg.Tables) == 1 {
				continue // a file's table name is just its file name; do not insist on it
			}
			return nil, fmt.Errorf("table %s is in the config but not in the source", t.Name)
		}
	}
	for _, t := range srcTables {
		if !configured[t] && len(srcTables) > 1 {
			rep.SkippedTables = append(rep.SkippedTables, t)
		}
	}

	if js, ok := src.(*store.JSONSource); ok {
		if err := runJSON(ctx, cfg, js, eng, srcConn, outConn, opts, rep); err != nil {
			return nil, err
		}
		rep.Collisions = eng.Collisions
		rep.Seconds = time.Since(start).Seconds()
		return rep, nil
	}

	var sink store.Sink = nullSink{}
	var fileSink *store.FileSink
	switch {
	case opts.DryRun:
	case cfg.Output.Type == config.CSV || cfg.Output.Type == config.JSON || cfg.Output.Type == config.JSONL:
		multi, err := fileTarget(cfg, outConn, srcConn)
		if err != nil {
			return nil, err
		}
		fileSink = &store.FileSink{Kind: cfg.Output.Type, Path: outConn.Path, Multi: multi}
		if cs, ok := src.(*store.CSVSource); ok {
			fileSink.Delim, fileSink.CRLF, fileSink.BOM = cs.Delim, cs.CRLF, cs.BOM
		}
		sink = fileSink
	default:
		if outConn.Type == config.SQLite {
			if config.IsFile(srcConn.Type) && samePath(outConn.Path, srcConn.Path) {
				return nil, fmt.Errorf("the output %s is the source file: writing there would destroy the original", outConn.Path)
			}
			if exists(outConn.Path) {
				switch cfg.Output.IfExists {
				case "replace":
					for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
						os.Remove(outConn.Path + suffix)
					}
				case "append":
				default:
					return nil, fmt.Errorf("the output file %s already exists: set output.if_exists to replace or append", outConn.Path)
				}
			}
		}
		s, err := store.OpenSQLSink(ctx, outConn, cfg.Output.IfExists)
		if err != nil {
			return nil, fmt.Errorf("opening the output: %w", err)
		}
		sink = s
	}
	defer sink.Close()

	// Plan every table before reading any data, so a config that does not
	// fit the source fails before anything is written.
	type planned struct {
		tbl     config.Table
		name    string
		srcCols []store.Column
		tr      *Transformer
		dropped []string
		kept    []string
	}
	var plans []*planned
	for _, tbl := range cfg.Tables {
		name := tbl.Name
		if !inSource[name] {
			name = srcTables[0]
		}
		srcCols, err := src.Columns(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("table %s: %w", tbl.Name, err)
		}
		cols, drop, dropped, kept, err := plan(tbl, srcCols, cfg.UnknownColumnPolicy())
		if err != nil {
			return nil, err
		}
		tr := NewTransformer(eng, cols, drop, tbl.DateAnchor)
		if len(tr.emit) == 0 {
			return nil, fmt.Errorf("table %s: every column would be dropped", tbl.Name)
		}
		plans = append(plans, &planned{tbl: tbl, name: name, srcCols: srcCols, tr: tr, dropped: dropped, kept: kept})
	}

	// Learning pass: see Engine.recall.
	for _, p := range plans {
		if !p.tr.NeedsLearning() {
			continue
		}
		var rows int64
		err := src.Read(ctx, p.name, func(row []any) error {
			p.tr.Learn(row)
			rows++
			if opts.Progress != nil && rows%5000 == 0 {
				opts.Progress(p.tbl.Name+" (reading names)", rows, -1)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("table %s: %w", p.tbl.Name, err)
		}
	}

	for _, p := range plans {
		tbl, name, tr := p.tbl, p.name, p.tr
		outCols := tr.OutputColumns(p.srcCols)
		var ddl []string
		if ss, ok := src.(*store.SQLSource); ok && len(p.dropped) == 0 && cfg.Output.Type == config.SQLite {
			ddl = ss.DDL(ctx, name)
		}
		total, _ := src.Count(ctx, name)
		if err := sink.Begin(ctx, tbl.Name, outCols, ddl); err != nil {
			return nil, err
		}
		var rows int64
		err = src.Read(ctx, name, func(row []any) error {
			if err := sink.Write(tr.Apply(row)); err != nil {
				return err
			}
			rows++
			if opts.Progress != nil && rows%5000 == 0 {
				opts.Progress(tbl.Name, rows, total)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("table %s, after %d rows: %w", tbl.Name, rows, err)
		}
		if err := sink.End(); err != nil {
			return nil, fmt.Errorf("table %s: %w", tbl.Name, err)
		}
		if opts.Progress != nil {
			opts.Progress(tbl.Name, rows, rows)
		}
		tr2 := TableReport{Name: tbl.Name, Rows: rows, Columns: tr.Stats, Dropped: p.dropped, KeptUnlisted: p.kept}
		if fileSink != nil {
			tr2.Output = fileSink.TargetPath(tbl.Name)
		}
		rep.Tables = append(rep.Tables, tr2)
	}
	finish(rep, eng, start)
	return rep, nil
}

func finish(rep *Report, eng *engine.Engine, start time.Time) {
	rep.Collisions = eng.Collisions
	rep.Seconds = time.Since(start).Seconds()
	if rep.Collisions > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("%d values could not be given a unique replacement and share one with another value", rep.Collisions))
	}
	for _, t := range rep.Tables {
		for _, c := range t.Columns {
			seen := c.Changed + c.Unchanged
			if seen >= 20 && c.Unchanged*2 > seen {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s.%s: %d of %d values were left unchanged by pattern %s; check that the pattern suits the column",
					t.Name, c.Name, c.Unchanged, seen, c.Pattern))
			}
		}
	}
}

func runJSON(ctx context.Context, cfg *config.Config, js *store.JSONSource, eng *engine.Engine, srcConn, outConn store.Conn, opts Options, rep *Report) error {
	start := time.Now()
	tbl := cfg.Tables[0]
	if len(cfg.Tables) != 1 {
		return fmt.Errorf("a JSON source holds one table; the config lists %d", len(cfg.Tables))
	}
	tr := NewJSONTransformer(eng, tbl, cfg.UnknownColumnPolicy())
	var w *bufio.Writer
	array := cfg.Output.Type == config.JSON
	if !opts.DryRun {
		if samePath(outConn.Path, srcConn.Path) {
			return fmt.Errorf("the output %s is the source file: writing there would destroy the original", outConn.Path)
		}
		if exists(outConn.Path) && cfg.Output.IfExists != "replace" {
			return fmt.Errorf("the output file %s already exists: set output.if_exists to replace to overwrite it", outConn.Path)
		}
		if dir := filepath.Dir(outConn.Path); dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		f, err := os.OpenFile(outConn.Path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		w = bufio.NewWriterSize(f, 1<<20)
		if array {
			w.WriteString("[")
		}
	}
	if tr.NeedsLearning() {
		if err := js.Records(ctx, 0, func(rec any) error { tr.Learn(rec); return nil }); err != nil {
			return err
		}
	}
	var rows int64
	err := js.Records(ctx, 0, func(rec any) error {
		if err := tr.Apply(rec); err != nil {
			return fmt.Errorf("record %d: %w", rows+1, err)
		}
		if w != nil {
			if array {
				if rows > 0 {
					w.WriteString(",")
				}
				w.WriteString("\n  ")
			}
			if err := store.EncodeJSON(w, rec); err != nil {
				return err
			}
			if !array {
				w.WriteByte('\n')
			}
		}
		rows++
		if opts.Progress != nil && rows%5000 == 0 {
			opts.Progress(tbl.Name, rows, -1)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if w != nil {
		if array {
			w.WriteString("\n]\n")
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	if opts.Progress != nil {
		opts.Progress(tbl.Name, rows, rows)
	}
	rep.Tables = append(rep.Tables, TableReport{Name: tbl.Name, Rows: rows, Output: outConn.Path, Columns: tr.ColStats()})
	finish(rep, eng, start)
	return nil
}

// Preview returns the first n rows of a table before and after the config is
// applied, as display strings. Nothing is written anywhere.
func Preview(ctx context.Context, src store.Source, tbl config.Table, key []byte, n int) (cols []string, before, after [][]string, err error) {
	eng := engine.New(key)
	srcCols, err := src.Columns(ctx, tbl.Name)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, c := range srcCols {
		cols = append(cols, c.Name)
	}
	render := func(row []any) []string {
		out := make([]string, len(row))
		for i, v := range row {
			out[i] = store.Text(v)
		}
		return out
	}
	if js, ok := src.(*store.JSONSource); ok {
		idx := map[string]int{}
		for i, c := range cols {
			idx[c] = i
		}
		flat := func(rec any) []string {
			row := make([]string, len(cols))
			seen := make([]bool, len(cols))
			store.Leaves(rec, "", func(p string, v any) {
				if i, ok := idx[p]; ok && !seen[i] {
					seen[i] = true
					if num, isNum := v.(json.Number); isNum {
						v = num.String()
					}
					row[i] = store.Text(v)
				}
			})
			return row
		}
		tr := NewJSONTransformer(eng, tbl, "keep")
		err = js.Records(ctx, n, func(rec any) error {
			before = append(before, flat(rec))
			if err := tr.Apply(rec); err != nil {
				return err
			}
			after = append(after, flat(rec))
			return nil
		})
		return cols, before, after, err
	}
	planned, drop, _, _, err := plan(tbl, srcCols, "keep")
	if err != nil {
		return nil, nil, nil, err
	}
	tr := NewTransformer(eng, planned, drop, tbl.DateAnchor)
	rows, err := src.Sample(ctx, tbl.Name, n)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, r := range rows {
		before = append(before, render(r))
		after = append(after, render(tr.Apply(r)))
	}
	return cols, before, after, nil
}
