// Command pseudonom replaces personal data with realistic stand-ins.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"text/tabwriter"

	"github.com/NerfBlasters/pseudonom/internal/config"
	"github.com/NerfBlasters/pseudonom/internal/data"
	"github.com/NerfBlasters/pseudonom/internal/engine"
	"github.com/NerfBlasters/pseudonom/internal/pipeline"
	"github.com/NerfBlasters/pseudonom/internal/store"
	"github.com/NerfBlasters/pseudonom/internal/web"
)

// A packaged binary sets version at link time. Versioned go installs
// carry the resolved module version in their Go build information.
var version string

func init() {
	if version == "" {
		version = "dev"
		if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
			version = info.Main.Version
		}
	}
}

const usage = `pseudonom - replace personal data with realistic, consistent stand-ins

Usage:
  pseudonom ui        open the configuration GUI in your browser (localhost only)
  pseudonom run       apply a config file; for scripts and CI pipelines
  pseudonom scan      inspect a source and print a suggested config
  pseudonom patterns  list the replacement patterns
  pseudonom wordlists list the word lists, or print one: pseudonom wordlists given
  pseudonom keygen    print a new random secret key
  pseudonom version

Run "pseudonom <command> -h" for a command's flags.

Connections and the key are read from the environment, never from the config:
  PSEUDONOM_KEY                    secret key; same key, same replacements
  PSEUDONOM_SOURCE_DSN             postgres://user:pass@host:5432/db
  PSEUDONOM_OUTPUT_DSN             mysql://..., sqlserver://...
    or PSEUDONOM_SOURCE_HOST, _PORT, _USER, _PASSWORD, _DATABASE, _PARAMS
  PSEUDONOM_SOURCE_PATH, PSEUDONOM_OUTPUT_PATH   for file sources and outputs
  PSEUDONOM_TARGET_DSN (or _HOST, ...)           the database a "mode: in_place"
                                                 config rewrites where it is
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var err error
	switch os.Args[1] {
	case "ui":
		err = cmdUI(ctx, os.Args[2:])
	case "run":
		err = cmdRun(ctx, os.Args[2:])
	case "scan":
		err = cmdScan(ctx, os.Args[2:])
	case "patterns":
		cmdPatterns()
	case "wordlists":
		err = cmdWordlists(os.Args[2:])
	case "keygen":
		b := make([]byte, 32)
		rand.Read(b)
		fmt.Println(base64.RawURLEncoding.EncodeToString(b))
	case "version", "-v", "--version":
		fmt.Println("pseudonom", version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "pseudonom: unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "pseudonom:", err)
		os.Exit(1)
	}
}

// cmdWordlists lists the built-in word lists, or prints one so that it can
// be edited and named in a config's "wordlists" section.
func cmdWordlists(args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		for _, l := range data.ListInfos {
			text, _ := data.BuiltinText(l.Name)
			kind := "replaceable"
			if !l.Editable {
				kind = "read-only"
			}
			fmt.Fprintf(w, "%s\t%d entries\t%s\t%s\n", l.Name, strings.Count(text, "\n")-btoi(!l.Editable), kind, l.Label)
		}
		w.Flush()
		fmt.Println("\nPrint one with: pseudonom wordlists <name> > wordlists/<name>.txt")
		fmt.Println("Use your own in a config with:\n\n  wordlists:\n    given: wordlists/given.txt")
		return nil
	}
	text, ok := data.BuiltinText(args[0])
	if !ok {
		return fmt.Errorf("there is no word list called %q", args[0])
	}
	fmt.Print(text)
	return nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func cmdUI(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ui", flag.ExitOnError)
	port := fs.Int("port", 0, "port to listen on (default: a free one)")
	noOpen := fs.Bool("no-open", false, "do not open the browser")
	fs.Parse(args)
	return web.Serve(ctx, web.Options{Port: *port, OpenBrowser: !*noOpen, Version: version})
}

func cmdRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := fs.String("c", "pseudonom.yaml", "config file")
	srcPath := fs.String("source-path", "", "override the source file path")
	outPath := fs.String("output-path", "", "override the output file path")
	reportPath := fs.String("report", "", "write a JSON report of the run to this file")
	dryRun := fs.Bool("dry-run", false, "read and transform everything but write nothing")
	replace := fs.Bool("replace", false, "overwrite existing output (same as output.if_exists: replace)")
	quiet := fs.Bool("q", false, "print errors only")
	confirm := fs.String("confirm-database", os.Getenv("PSEUDONOM_CONFIRM_DATABASE"), "in-place runs: the name of the database you intend to modify")
	force := fs.Bool("force", false, "in-place runs: proceed on a database an earlier in-place run already touched")
	fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if cfg.Mode == config.InPlace && (*srcPath != "" || *outPath != "" || *replace) {
		return fmt.Errorf("--source-path, --output-path and --replace do not apply to an in_place config")
	}
	if *srcPath != "" {
		cfg.Source.Path = *srcPath
	}
	if *outPath != "" {
		cfg.Output.Path = *outPath
	}
	if *replace {
		cfg.Output.IfExists = "replace"
	}
	getenv := os.Getenv
	if *srcPath != "" || *outPath != "" {
		// An explicit flag wins over the environment.
		getenv = func(k string) string {
			if (k == cfg.Source.EnvPrefix("PSEUDONOM_SOURCE")+"_PATH" && *srcPath != "") ||
				(k == cfg.Output.EnvPrefix("PSEUDONOM_OUTPUT")+"_PATH" && *outPath != "") {
				return ""
			}
			return os.Getenv(k)
		}
	}
	if *reportPath != "" {
		if err := pipeline.CheckReportPath(*reportPath, *cfgPath, cfg, getenv); err != nil {
			return err
		}
	}
	opts := pipeline.Options{Getenv: getenv, DryRun: *dryRun, ConfirmDatabase: *confirm, Force: *force}
	if !*quiet {
		opts.Progress = func(table string, rows, total int64) {
			if total > 0 {
				fmt.Fprintf(os.Stderr, "\r%s: %d / %d rows", table, rows, total)
			} else {
				fmt.Fprintf(os.Stderr, "\r%s: %d rows", table, rows)
			}
			if rows == total {
				fmt.Fprintln(os.Stderr)
			}
		}
	}
	rep, err := pipeline.Run(ctx, cfg, opts)
	if err != nil {
		if !*quiet {
			fmt.Fprintln(os.Stderr)
		}
		return err
	}
	if *reportPath != "" {
		if err := pipeline.CheckReportPath(*reportPath, *cfgPath, cfg, getenv); err != nil {
			return err
		}
		b, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(*reportPath, append(b, '\n'), 0o644); err != nil {
			return err
		}
	}
	if !*quiet {
		printReport(rep)
	}
	return nil
}

func printReport(rep *pipeline.Report) {
	w := tabwriter.NewWriter(os.Stderr, 0, 4, 2, ' ', 0)
	for _, t := range rep.Tables {
		switch {
		case t.Truncated:
			fmt.Fprintf(w, "\n%s\temptied, %d rows deleted\t\n", t.Name, t.Rows)
		case rep.InPlace:
			fmt.Fprintf(w, "\n%s\t%d rows, %d rewritten\t\n", t.Name, t.Rows, t.Updated)
		default:
			fmt.Fprintf(w, "\n%s\t%d rows\t%s\n", t.Name, t.Rows, t.Output)
		}
		for _, c := range t.Columns {
			if c.Pattern == engine.Keep {
				continue
			}
			fmt.Fprintf(w, "  %s\t%s\t%d changed, %d unchanged, %d empty\n", c.Name, c.Pattern, c.Changed, c.Unchanged, c.Empty)
		}
		if len(t.Dropped) > 0 {
			fmt.Fprintf(w, "  dropped (not in config):\t%s\n", strings.Join(t.Dropped, ", "))
		}
		if len(t.KeptUnlisted) > 0 {
			fmt.Fprintf(w, "  kept (not in config):\t%s\n", strings.Join(t.KeptUnlisted, ", "))
		}
	}
	w.Flush()
	if len(rep.SkippedTables) > 0 && !rep.InPlace {
		fmt.Fprintf(os.Stderr, "\nnot in the config, so not copied: %s\n", strings.Join(rep.SkippedTables, ", "))
	}
	for _, l := range rep.Wordlists {
		fmt.Fprintln(os.Stderr, "word list", l)
	}
	for _, warn := range rep.Warnings {
		fmt.Fprintln(os.Stderr, "warning:", warn)
	}
	if rep.ForeignKeys > 0 && !rep.DryRun {
		fmt.Fprintf(os.Stderr, "\n%d foreign keys had their columns replaced on both ends and were verified afterwards\n", rep.ForeignKeys)
	}
	verb := "done"
	if rep.InPlace {
		verb = "database " + rep.Database + " sanitized in place"
	}
	if rep.DryRun {
		verb = "dry run complete, nothing written"
	}
	fmt.Fprintf(os.Stderr, "\n%s in %.1fs; key: %s\n", verb, rep.Seconds, rep.Key)
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func cmdScan(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("scan", flag.ExitOnError)
	kind := fs.String("type", "", "source type: parquet, csv, json, jsonl, sqlite, mysql, postgres or mssql (guessed from --path when omitted)")
	path := fs.String("path", "", "source file, for parquet, csv, json, jsonl and sqlite")
	outType := fs.String("output-type", "", "output type to write into the config (default: same as the source)")
	outPath := fs.String("output-path", "", "output path to write into the config")
	inPlace := fs.Bool("in-place", false, "write a config that sanitizes the database in place; reads PSEUDONOM_TARGET_* instead of PSEUDONOM_SOURCE_*")
	var tables multiFlag
	fs.Var(&tables, "table", "table to include (repeatable; default: all)")
	fs.Parse(args)
	prefix := "PSEUDONOM_SOURCE"
	if *inPlace {
		prefix = "PSEUDONOM_TARGET"
	}

	if *kind == "" {
		*kind = store.KindFromPath(*path)
		if *kind == "" {
			return fmt.Errorf("give --type, or a --path ending in .parquet, .csv, .json, .jsonl, .sqlite or .db")
		}
	}
	ep := config.Endpoint{Type: *kind, Path: *path}
	conn, err := store.ConnFromEnv(ep, prefix, os.Getenv)
	if err != nil {
		return err
	}
	src, err := store.OpenSource(ctx, conn)
	if err != nil {
		return err
	}
	defer src.Close()
	if len(tables) == 0 {
		if tables, err = src.Tables(ctx); err != nil {
			return err
		}
	}
	cfg := &config.Config{Version: config.Version, Source: ep, Output: config.Endpoint{Type: *outType, Path: *outPath}}
	if cfg.Output.Type == "" {
		cfg.Output.Type = *kind
	}
	if cfg.Output.Path == "" && config.IsFile(cfg.Output.Type) {
		cfg.Output.Path = store.DefaultOutputPath(*path, cfg.Output.Type)
	}
	if *inPlace {
		if *outType != "" || *outPath != "" {
			return fmt.Errorf("--in-place has no output")
		}
		cfg = &config.Config{Version: config.Version, Mode: config.InPlace, Target: ep}
	}
	for _, t := range tables {
		if t == store.StateTable {
			continue
		}
		infos, err := pipeline.Inspect(ctx, src, t)
		if err != nil {
			return fmt.Errorf("table %s: %w", t, err)
		}
		cfg.Tables = append(cfg.Tables, pipeline.SuggestTable(t, infos))
		for _, c := range infos {
			if c.Suggestion.Pattern != "" {
				mark := "selected"
				if c.Suggestion.Confidence < pipeline.AutoSelectThreshold {
					mark = "not selected, low confidence"
				}
				fmt.Fprintf(os.Stderr, "%s.%s -> %s (%.0f%%, %s; %s)\n", t, c.Name, c.Suggestion.Pattern, c.Suggestion.Confidence*100, c.Suggestion.Reason, mark)
			}
		}
	}
	if ss, ok := src.(*store.SQLSource); ok {
		if fks, err := ss.ForeignKeys(ctx); err == nil {
			for _, note := range pipeline.MatchForeignKeys(cfg.Tables, fks) {
				fmt.Fprintln(os.Stderr, note)
			}
		}
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	b, err := cfg.Marshal()
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "\nThese are suggestions. Review every column before trusting the output.")
	_, err = os.Stdout.Write(b)
	return err
}

func cmdPatterns() {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	cat := ""
	for _, p := range engine.Patterns() {
		if p.Category != cat {
			cat = p.Category
			fmt.Fprintf(w, "\n%s\t\n", strings.ToUpper(cat))
		}
		fmt.Fprintf(w, "  %s\t%s\n", p.Name, p.Description)
		for _, o := range p.Options {
			fmt.Fprintf(w, "  \t  option %s (default %q): %s\n", o.Name, o.Default, o.Description)
		}
	}
	w.Flush()
}
