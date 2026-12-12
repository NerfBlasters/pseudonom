package pipeline

import (
	"bufio"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/NerfBlasters/pseudonom/internal/config"
	"github.com/NerfBlasters/pseudonom/internal/data"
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
	// Wordlists describes the word lists that replaced built-in ones.
	Wordlists []string `json:"wordlists,omitempty"`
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
	// Lists, when set, are the custom word lists to use (list name to
	// words), instead of the files named in the config. The UI sets them
	// from what was edited in the page.
	Lists map[string][]string
}

// LoadLists reads the word list files a config names.
func LoadLists(cfg *config.Config) (map[string][]string, error) {
	out := map[string][]string{}
	for name := range cfg.Wordlists {
		path := cfg.WordlistPath(name)
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("word list %s: %w", name, err)
		}
		words, err := data.ParseWords(string(b))
		if err != nil {
			return nil, fmt.Errorf("word list %s (%s): %w", name, path, err)
		}
		out[name] = words
	}
	return out, nil
}

// NewEngine returns the engine for a key and a set of custom word lists, and
// a description of each list for the report.
func NewEngine(key []byte, custom map[string][]string) (*engine.Engine, []string, error) {
	lists, err := data.NewLists(custom)
	if err != nil {
		return nil, nil, err
	}
	var notes []string
	for _, name := range data.EditableNames() {
		if w, ok := custom[name]; ok {
			notes = append(notes, fmt.Sprintf("%s: your own list of %d words", name, len(w)))
		}
	}
	return engine.NewWithLists(key, lists), notes, nil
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
	// A hard link or a second path to the same file is the same file.
	if sa, err := os.Stat(a); err == nil {
		if sb, err := os.Stat(b); err == nil {
			return os.SameFile(sa, sb)
		}
	}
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
	if aa == bb {
		return true
	}
	// A new file may live under a symlinked directory before either
	// spelling of the file exists.
	if filepath.Base(aa) == filepath.Base(bb) && filepath.Dir(aa) != aa && filepath.Dir(bb) != bb {
		return samePath(filepath.Dir(aa), filepath.Dir(bb))
	}
	return false
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func directoryOutput(kind, path string) bool {
	extKind := store.KindFromPath(path)
	switch kind {
	case config.Parquet:
		return extKind != config.Parquet
	case config.CSV, config.JSON, config.JSONL:
		return extKind != config.CSV && extKind != config.JSON && extKind != config.JSONL
	}
	return false
}

// CheckReportPath guards files a run reads or writes, including per-table
// outputs and the sidecars SQLite may create or remove during a run.
func CheckReportPath(report, configPath string, cfg *config.Config, getenv func(string) string) error {
	paths := []string{configPath}
	for name := range cfg.Wordlists {
		paths = append(paths, cfg.WordlistPath(name))
	}
	for _, item := range []struct {
		ep     config.Endpoint
		prefix string
	}{
		{cfg.Source, "PSEUDONOM_SOURCE"},
		{cfg.Output, "PSEUDONOM_OUTPUT"},
		{cfg.Target, "PSEUDONOM_TARGET"},
	} {
		if !config.IsFile(item.ep.Type) {
			continue
		}
		path := getenv(item.ep.EnvPrefix(item.prefix) + "_PATH")
		if path == "" {
			path = item.ep.Path
		}
		if path == "" {
			continue
		}
		paths = append(paths, path)
		if item.ep.Type == config.SQLite {
			for _, suffix := range []string{"-wal", "-shm", "-journal"} {
				paths = append(paths, path+suffix)
			}
		}
		if item.prefix == "PSEUDONOM_OUTPUT" && directoryOutput(item.ep.Type, path) {
			sink := store.FileSink{Path: path, Kind: item.ep.Type, Multi: true}
			for _, tbl := range cfg.Tables {
				paths = append(paths, sink.TargetPath(tbl.Name))
			}
		}
	}
	for _, path := range paths {
		if samePath(report, path) {
			return fmt.Errorf("the report path conflicts with a file used by the run")
		}
	}
	return nil
}

// fileTarget decides whether a file output is one file or a directory of
// files, and refuses to overwrite anything unless if_exists allows it.
func fileTarget(cfg *config.Config, out, src store.Conn) (multi bool, err error) {
	multi = directoryOutput(cfg.Output.Type, out.Path)
	if !multi && len(cfg.Tables) > 1 {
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
	custom := opts.Lists
	if custom == nil {
		if custom, err = LoadLists(cfg); err != nil {
			return nil, err
		}
	}
	eng, listNotes, err := NewEngine(key, custom)
	if err != nil {
		return nil, err
	}
	rep := &Report{Key: keySource, DryRun: opts.DryRun, Wordlists: listNotes}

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

	records, isRecords := store.AsRecords(src)
	if ps, ok := src.(*store.ParquetSource); ok && cfg.Output.Type != config.Parquet {
		switch {
		case isRecords:
		case cfg.Output.Type == config.JSON || cfg.Output.Type == config.JSONL:
			// Read as records, so a struct stays an object in JSON.
			records, isRecords = ps, true
		default:
			// Any other output reads the file as ordinary rows.
			if src, err = ps.Portable(); err != nil {
				return nil, err
			}
		}
	}
	if ps, ok := src.(*store.ParquetSource); ok && cfg.Output.Type == config.Parquet {
		if ps.Nested() {
			return nil, store.ErrParquetNotRewritable
		}
		tbl := cfg.Tables[0]
		fields, err := ps.Columns(ctx, tbl.Name)
		if err != nil {
			return nil, err
		}
		cols, drop, dropped, kept, err := plan(tbl, fields, cfg.UnknownColumnPolicy())
		if err != nil {
			return nil, err
		}
		tr := NewTransformer(eng, cols, drop, tbl.DateAnchor)
		if tr.NeedsLearning() {
			if err := ps.Read(ctx, tbl.Name, func(row []any) error { tr.Learn(row); return nil }); err != nil {
				return nil, err
			}
		}
		patterns := make([]string, len(cols))
		for i, c := range cols {
			patterns[i] = c.Pattern
			if drop[i] {
				patterns[i] = store.OmitParquetField
			}
		}
		var rows int64
		total, _ := ps.Count(ctx, tbl.Name)
		err = ps.Rewrite(ctx, outConn.Path, cfg.Output.IfExists == "replace", opts.DryRun, patterns, func(row []any) []any {
			rows++
			if opts.Progress != nil && rows%5000 == 0 {
				opts.Progress(tbl.Name, rows, total)
			}
			return tr.Apply(row)
		})
		if err != nil {
			return nil, err
		}
		if opts.Progress != nil {
			opts.Progress(tbl.Name, rows, total)
		}
		rep.Tables = append(rep.Tables, TableReport{Name: tbl.Name, Rows: rows, Output: outConn.Path, Columns: tr.Stats, Dropped: dropped, KeptUnlisted: kept})
		finish(rep, eng, start)
		return rep, nil
	}
	if isRecords {
		js := records
		run := runJSON
		if cfg.Output.Type != config.JSON && cfg.Output.Type != config.JSONL {
			run = runJSONTable
		}
		if err := run(ctx, cfg, js, eng, srcConn, outConn, opts, rep); err != nil {
			return nil, err
		}
		rep.Collisions = eng.Collisions
		rep.Seconds = time.Since(start).Seconds()
		return rep, nil
	}

	sink, target, err := openSink(ctx, cfg, src, srcConn, outConn, opts.DryRun)
	if err != nil {
		return nil, err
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
		setParquetColumns(sink, tbl, outCols)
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
		if target != nil {
			tr2.Output = target(tbl.Name)
		}
		rep.Tables = append(rep.Tables, tr2)
	}
	finish(rep, eng, start)
	return rep, nil
}

// openSink opens the output of a copy run. target, when not nil, names the
// file a table is written to.
func openSink(ctx context.Context, cfg *config.Config, src store.Source, srcConn, outConn store.Conn, dry bool) (sink store.Sink, target func(string) string, err error) {
	switch {
	case dry:
		return nullSink{}, nil, nil
	case cfg.Output.Type == config.CSV || cfg.Output.Type == config.JSON || cfg.Output.Type == config.JSONL:
		multi, err := fileTarget(cfg, outConn, srcConn)
		if err != nil {
			return nil, nil, err
		}
		fs := &store.FileSink{Kind: cfg.Output.Type, Path: outConn.Path, Multi: multi}
		if cs, ok := src.(*store.CSVSource); ok {
			fs.Delim, fs.CRLF, fs.BOM = cs.Delim, cs.CRLF, cs.BOM
		}
		return fs, fs.TargetPath, nil
	case cfg.Output.Type == config.Parquet:
		ps, err := store.NewParquetSink(outConn.Path, cfg.Output.IfExists, srcConn.Type)
		if err != nil {
			return nil, nil, err
		}
		ps.Multi = directoryOutput(config.Parquet, outConn.Path)
		if !ps.Multi && len(cfg.Tables) > 1 {
			return nil, nil, fmt.Errorf("the output path %s is a single file but %d tables are configured: give a directory instead", outConn.Path, len(cfg.Tables))
		}
		for _, t := range cfg.Tables {
			p := ps.TargetPath(t.Name)
			if config.IsFile(srcConn.Type) && samePath(p, srcConn.Path) {
				return nil, nil, fmt.Errorf("the output %s is the source file: writing there would destroy the original", p)
			}
			if exists(p) && cfg.Output.IfExists != "replace" {
				return nil, nil, fmt.Errorf("the output file %s already exists: set output.if_exists to replace to overwrite it", p)
			}
		}
		return ps, ps.TargetPath, nil
	}
	if outConn.Type == config.SQLite {
		if config.IsFile(srcConn.Type) && samePath(outConn.Path, srcConn.Path) {
			return nil, nil, fmt.Errorf("the output %s is the source file: writing there would destroy the original", outConn.Path)
		}
		if exists(outConn.Path) {
			switch cfg.Output.IfExists {
			case "replace":
				for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
					os.Remove(outConn.Path + suffix)
				}
			case "append":
			default:
				return nil, nil, fmt.Errorf("the output file %s already exists: set output.if_exists to replace or append", outConn.Path)
			}
		}
	}
	s, err := store.OpenSQLSink(ctx, outConn, cfg.Output.IfExists)
	if err != nil {
		return nil, nil, fmt.Errorf("opening the output: %w", err)
	}
	return s, nil, nil
}

// setParquetColumns hands a Parquet output the configured column types and
// patterns of the table it is about to write.
func setParquetColumns(sink store.Sink, tbl config.Table, cols []store.Column) {
	ps, ok := sink.(*store.ParquetSink)
	if !ok {
		return
	}
	types, patterns := map[string]string{}, map[string]string{}
	for _, c := range tbl.Columns {
		if c.ParquetType != "" {
			types[c.Name] = c.ParquetType
		}
		patterns[c.Name] = c.Pattern
	}
	ps.SetColumnOptions(types, patterns)
}

func finish(rep *Report, eng *engine.Engine, start time.Time) {
	rep.Collisions = eng.Collisions
	rep.Seconds = time.Since(start).Seconds()
	if rep.Collisions > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("%d values could not be given a unique replacement and share one with another value", rep.Collisions))
	}
	for _, t := range rep.Tables {
		rep.Warnings = append(rep.Warnings, unchangedWarnings(t.Name, t.Columns, 20)...)
	}
}

// unchangedWarnings names the columns in which a pattern left most values as
// they were, once at least min values have been seen.
func unchangedWarnings(table string, cols []ColStat, min int64) []string {
	var out []string
	for _, c := range cols {
		seen := c.Changed + c.Unchanged
		if reportsUnchanged(c.Pattern) && seen >= min && c.Unchanged*2 > seen {
			out = append(out, fmt.Sprintf("%s.%s: %d of %d values were left unchanged by pattern %s; check that the pattern suits the column",
				table, c.Name, c.Unchanged, seen, c.Pattern))
		}
	}
	return out
}

func runJSON(ctx context.Context, cfg *config.Config, js store.RecordSource, eng *engine.Engine, srcConn, outConn store.Conn, opts Options, rep *Report) error {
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

// jsonMaxColumns bounds the columns a flattened JSON source may produce:
// 4096, or PSEUDONOM_JSON_MAX_COLUMNS (at most 65536).
func jsonMaxColumns(getenv func(string) string) (int, error) {
	v := ""
	if getenv != nil {
		v = getenv("PSEUDONOM_JSON_MAX_COLUMNS")
	}
	if v == "" {
		return 4096, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 65536 {
		return 0, fmt.Errorf("PSEUDONOM_JSON_MAX_COLUMNS must be a whole number from 1 to 65536")
	}
	return n, nil
}

// runJSONTable writes a JSON or JSON Lines source to a table output: each
// record is sanitized as a tree, exactly as for a JSON output, and then
// flattened into one row (see store.Flatten).
func runJSONTable(ctx context.Context, cfg *config.Config, js store.RecordSource, eng *engine.Engine, srcConn, outConn store.Conn, opts Options, rep *Report) error {
	start := time.Now()
	if len(cfg.Tables) != 1 {
		return fmt.Errorf("a JSON source holds one table; the config lists %d", len(cfg.Tables))
	}
	tbl := cfg.Tables[0]
	tr := NewJSONTransformer(eng, tbl, cfg.UnknownColumnPolicy())
	configured := map[string]bool{}
	for _, c := range tbl.Columns {
		configured[c.Name] = true
	}
	drop := cfg.UnknownColumnPolicy() == "drop"

	// The columns are every name any record flattens to, in first-seen
	// order. Values the policy drops never become columns. A name must
	// always come from the same keys, or two fields would share a column.
	index := map[string]int{}
	keys := map[string]string{}
	var cols []store.Column
	var n int64
	// A nested Parquet file has a schema: its columns come from there, so
	// a null struct is NULL cells and every column keeps its type.
	var flat []store.FlatColumn
	if fs, ok := js.(interface{ FlatColumns() []store.FlatColumn }); ok {
		for _, c := range fs.FlatColumns() {
			if drop && !configured[c.Name] && !c.JSON {
				continue
			}
			flat = append(flat, c)
			cols = append(cols, c.Column)
		}
	}
	maxCols, err := jsonMaxColumns(opts.Getenv)
	if err != nil {
		return err
	}
	discover := js.Records
	if flat != nil {
		discover = func(context.Context, int, func(any) error) error { return nil }
	}
	err = discover(ctx, 0, func(rec any) error {
		n++
		err := store.Flatten(rec, func(c store.FlatCell) error {
			if k, ok := keys[c.Name]; ok && k != c.Key {
				return fmt.Errorf("record %d: two different keys flatten to the same column name; rename one in the source", n)
			}
			keys[c.Name] = c.Key
			if drop && !configured[c.Name] && !c.Array {
				return nil
			}
			if _, ok := index[c.Name]; !ok {
				if len(cols) >= maxCols {
					return fmt.Errorf("the records flatten to more than %d columns (raise PSEUDONOM_JSON_MAX_COLUMNS to allow more)", maxCols)
				}
				index[c.Name] = len(cols)
				cols = append(cols, store.Column{Name: c.Name, Type: "TEXT", Nullable: true})
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("record %d: %w", n, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(cols) == 0 {
		return fmt.Errorf("table %s: the records have no values to write", tbl.Name)
	}
	if tr.NeedsLearning() {
		if err := js.Records(ctx, 0, func(rec any) error { tr.Learn(rec); return nil }); err != nil {
			return err
		}
	}
	sink, target, err := openSink(ctx, cfg, js, srcConn, outConn, opts.DryRun)
	if err != nil {
		return err
	}
	defer sink.Close()
	setParquetColumns(sink, tbl, cols)
	if err := sink.Begin(ctx, tbl.Name, cols, nil); err != nil {
		return err
	}
	var rows int64
	err = js.Records(ctx, 0, func(rec any) error {
		if err := tr.Apply(rec); err != nil {
			return fmt.Errorf("record %d: %w", rows+1, err)
		}
		var row []any
		var err error
		if flat != nil {
			row, err = store.FlattenBy(rec, flat)
		} else {
			row = make([]any, len(cols))
			err = store.Flatten(rec, func(c store.FlatCell) error {
				i, ok := index[c.Name]
				if keys[c.Name] != c.Key || (!ok && !(drop && !configured[c.Name])) {
					return fmt.Errorf("record %d changed while it was being read", rows+1)
				}
				if ok {
					row[i] = c.Value
				}
				return nil
			})
		}
		if err != nil {
			return err
		}
		if err := sink.Write(row); err != nil {
			return fmt.Errorf("record %d: %w", rows+1, err)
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
	if err := sink.End(); err != nil {
		return fmt.Errorf("table %s: %w", tbl.Name, err)
	}
	if opts.Progress != nil {
		opts.Progress(tbl.Name, rows, rows)
	}
	t := TableReport{Name: tbl.Name, Rows: rows, Columns: tr.ColStats()}
	if target != nil {
		t.Output = target(tbl.Name)
	}
	rep.Tables = append(rep.Tables, t)
	finish(rep, eng, start)
	return nil
}
