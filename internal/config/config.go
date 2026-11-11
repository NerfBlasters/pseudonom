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
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/NerfBlasters/pseudonom/internal/engine"
)

const Version = 1

// Endpoint kinds.
const (
	CSV      = "csv"
	JSON     = "json"
	JSONL    = "jsonl"
	SQLite   = "sqlite"
	MySQL    = "mysql"
	Postgres = "postgres"
	MSSQL    = "mssql"
)

var kinds = map[string]bool{CSV: true, JSON: true, JSONL: true, SQLite: true, MySQL: true, Postgres: true, MSSQL: true}

// IsFile reports whether the endpoint kind is a local file.
func IsFile(kind string) bool { return kind == CSV || kind == JSON || kind == JSONL || kind == SQLite }

// IsServer reports whether the endpoint kind is a network database.
func IsServer(kind string) bool { return kind == MySQL || kind == Postgres || kind == MSSQL }

// Config is the whole file.
type Config struct {
	Version int      `yaml:"version" json:"version"`
	Source  Endpoint `yaml:"source" json:"source"`
	Output  Endpoint `yaml:"output" json:"output"`
	Options Options  `yaml:"options,omitempty" json:"options"`
	Tables  []Table  `yaml:"tables" json:"tables"`
}

// Endpoint is where data is read from or written to.
type Endpoint struct {
	// Type is csv, json, jsonl, sqlite, mysql, postgres or mssql.
	Type string `yaml:"type" json:"type"`
	// Path is the file for csv, json, jsonl and sqlite endpoints. It may be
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
	// KeyEnv names the environment variable holding the secret key. It
	// defaults to PSEUDONOM_KEY.
	KeyEnv string `yaml:"key_env,omitempty" json:"key_env,omitempty"`
}

// Table is one table (or the single table of a CSV or JSON file).
type Table struct {
	Name string `yaml:"name" json:"name"`
	// DateAnchor lists the columns whose values decide how far this row's
	// dates are shifted. Naming a customer key here makes every table shift
	// that customer's dates by the same amount. By default the row's other
	// pseudonymized columns are used.
	DateAnchor []string `yaml:"date_anchor,omitempty" json:"date_anchor,omitempty"`
	Columns    []Column `yaml:"columns" json:"columns"`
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
	return Parse(b)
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
	if !kinds[c.Source.Type] {
		return fmt.Errorf("config: source.type %q is not one of %s", c.Source.Type, kindList())
	}
	if !kinds[c.Output.Type] {
		return fmt.Errorf("config: output.type %q is not one of %s", c.Output.Type, kindList())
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
#
# Run it with:  pseudonom run -c pseudonom.yaml

`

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
