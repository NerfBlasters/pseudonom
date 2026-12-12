package config

import (
	"reflect"
	"strings"
	"testing"
)

func TestRoundTripAndNoSecrets(t *testing.T) {
	c := &Config{Version: 1,
		Source: Endpoint{Type: Postgres}, Output: Endpoint{Type: SQLite, Path: "out.sqlite", IfExists: "replace"},
		Options: Options{OnUnknownColumn: "drop"},
		Tables: []Table{{Name: "users", DateAnchor: []string{"id"}, Columns: []Column{
			{Name: "id", Pattern: "keep"},
			{Name: "email", Pattern: "email", Group: "billing", Options: map[string]string{"preserve_public_domains": "false"}},
		}}}}
	b, err := c.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	back, err := Parse(b)
	if err != nil {
		t.Fatalf("exported config does not parse: %v\n%s", err, b)
	}
	if !reflect.DeepEqual(c, back) {
		t.Errorf("round trip changed the config:\n%+v\n%+v", c, back)
	}
	// The format has nowhere to put a connection.
	for _, field := range []string{"host:", "password:", "user:", "dsn:", "port:"} {
		if strings.Contains(strings.SplitN(string(b), "version:", 2)[1], field) {
			t.Errorf("exported config contains %q", field)
		}
	}
	for _, bad := range []string{"password: hunter2", "host: db.internal", "dsn: postgres://u:p@h/db"} {
		doc := strings.Replace(string(b), "source:\n", "source:\n  "+bad+"\n", 1)
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("a config with %q under source was accepted", bad)
		}
	}
}

func TestValidate(t *testing.T) {
	base := func() *Config {
		return &Config{Version: 1, Source: Endpoint{Type: CSV, Path: "a.csv"}, Output: Endpoint{Type: CSV, Path: "b.csv"},
			Tables: []Table{{Name: "t", Columns: []Column{{Name: "c", Pattern: "keep"}}}}}
	}
	if err := base().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Config){
		"version":          func(c *Config) { c.Version = 2 },
		"source type":      func(c *Config) { c.Source.Type = "oracle" },
		"pattern":          func(c *Config) { c.Tables[0].Columns[0].Pattern = "rot13" },
		"duplicate column": func(c *Config) { c.Tables[0].Columns = append(c.Tables[0].Columns, c.Tables[0].Columns[0]) },
		"no tables":        func(c *Config) { c.Tables = nil },
		"if_exists":        func(c *Config) { c.Output.IfExists = "clobber" },
		"date_anchor":      func(c *Config) { c.Tables[0].DateAnchor = []string{"nope"} },
		"parquet append":   func(c *Config) { c.Output.Type = Parquet; c.Output.IfExists = "append" },
	} {
		c := base()
		mutate(c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: invalid config was accepted", name)
		}
	}
}
