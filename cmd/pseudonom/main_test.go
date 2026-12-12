package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunReportPaths(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	source := filepath.Join(dir, "in.csv")
	output := filepath.Join(dir, "out.csv")
	alias := filepath.Join(dir, "alias")
	report := filepath.Join(dir, "report.json")
	if err := os.WriteFile(cfg, []byte("version: 1\nsource: {type: csv, env: TEST_INPUT}\noutput: {type: csv, if_exists: replace}\ntables:\n  - name: in\n    columns: [{name: id, pattern: keep}]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("id\n1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_INPUT_PATH", source)
	paths := []string{cfg, source, output}
	if err := os.Link(source, alias); err == nil {
		paths = append(paths, alias)
	}
	for _, path := range paths {
		for _, dry := range []bool{false, true} {
			args := []string{"-q", "-c", cfg, "--output-path", output, "--report", path}
			if dry {
				args = append(args, "--dry-run")
			}
			if err := cmdRun(context.Background(), args); err == nil || !strings.Contains(err.Error(), "report path") {
				t.Fatalf("expected report conflict for %s (dry %v), got %v", path, dry, err)
			}
			if _, err := os.Stat(output); !os.IsNotExist(err) {
				t.Fatal("output created before conflict was rejected")
			}
		}
	}
	if err := cmdRun(context.Background(), []string{"-q", "-c", cfg, "--output-path", output, "--report", report}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(report)
	if err != nil || !strings.Contains(string(data), `"rows": 1`) {
		t.Fatalf("unexpected report: %v", err)
	}
}
