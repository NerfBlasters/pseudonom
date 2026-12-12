//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/NerfBlasters/pseudonom/internal/config"
)

func TestServersCrossFormat(t *testing.T) {
	for _, s := range servers {
		t.Run(s.kind, func(t *testing.T) {
			tmpl := os.Getenv(s.envVar)
			if tmpl == "" {
				t.Skip(s.envVar + " is not set")
			}
			admin := open(t, s.kind, fmt.Sprintf(tmpl, s.adminDB))
			database := fmt.Sprintf("psn_cross_%d", time.Now().UnixNano())
			exec(t, admin, s.create(database))
			t.Cleanup(func() { exec(t, admin, "DROP DATABASE "+database) })
			dsn := fmt.Sprintf(tmpl, database)
			db := open(t, s.kind, dsn)
			for _, name := range []string{"seed", "roundtrip", "from_json"} {
				exec(t, db, "CREATE TABLE "+name+" (id INTEGER PRIMARY KEY, email VARCHAR(100), amount DECIMAL(24,4))")
			}
			const amount = "12345678901234567890.0123"
			exec(t, db, "INSERT INTO seed (id,email,amount) VALUES (1,'fixture@example.test',"+amount+")")
			opts := Options{Getenv: env(map[string]string{"PSEUDONOM_SOURCE_DSN": dsn, "PSEUDONOM_OUTPUT_DSN": dsn}), Key: []byte("cross-format-integration")}
			convert := func(src, dst config.Endpoint, table, pattern string) {
				t.Helper()
				cfg := &config.Config{Version: config.Version, Source: src, Output: dst, Tables: []config.Table{{Name: table, Columns: cols("id", "keep", "email", pattern, "amount", "keep")}}}
				rep, err := Run(context.Background(), cfg, opts)
				if err != nil {
					t.Fatal(err)
				}
				if len(rep.Tables) != 1 || rep.Tables[0].Rows != 1 {
					t.Fatal("wrong row count")
				}
			}
			dir := t.TempDir()
			serverEndpoint := config.Endpoint{Type: s.kind}
			parquetEndpoint := config.Endpoint{Type: "parquet", Path: filepath.Join(dir, "roundtrip.parquet")}
			convert(serverEndpoint, parquetEndpoint, "seed", "email")
			convert(parquetEndpoint, serverEndpoint, "roundtrip", "keep")
			jp := filepath.Join(dir, "from_json.json")
			write(t, jp, `[{"id":1,"email":"fixture@example.test","amount":12345678901234567890.0123}]`)
			convert(config.Endpoint{Type: "json", Path: jp}, serverEndpoint, "from_json", "email")
			for _, name := range []string{"roundtrip", "from_json"} {
				var matches int
				// The comparison is performed as a database decimal, never through a float.
				if err := db.QueryRow("SELECT COUNT(*) FROM " + name + " WHERE id=1 AND email <> 'fixture@example.test' AND amount=" + amount).Scan(&matches); err != nil || matches != 1 {
					t.Fatal("typed cross-format round trip failed", err)
				}
			}
		})
	}
}
