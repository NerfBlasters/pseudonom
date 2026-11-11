//go:build integration

package pipeline

// These tests need real database servers. scripts/integration.sh starts
// throwaway ones in Docker and runs them:
//
//	scripts/integration.sh
//
// Each PSEUDONOM_TEST_* variable is a DSN template with %s where the database
// name goes. A test is skipped when its variable is unset.

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/NerfBlasters/pseudonom/internal/config"
	"github.com/NerfBlasters/pseudonom/internal/data"
	"github.com/NerfBlasters/pseudonom/internal/engine"
	"github.com/NerfBlasters/pseudonom/internal/store"
)

type server struct {
	kind, envVar, adminDB string
	create                func(db string) string
	customers, orders     string
	insert                []string
}

var servers = []server{
	{kind: config.Postgres, envVar: "PSEUDONOM_TEST_POSTGRES", adminDB: "postgres",
		create: func(db string) string { return "CREATE DATABASE " + db },
		customers: `CREATE TABLE customers (id SERIAL PRIMARY KEY, first_name VARCHAR(40) NOT NULL, last_name VARCHAR(40), email VARCHAR(80) UNIQUE,
			zip CHAR(5), city VARCHAR(60), state CHAR(2), created_at TIMESTAMPTZ, dob DATE, balance NUMERIC(10,2), uid UUID, active BOOLEAN, avatar BYTEA)`,
		orders: `CREATE TABLE orders (id INT PRIMARY KEY, customer_email VARCHAR(80), ordered_at TIMESTAMP, total NUMERIC(10,2))`,
		insert: []string{
			`INSERT INTO customers (id, first_name, last_name, email, zip, city, state, created_at, dob, balance, uid, active, avatar) VALUES
			 (1,'Alice','Johnson','ajohnson@northwind.example','62704','Springfield','IL','2021-03-04 10:00:00+00','1984-07-12',1520.75,'3fa85f64-5717-4562-b3fc-2c963f66afa6',true,'\xdeadbeef'),
			 (2,'Bob','Johnson','bob.johnson@northwind.example','02108','Boston','MA','2021-03-09 11:30:00+00','1979-11-30',-42.10,'7c9e6679-7425-40de-944b-e07fc1f90ae7',false,NULL),
			 (3,'Cy','Young',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL)`},
	},
	{kind: config.MySQL, envVar: "PSEUDONOM_TEST_MYSQL", adminDB: "mysql",
		create: func(db string) string { return "CREATE DATABASE " + db + " CHARACTER SET utf8mb4" },
		customers: `CREATE TABLE customers (id INT AUTO_INCREMENT PRIMARY KEY, first_name VARCHAR(40) NOT NULL, last_name VARCHAR(40), email VARCHAR(80) UNIQUE,
			zip CHAR(5), city VARCHAR(60), state CHAR(2), created_at DATETIME, dob DATE, balance DECIMAL(10,2), uid CHAR(36), active TINYINT(1), avatar BLOB)`,
		orders: `CREATE TABLE orders (id INT PRIMARY KEY, customer_email VARCHAR(80), ordered_at DATETIME, total DECIMAL(10,2))`,
		insert: []string{
			`INSERT INTO customers (id, first_name, last_name, email, zip, city, state, created_at, dob, balance, uid, active, avatar) VALUES
			 (1,'Alice','Johnson','ajohnson@northwind.example','62704','Springfield','IL','2021-03-04 10:00:00','1984-07-12',1520.75,'3fa85f64-5717-4562-b3fc-2c963f66afa6',1,x'deadbeef'),
			 (2,'Bob','Johnson','bob.johnson@northwind.example','02108','Boston','MA','2021-03-09 11:30:00','1979-11-30',-42.10,'7c9e6679-7425-40de-944b-e07fc1f90ae7',0,NULL),
			 (3,'Cy','Young',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL)`},
	},
	{kind: config.MSSQL, envVar: "PSEUDONOM_TEST_MSSQL", adminDB: "master",
		create: func(db string) string { return "CREATE DATABASE " + db },
		customers: `CREATE TABLE customers (id INT IDENTITY(1,1) PRIMARY KEY, first_name NVARCHAR(40) NOT NULL, last_name NVARCHAR(40), email NVARCHAR(80),
			zip CHAR(5), city NVARCHAR(60), state CHAR(2), created_at DATETIME2, dob DATE, balance DECIMAL(10,2), uid UNIQUEIDENTIFIER, active BIT, avatar VARBINARY(MAX))`,
		orders: `CREATE TABLE orders (id INT PRIMARY KEY, customer_email NVARCHAR(80), ordered_at DATETIME2, total DECIMAL(10,2))`,
		insert: []string{
			`SET IDENTITY_INSERT customers ON;
			 INSERT INTO customers (id, first_name, last_name, email, zip, city, state, created_at, dob, balance, uid, active, avatar) VALUES
			 (1,N'Alice',N'Johnson','ajohnson@northwind.example','62704','Springfield','IL','2021-03-04 10:00:00','1984-07-12',1520.75,'3fa85f64-5717-4562-b3fc-2c963f66afa6',1,0xdeadbeef),
			 (2,N'Bob',N'Johnson','bob.johnson@northwind.example','02108','Boston','MA','2021-03-09 11:30:00','1979-11-30',-42.10,'7c9e6679-7425-40de-944b-e07fc1f90ae7',0,NULL),
			 (3,N'Cy',N'Young',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL);
			 SET IDENTITY_INSERT customers OFF`},
	},
}

const ordersInsert = `INSERT INTO orders (id, customer_email, ordered_at, total) VALUES
	(10,'ajohnson@northwind.example','2024-01-10 08:00:00',19.99),(11,'bob.johnson@northwind.example','2024-02-01 09:30:00',250.00),(12,'stranger@elsewhere.example','2024-03-01 00:00:00',1.50)`

func open(t *testing.T, kind, dsn string) *sql.DB {
	t.Helper()
	driver := map[string]string{config.Postgres: "pgx", config.MySQL: "mysql", config.MSSQL: "sqlserver"}[kind]
	if kind == config.MySQL {
		// The template is a URL; the driver wants its own format.
		u := strings.TrimPrefix(dsn, "mysql://")
		cred, rest, _ := strings.Cut(u, "@")
		host, db, _ := strings.Cut(rest, "/")
		dsn = cred + "@tcp(" + host + ")/" + db + "?multiStatements=true"
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func exec(t *testing.T, db *sql.DB, q string) {
	t.Helper()
	if _, err := db.Exec(q); err != nil {
		t.Fatalf("%v\n%s", err, q)
	}
}

func TestServers(t *testing.T) {
	for _, s := range servers {
		t.Run(s.kind, func(t *testing.T) {
			tmpl := os.Getenv(s.envVar)
			if tmpl == "" {
				t.Skip(s.envVar + " is not set")
			}
			admin := open(t, s.kind, fmt.Sprintf(tmpl, s.adminDB))
			for _, db := range []string{"psn_src", "psn_out"} {
				admin.Exec("DROP DATABASE IF EXISTS " + db)
				exec(t, admin, s.create(db))
			}
			srcDSN, outDSN := fmt.Sprintf(tmpl, "psn_src"), fmt.Sprintf(tmpl, "psn_out")
			src, out := open(t, s.kind, srcDSN), open(t, s.kind, outDSN)
			for _, db := range []*sql.DB{src, out} {
				exec(t, db, s.customers)
				exec(t, db, s.orders)
			}
			for _, q := range s.insert {
				exec(t, src, q)
			}
			exec(t, src, ordersInsert)

			cfg := &config.Config{Version: 1, Source: config.Endpoint{Type: s.kind}, Output: config.Endpoint{Type: s.kind},
				Tables: []config.Table{
					{Name: "orders", Columns: cols("id", "keep", "customer_email", "email", "ordered_at", "date", "total", "numeric_noise")},
					{Name: "customers", Columns: cols("id", "keep", "first_name", "given_name", "last_name", "family_name", "email", "email",
						"zip", "postal_code", "city", "city", "state", "state", "created_at", "date", "dob", "date_of_birth",
						"balance", "numeric_noise", "uid", "uuid", "active", "keep", "avatar", "keep")},
				}}
			getenv := env(map[string]string{"PSEUDONOM_SOURCE_DSN": srcDSN, "PSEUDONOM_OUTPUT_DSN": outDSN})
			rep, err := Run(context.Background(), cfg, Options{Getenv: getenv})
			if err != nil {
				t.Fatal(err)
			}
			if rep.Tables[0].Rows != 3 || rep.Tables[1].Rows != 3 || rep.Collisions != 0 {
				t.Fatalf("report: %+v", rep)
			}

			var n int
			out.QueryRow(`SELECT COUNT(*) FROM orders o JOIN customers c ON c.email = o.customer_email`).Scan(&n)
			if n != 2 {
				t.Errorf("%d of 2 orders still join to their customer", n)
			}
			var first, last, email, zip, city, state, dob, uid, balance sql.NullString
			var avatar []byte
			var active sql.NullBool
			err = out.QueryRow(`SELECT first_name, last_name, email, zip, city, state, CAST(dob AS CHAR(10)), CAST(uid AS CHAR(36)), CAST(balance AS CHAR(20)), active, avatar FROM customers WHERE id = 1`).
				Scan(&first, &last, &email, &zip, &city, &state, &dob, &uid, &balance, &active, &avatar)
			if err != nil {
				t.Fatal(err)
			}
			if first.String == "Alice" || last.String == "Johnson" || strings.Contains(email.String, "northwind") {
				t.Errorf("not sanitized: %v %v %v", first, last, email)
			}
			if want := strings.ToLower(first.String[:1] + last.String); !strings.HasPrefix(email.String, want+"@") {
				t.Errorf("email %q is not initial+surname of %s %s", email.String, first.String, last.String)
			}
			c := data.USGeo().ByZip[zip.String]
			if state.String != "IL" || c == nil || c.State != "IL" || !strings.EqualFold(c.Name, strings.TrimSpace(city.String)) || city.String == "Springfield" {
				t.Errorf("address not coherent: %q, %q %q", city.String, state.String, zip.String)
			}
			if !strings.HasPrefix(dob.String, "1984-") || dob.String == "1984-07-12" {
				t.Errorf("dob = %q", dob.String)
			}
			if !regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-b[0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(uid.String) || strings.EqualFold(uid.String, "3fa85f64-5717-4562-b3fc-2c963f66afa6") {
				t.Errorf("uid = %q", uid.String)
			}
			if !regexp.MustCompile(`^\d{4}\.\d{2}$`).MatchString(strings.TrimSpace(balance.String)) || strings.TrimSpace(balance.String) == "1520.75" {
				t.Errorf("balance = %q", balance.String)
			}
			if !active.Bool || string(avatar) != "\xde\xad\xbe\xef" {
				t.Errorf("kept columns changed: active %v avatar %x", active, avatar)
			}
			out.QueryRow(`SELECT COUNT(*) FROM customers WHERE id = 3 AND email IS NULL AND zip IS NULL AND dob IS NULL AND uid IS NULL AND created_at IS NULL`).Scan(&n)
			if n != 1 {
				t.Errorf("NULLs did not stay NULL")
			}

			// The output now has rows: refuse, then replace, then append.
			if _, err := Run(context.Background(), cfg, Options{Getenv: getenv}); err == nil || !strings.Contains(err.Error(), "already holds") {
				t.Errorf("second run: %v", err)
			}
			cfg.Output.IfExists = "replace"
			if _, err := Run(context.Background(), cfg, Options{Getenv: getenv}); err != nil {
				t.Errorf("replace: %v", err)
			}
			out.QueryRow(`SELECT COUNT(*) FROM customers`).Scan(&n)
			if n != 3 {
				t.Errorf("after replace: %d rows", n)
			}

			// The inspector the UI and `scan` use works against the server.
			srcConn, _ := store.ConnFromEnv(cfg.Source, "PSEUDONOM_SOURCE", getenv)
			s2, err := store.OpenSource(context.Background(), srcConn)
			if err != nil {
				t.Fatal(err)
			}
			defer s2.Close()
			tables, err := s2.Tables(context.Background())
			if err != nil || strings.Join(tables, ",") != "customers,orders" {
				t.Errorf("tables = %v, %v", tables, err)
			}
			infos, err := Inspect(context.Background(), s2, "customers")
			if err != nil || len(infos) != 13 || infos[3].Suggestion.Pattern != "email" || infos[0].Type == "" {
				t.Errorf("inspect: %v %+v", err, infos)
			}
			_, before, after, err := Preview(context.Background(), s2, cfg.Tables[1], engine.New([]byte(key)), 2)
			if err != nil || len(before) != 2 || before[0][1] != "Alice" || after[0][1] != first.String {
				t.Errorf("preview: %v %v %v", err, before, after)
			}

			// A wrong password must not surface in the error.
			bad := env(map[string]string{"PSEUDONOM_SOURCE_HOST": "127.0.0.1", "PSEUDONOM_SOURCE_PORT": portOf(tmpl),
				"PSEUDONOM_SOURCE_USER": "nobody", "PSEUDONOM_SOURCE_PASSWORD": "wrong-Passw0rd-xyz", "PSEUDONOM_SOURCE_DATABASE": "psn_src",
				"PSEUDONOM_SOURCE_PARAMS": map[string]string{config.Postgres: "sslmode=disable", config.MSSQL: "encrypt=disable"}[s.kind],
				"PSEUDONOM_OUTPUT_DSN":    outDSN})
			_, err = Run(context.Background(), cfg, Options{Getenv: bad})
			if err == nil || strings.Contains(err.Error(), "wrong-Passw0rd-xyz") {
				t.Errorf("bad credentials: %v", err)
			}
			// In place: sanitize the source clone itself, schema untouched.
			t.Run("in place", func(t *testing.T) {
				ip := &config.Config{Version: 1, Mode: config.InPlace, Target: config.Endpoint{Type: s.kind},
					Tables: []config.Table{cfg.Tables[0], cfg.Tables[1]}}
				tenv := env(map[string]string{"PSEUDONOM_TARGET_DSN": srcDSN})
				if _, err := Run(context.Background(), ip, Options{Getenv: tenv}); err == nil || !strings.Contains(err.Error(), "--confirm-database psn_src") {
					t.Fatalf("unconfirmed: %v", err)
				}
				if _, err := Run(context.Background(), ip, Options{Getenv: tenv, ConfirmDatabase: "psn_out"}); err == nil || !strings.Contains(err.Error(), "refusing") {
					t.Fatalf("wrong database confirmed: %v", err)
				}
				var still int
				src.QueryRow(`SELECT COUNT(*) FROM customers WHERE first_name = 'Alice'`).Scan(&still)
				if still != 1 {
					t.Fatal("a refused run modified the database")
				}
				rep, err := Run(context.Background(), ip, Options{Getenv: tenv, ConfirmDatabase: "psn_src"})
				if err != nil {
					t.Fatal(err)
				}
				if rep.Database != "psn_src" || rep.Tables[0].Updated != 3 || rep.Tables[1].Updated != 3 {
					t.Errorf("report: %+v", rep.Tables)
				}
				// Same key, so the clone now holds exactly what the copy did.
				var f2, l2, e2, z2, c2, d2, u2 sql.NullString
				var av []byte
				src.QueryRow(`SELECT first_name, last_name, email, zip, city, CAST(dob AS CHAR(10)), CAST(uid AS CHAR(36)), avatar FROM customers WHERE id = 1`).
					Scan(&f2, &l2, &e2, &z2, &c2, &d2, &u2, &av)
				if f2 != first || l2 != last || e2 != email || z2 != zip || c2 != city || d2 != dob || !strings.EqualFold(u2.String, uid.String) || string(av) != "\xde\xad\xbe\xef" {
					t.Errorf("in place differs from copy: %v %v %v %v %v %v %v", f2, l2, e2, z2, c2, d2, u2)
				}
				var joined, nulls, leaked int
				src.QueryRow(`SELECT COUNT(*) FROM orders o JOIN customers c ON c.email = o.customer_email`).Scan(&joined)
				src.QueryRow(`SELECT COUNT(*) FROM customers WHERE id = 3 AND email IS NULL AND dob IS NULL AND uid IS NULL AND created_at IS NULL`).Scan(&nulls)
				src.QueryRow(`SELECT COUNT(*) FROM customers WHERE email LIKE '%northwind%' OR last_name = 'Johnson' OR city = 'Springfield'`).Scan(&leaked)
				if joined != 2 || nulls != 1 || leaked != 0 {
					t.Errorf("joined %d, nulls kept %d, leaked %d", joined, nulls, leaked)
				}
				if _, err := Run(context.Background(), ip, Options{Getenv: tenv, ConfirmDatabase: "psn_src"}); err == nil || !strings.Contains(err.Error(), "already been sanitized") {
					t.Errorf("second run: %v", err)
				}
			})

			// Keys that are personal data, with enforced foreign keys
			// pointing at them, one of them cascading.
			t.Run("in place keys", func(t *testing.T) {
				admin.Exec("DROP DATABASE IF EXISTS psn_keys")
				exec(t, admin, s.create("psn_keys"))
				dsn := fmt.Sprintf(tmpl, "psn_keys")
				db := open(t, s.kind, dsn)
				for _, q := range []string{
					`CREATE TABLE accounts (username VARCHAR(20) NOT NULL PRIMARY KEY, first_name VARCHAR(40), last_name VARCHAR(40), member_no CHAR(3) NOT NULL UNIQUE)`,
					`CREATE TABLE sessions (id INT NOT NULL PRIMARY KEY, username VARCHAR(20), CONSTRAINT fk_sess FOREIGN KEY (username) REFERENCES accounts(username) ON UPDATE CASCADE)`,
					`CREATE TABLE profiles (username VARCHAR(20) NOT NULL PRIMARY KEY, bio VARCHAR(20), CONSTRAINT fk_prof FOREIGN KEY (username) REFERENCES accounts(username))`,
					`CREATE TABLE cards (member_no CHAR(3) NOT NULL, slot INT NOT NULL, PRIMARY KEY (member_no, slot), CONSTRAINT fk_card FOREIGN KEY (member_no) REFERENCES accounts(member_no))`,
				} {
					exec(t, db, q)
				}
				// Every member number from 000 to 999 is in use, so each
				// replacement is another row's current value.
				const n = 1000
				for lo := 0; lo < n; lo += 250 {
					var a, se, pr, ca []string
					for i := lo; i < lo+250; i++ {
						u := fmt.Sprintf("user%04d", i)
						if i == 0 {
							u = "ajohnson"
						}
						a = append(a, fmt.Sprintf("('%s','Alice','Johnson','%03d')", u, i))
						se = append(se, fmt.Sprintf("(%d,'%s')", i, u))
						pr = append(pr, fmt.Sprintf("('%s','bio')", u))
						ca = append(ca, fmt.Sprintf("('%03d',1),('%03d',2)", i, i))
					}
					exec(t, db, "INSERT INTO accounts VALUES "+strings.Join(a, ","))
					exec(t, db, "INSERT INTO sessions VALUES "+strings.Join(se, ","))
					exec(t, db, "INSERT INTO profiles VALUES "+strings.Join(pr, ","))
					exec(t, db, "INSERT INTO cards VALUES "+strings.Join(ca, ","))
				}
				exec(t, db, "INSERT INTO sessions VALUES (5000, NULL)")
				ip := &config.Config{Version: 1, Mode: config.InPlace, Target: config.Endpoint{Type: s.kind},
					Tables: []config.Table{
						{Name: "sessions", Columns: cols("id", "keep", "username", "username")},
						{Name: "cards", Columns: cols("member_no", "scramble", "slot", "keep")},
						{Name: "accounts", Columns: cols("username", "username", "first_name", "given_name", "last_name", "family_name", "member_no", "scramble")},
						{Name: "profiles", Columns: cols("username", "username", "bio", "keep")},
					}}
				tenv := env(map[string]string{"PSEUDONOM_TARGET_DSN": dsn})

				bad := *ip
				bad.Tables = append([]config.Table(nil), ip.Tables...)
				bad.Tables[0] = config.Table{Name: "sessions", Columns: cols("id", "keep", "username", "keep")}
				if _, err := Run(context.Background(), &bad, Options{Getenv: tenv, ConfirmDatabase: "psn_keys"}); err == nil || !strings.Contains(err.Error(), "sessions.username references accounts.username") {
					t.Fatalf("one-sided foreign key: %v", err)
				}

				rep, err := Run(context.Background(), ip, Options{Getenv: tenv, ConfirmDatabase: "psn_keys"})
				if err != nil {
					t.Fatal(err)
				}
				if rep.ForeignKeys != 3 {
					t.Errorf("verified %d foreign keys, want 3", rep.ForeignKeys)
				}
				count := func(q string) (c int) {
					if err := db.QueryRow(q).Scan(&c); err != nil {
						t.Fatalf("%v\n%s", err, q)
					}
					return
				}
				for what, got := range map[string]int{
					"distinct usernames":      count(`SELECT COUNT(DISTINCT username) FROM accounts`),
					"distinct member numbers": count(`SELECT COUNT(DISTINCT member_no) FROM accounts`),
					"sessions joined":         count(`SELECT COUNT(*) FROM sessions s JOIN accounts a ON a.username = s.username`),
					"profiles joined":         count(`SELECT COUNT(*) FROM profiles p JOIN accounts a ON a.username = p.username`),
					"cards joined (2 each)":   count(`SELECT COUNT(*) FROM cards c JOIN accounts a ON a.member_no = c.member_no`) / 2,
					"numeric member numbers":  count(`SELECT COUNT(*) FROM accounts WHERE member_no NOT LIKE '%[^0-9]%' AND member_no NOT LIKE '%~%' AND member_no NOT LIKE '%^%'`),
				} {
					if got != n {
						t.Errorf("%s: %d, want %d", what, got, n)
					}
				}
				if count(`SELECT COUNT(*) FROM accounts WHERE first_name = 'Alice' OR last_name = 'Johnson' OR username = 'ajohnson'`) != 0 {
					t.Errorf("original names or the name-derived key survived")
				}
				if count(`SELECT COUNT(*) FROM sessions WHERE username IS NULL`) != 1 {
					t.Errorf("the NULL foreign key did not stay NULL")
				}
				var user, first, last string
				db.QueryRow(`SELECT a.username, a.first_name, a.last_name FROM accounts a JOIN sessions s ON s.username = a.username WHERE s.id = 0`).Scan(&user, &first, &last)
				if want := strings.ToLower(first[:1] + last); user != want {
					t.Errorf("the name-derived key became %q, want %q", user, want)
				}
				// The constraints are back and enforced.
				for _, q := range []string{
					`INSERT INTO sessions VALUES (9001, 'nobody-here')`,
					`INSERT INTO profiles VALUES ('nobody-here', 'x')`,
					`INSERT INTO cards VALUES ('@@@', 1)`,
				} {
					if _, err := db.Exec(q); err == nil {
						t.Errorf("a foreign key is no longer enforced: %s", q)
					}
				}
				if s.kind == config.MSSQL && count(`SELECT COUNT(*) FROM sys.foreign_keys WHERE is_disabled = 1 OR is_not_trusted = 1`) != 0 {
					t.Errorf("a foreign key was left disabled or untrusted")
				}
			})
			// A replacement too long for its column must stop the run, on
			// every write path. Cutting it short to fit would be silent
			// data loss, and could make two values the same.
			t.Run("too long", func(t *testing.T) {
				for _, db := range []string{"psn_long", "psn_long_out"} {
					admin.Exec("DROP DATABASE IF EXISTS " + db)
					exec(t, admin, s.create(db))
				}
				dsn, outDSN := fmt.Sprintf(tmpl, "psn_long"), fmt.Sprintf(tmpl, "psn_long_out")
				db, out := open(t, s.kind, dsn), open(t, s.kind, outDSN)
				defer db.Close()
				defer out.Close()
				for _, d := range []*sql.DB{db, out} {
					exec(t, d, "CREATE TABLE codes (id INT NOT NULL PRIMARY KEY, code VARCHAR(4))")
				}
				exec(t, db, "INSERT INTO codes VALUES (1, 'ab'), (2, 'cd')")
				cols := []config.Column{{Name: "id", Pattern: "keep"}, {Name: "code", Pattern: "fixed", Options: map[string]string{"value": "REDACTED"}}}
				check := func(d *sql.DB, want int) {
					t.Helper()
					var n, cut int
					d.QueryRow(`SELECT COUNT(*) FROM codes`).Scan(&n)
					d.QueryRow(`SELECT COUNT(*) FROM codes WHERE code = 'REDA'`).Scan(&cut)
					if n != want || cut != 0 {
						t.Errorf("%d rows (want %d), %d of them cut short to REDA", n, want, cut)
					}
				}
				cp := &config.Config{Version: 1, Source: config.Endpoint{Type: s.kind}, Output: config.Endpoint{Type: s.kind},
					Tables: []config.Table{{Name: "codes", Columns: cols}}}
				if _, err := Run(context.Background(), cp, Options{Key: []byte(key), Getenv: env(map[string]string{"PSEUDONOM_SOURCE_DSN": dsn, "PSEUDONOM_OUTPUT_DSN": outDSN})}); err == nil {
					t.Error("copy: an over-long value was written without complaint")
				}
				check(out, 0)
				ip := &config.Config{Version: 1, Mode: config.InPlace, Target: config.Endpoint{Type: s.kind}, Tables: []config.Table{{Name: "codes", Columns: cols}}}
				if _, err := Run(context.Background(), ip, Options{Key: []byte(key), Getenv: env(map[string]string{"PSEUDONOM_TARGET_DSN": dsn}), ConfirmDatabase: "psn_long"}); err == nil {
					t.Error("in place: an over-long value was written without complaint")
				}
				check(db, 2)
				// One that fits goes through the same paths untouched.
				cols[1].Options = map[string]string{"value": "abcd"}
				if _, err := Run(context.Background(), ip, Options{Key: []byte(key), Getenv: env(map[string]string{"PSEUDONOM_TARGET_DSN": dsn}), ConfirmDatabase: "psn_long", Force: true}); err != nil {
					t.Fatal(err)
				}
				var fit int
				db.QueryRow(`SELECT COUNT(*) FROM codes WHERE code = 'abcd'`).Scan(&fit)
				if fit != 2 {
					t.Errorf("%d rows hold the value that fits, want 2", fit)
				}
			})
		})
	}
}

func portOf(tmpl string) string {
	m := regexp.MustCompile(`:(\d+)[/?]`).FindStringSubmatch(tmpl)
	if m == nil {
		return ""
	}
	return m[1]
}
