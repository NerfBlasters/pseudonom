// Package config defines the pseudonom configuration file.
//
// A config describes what to do, never how to reach the data: it holds no
// hostnames, usernames, passwords or connection strings. Database connections
// are resolved at run time from environment variables (see Endpoint.Env), so
// the same file can be committed to a public repository and used unchanged in
// a pipeline whose secrets come from the CI system.
package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/NerfBlasters/pseudonom/internal/data"
	"github.com/NerfBlasters/pseudonom/internal/engine"
)

const Version = 1

// InPlace is the mode that rewrites a database where it is.
const InPlace = "in_place"

// Endpoint kinds.
const (
	Parquet  = "parquet"
	CSV      = "csv"
	JSON     = "json"
	JSONL    = "jsonl"
	SQLite   = "sqlite"
	MySQL    = "mysql"
	Postgres = "postgres"
	MSSQL    = "mssql"
)

var kinds = map[string]bool{Parquet: true, CSV: true, JSON: true, JSONL: true, SQLite: true, MySQL: true, Postgres: true, MSSQL: true}

// IsFile reports whether the endpoint kind is a local file.
func IsFile(kind string) bool {
	return kind == Parquet || kind == CSV || kind == JSON || kind == JSONL || kind == SQLite
}

// IsServer reports whether the endpoint kind is a network database.
func IsServer(kind string) bool { return kind == MySQL || kind == Postgres || kind == MSSQL }

// Config is the whole file.
type Config struct {
	Version int `yaml:"version" json:"version"`
	// Mode is "copy" (default): read the source, write a sanitized copy to
	// the output. Or "in_place": rewrite the target database where it is.
	Mode   string   `yaml:"mode,omitempty" json:"mode,omitempty"`
	Source Endpoint `yaml:"source,omitempty" json:"source"`
	Output Endpoint `yaml:"output,omitempty" json:"output"`
	// Target is the database an in_place run modifies. Its connection comes
	// from PSEUDONOM_TARGET_*, deliberately not from the source variables.
	Target  Endpoint `yaml:"target,omitempty" json:"target"`
	Options Options  `yaml:"options,omitempty" json:"options"`
	// Wordlists replaces built-in replacement lists with files of your own:
	// list name (given, family, streets, adjectives, nouns) to the path of
	// a text file with one word per line. A relative path is looked up from
	// the folder the config file is in. The lists are part of the mapping:
	// change one and the same key gives different replacements.
	Wordlists map[string]string `yaml:"wordlists,omitempty" json:"wordlists,omitempty"`
	Tables    []Table           `yaml:"tables" json:"tables"`

	// Dir is the folder the config was loaded from; it is not part of the
	// file.
	Dir string `yaml:"-" json:"-"`
}

// Endpoint is where data is read from or written to.
type Endpoint struct {
	// Type is parquet, csv, json, jsonl, sqlite, mysql, postgres or mssql.
	Type string `yaml:"type" json:"type"`
	// Path is the file for parquet, csv, json, jsonl and sqlite endpoints. It may be
	// overridden by <Env>_PATH or the command line.
	Path string `yaml:"path,omitempty" json:"path,omitempty"`
	// Env is the prefix of the environment variables that carry the
	// connection: <Env>_DSN, or <Env>_HOST, _PORT, _USER, _PASSWORD,
	// _DATABASE and _PARAMS. It defaults to PSEUDONOM_SOURCE for the source
	// and PSEUDONOM_OUTPUT for the output.
	Env string `yaml:"env,omitempty" json:"env,omitempty"`
	// IfExists applies to the output only: "fail" (default) refuses to touch
	// existing files or non-empty tables, "replace" overwrites them, and
	// "append" adds rows to existing tables.
	IfExists string `yaml:"if_exists,omitempty" json:"if_exists,omitempty"`
}

// Options are run-wide settings.
type Options struct {
	// OnUnknownColumn decides what happens when the source has a column the
	// config does not mention: "fail" (default), "keep" or "drop". Failing is
	// what stops a newly added column of personal data from flowing into the
	// sanitized copy unreviewed.
	OnUnknownColumn string `yaml:"on_unknown_column,omitempty" json:"on_unknown_column,omitempty"`
	// OnUnknownTable applies to in_place runs: what to do when the target
	// has a table the config does not list. "fail" (default) stops, because
	// an unlisted table would stay in the database exactly as it was;
	// "keep" accepts that.
	OnUnknownTable string `yaml:"on_unknown_table,omitempty" json:"on_unknown_table,omitempty"`
	// KeyEnv names the environment variable holding the secret key. It
	// defaults to PSEUDONOM_KEY.
	KeyEnv string `yaml:"key_env,omitempty" json:"key_env,omitempty"`
}

// Table is one table (or the single table of a Parquet, CSV or JSON file).
type Table struct {
	Name string `yaml:"name" json:"name"`
	// DateAnchor lists the columns whose values decide how far this row's
	// dates are shifted. Naming a customer key here makes every table shift
	// that customer's dates by the same amount. By default the row's other
	// pseudonymized columns are used.
	DateAnchor []string `yaml:"date_anchor,omitempty" json:"date_anchor,omitempty"`
	// Truncate, for in_place runs, deletes every row of the table instead
	// of rewriting it. Use it for logs and caches nobody needs in dev.
	Truncate bool     `yaml:"truncate,omitempty" json:"truncate,omitempty"`
	Columns  []Column `yaml:"columns,omitempty" json:"columns"`
}

// Column is one column, or one JSON path such as "orders[].address.city".
type Column struct {
	Name    string `yaml:"name" json:"name"`
	Pattern string `yaml:"pattern" json:"pattern"`
	// Group ties related columns of one row together when a row describes
	// more than one person or address (for example group "billing" and
	// group "shipping"). Columns with the same group see each other.
	Group   string            `yaml:"group,omitempty" json:"group,omitempty"`
	Options map[string]string `yaml:"options,omitempty" json:"options,omitempty"`
}

// EnvPrefix returns the environment variable prefix for the endpoint.
func (e Endpoint) EnvPrefix(def string) string {
	if e.Env != "" {
		return e.Env
	}
	return def
}

// KeyVar returns the name of the environment variable holding the key.
func (c *Config) KeyVar() string {
	if c.Options.KeyEnv != "" {
		return c.Options.KeyEnv
	}
	return "PSEUDONOM_KEY"
}

// UnknownColumnPolicy returns the effective on_unknown_column setting.
func (c *Config) UnknownColumnPolicy() string {
	if c.Options.OnUnknownColumn == "" {
		return "fail"
	}
	return c.Options.OnUnknownColumn
}

// Load reads and validates a config file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := Parse(b)
	if err != nil {
		return nil, err
	}
	c.Dir = filepath.Dir(path)
	return c, nil
}

// Parse decodes and validates a config document.
func Parse(b []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Validate checks the config for mistakes that do not need the data to find.
func (c *Config) Validate() error {
	if c.Version != Version {
		return fmt.Errorf("config: version must be %d, got %d", Version, c.Version)
	}
	switch c.Mode {
	case "", "copy":
		if c.Target != (Endpoint{}) {
			return fmt.Errorf("config: target is only for mode: in_place")
		}
	case InPlace:
		if c.Source != (Endpoint{}) || c.Output != (Endpoint{}) {
			return fmt.Errorf("config: an in_place run has a target, not a source and output")
		}
		if c.Target.Type != SQLite && !IsServer(c.Target.Type) {
			return fmt.Errorf("config: target.type %q must be a database: sqlite, mysql, postgres or mssql", c.Target.Type)
		}
		if c.Target.IfExists != "" {
			return fmt.Errorf("config: target does not take if_exists")
		}
		if c.Options.OnUnknownColumn == "drop" {
			return fmt.Errorf("config: on_unknown_column: drop is not available in_place; use fail or keep")
		}
		switch c.Options.OnUnknownTable {
		case "", "fail", "keep":
		default:
			return fmt.Errorf("config: options.on_unknown_table %q must be fail or keep", c.Options.OnUnknownTable)
		}
		return c.validateTables()
	default:
		return fmt.Errorf("config: mode %q must be copy or in_place", c.Mode)
	}
	if c.Options.OnUnknownTable != "" {
		return fmt.Errorf("config: options.on_unknown_table is only for mode: in_place")
	}
	if !kinds[c.Source.Type] {
		return fmt.Errorf("config: source.type %q is not one of %s", c.Source.Type, kindList())
	}
	if !kinds[c.Output.Type] {
		return fmt.Errorf("config: output.type %q is not one of %s", c.Output.Type, kindList())
	}
	if c.Source.Type == Parquet || c.Output.Type == Parquet {
		if c.Source.Type != Parquet || c.Output.Type != Parquet || len(c.Tables) != 1 || c.Output.IfExists == "append" {
			return fmt.Errorf("Parquet requires one Parquet source and output table with fail or replace policy")
		}
	}
	srcJSON := c.Source.Type == JSON || c.Source.Type == JSONL
	outJSON := c.Output.Type == JSON || c.Output.Type == JSONL
	if srcJSON && !outJSON {
		return fmt.Errorf("config: a %s source is a document tree and can only be written as json or jsonl, not %s", c.Source.Type, c.Output.Type)
	}
	switch c.Output.IfExists {
	case "", "fail", "replace", "append":
	default:
		return fmt.Errorf("config: output.if_exists %q must be fail, replace or append", c.Output.IfExists)
	}
	switch c.Options.OnUnknownColumn {
	case "", "fail", "keep", "drop":
	default:
		return fmt.Errorf("config: options.on_unknown_column %q must be fail, keep or drop", c.Options.OnUnknownColumn)
	}
	return c.validateTables()
}

func (c *Config) validateTables() error {
	switch c.Options.OnUnknownColumn {
	case "", "fail", "keep", "drop":
	default:
		return fmt.Errorf("config: options.on_unknown_column %q must be fail, keep or drop", c.Options.OnUnknownColumn)
	}
	for name, path := range c.Wordlists {
		if !data.Editable(name) {
			return fmt.Errorf("config: wordlists: %q is not a list that can be replaced (choose from %s)", name, strings.Join(data.EditableNames(), ", "))
		}
		if strings.TrimSpace(path) == "" {
			return fmt.Errorf("config: wordlists: %s has no file path", name)
		}
	}
	if len(c.Tables) == 0 {
		return fmt.Errorf("config: no tables")
	}
	seenTable := map[string]bool{}
	for _, t := range c.Tables {
		if t.Name == "" {
			return fmt.Errorf("config: a table has no name")
		}
		if seenTable[t.Name] {
			return fmt.Errorf("config: table %q is listed twice", t.Name)
		}
		seenTable[t.Name] = true
		if t.Truncate {
			if c.Mode != InPlace {
				return fmt.Errorf("config: table %q: truncate is only for mode: in_place (in a copy, simply leave the table out)", t.Name)
			}
			if len(t.Columns) > 0 {
				return fmt.Errorf("config: table %q: a truncated table lists no columns", t.Name)
			}
			continue
		}
		seen := map[string]bool{}
		for _, col := range t.Columns {
			if col.Name == "" {
				return fmt.Errorf("config: table %q has a column with no name", t.Name)
			}
			if seen[col.Name] {
				return fmt.Errorf("config: table %q lists column %q twice", t.Name, col.Name)
			}
			seen[col.Name] = true
			if _, ok := engine.Lookup(col.Pattern); !ok {
				return fmt.Errorf("config: table %q column %q: unknown pattern %q (run `pseudonom patterns` for the list)", t.Name, col.Name, col.Pattern)
			}
		}
		for _, a := range t.DateAnchor {
			if !seen[a] {
				return fmt.Errorf("config: table %q date_anchor names %q, which is not a listed column", t.Name, a)
			}
		}
	}
	return nil
}

func kindList() string {
	out := make([]string, 0, len(kinds))
	for k := range kinds {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

const header = `# pseudonom configuration
#
# This file is safe to commit: it contains no hosts, credentials or connection
# strings. Connections and the secret key come from environment variables:
#
#   PSEUDONOM_KEY                  secret key; the same key gives the same
#                                  replacements on every run
#   PSEUDONOM_SOURCE_DSN           e.g. postgres://user:pass@host:5432/db
#   PSEUDONOM_OUTPUT_DSN           (or _HOST, _PORT, _USER, _PASSWORD, _DATABASE)
#   PSEUDONOM_SOURCE_PATH          overrides source.path for file sources
#   PSEUDONOM_OUTPUT_PATH          overrides output.path for file outputs
#   PSEUDONOM_TARGET_DSN           the database a "mode: in_place" run rewrites
#
# Run it with:  pseudonom run -c pseudonom.yaml

`

// WordlistPath resolves the file of a custom word list against the folder
// the config was loaded from.
func (c *Config) WordlistPath(name string) string {
	p := c.Wordlists[name]
	if filepath.IsAbs(p) || c.Dir == "" {
		return p
	}
	return filepath.Join(c.Dir, p)
}

// Marshal renders the config as commented YAML.
func (c *Config) Marshal() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(header)
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(c); err != nil {
		return nil, err
	}
	enc.Close()
	return buf.Bytes(), nil
}
