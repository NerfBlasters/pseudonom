// Package store reads and writes the data pseudonom works on: CSV and JSON
// files, SQLite databases, and MySQL, PostgreSQL and SQL Server servers.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/microsoft/go-mssqldb"
	_ "modernc.org/sqlite"

	"github.com/NerfBlasters/pseudonom/internal/config"
)

// Column describes one column of a table.
type Column struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	MaxLen   int64  `json:"max_len,omitempty"`
	Nullable bool   `json:"nullable"`
}

// Source is a readable collection of tables.
type Source interface {
	Kind() string
	Tables(ctx context.Context) ([]string, error)
	Columns(ctx context.Context, table string) ([]Column, error)
	Sample(ctx context.Context, table string, n int) ([][]any, error)
	// Count returns the number of rows, or -1 when it is not cheaply known.
	Count(ctx context.Context, table string) (int64, error)
	Read(ctx context.Context, table string, fn func(row []any) error) error
	Close() error
}

// Sink receives the sanitized rows of one table at a time.
type Sink interface {
	// Begin starts a table. ddl, when not empty, is the source's own
	// definition of the table followed by its indexes; a sink that creates
	// tables may use it to reproduce the schema exactly.
	Begin(ctx context.Context, table string, cols []Column, ddl []string) error
	Write(row []any) error
	End() error
	Close() error
}

// Conn is a resolved connection. It exists only in memory: the config file
// never contains one, and neither does anything pseudonom writes.
type Conn struct {
	Type     string `json:"type"`
	Path     string `json:"path,omitempty"`
	DSN      string `json:"dsn,omitempty"`
	Host     string `json:"host,omitempty"`
	Port     string `json:"port,omitempty"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	Database string `json:"database,omitempty"`
	Params   string `json:"params,omitempty"`
}

// ConnFromEnv resolves an endpoint's connection from the environment.
func ConnFromEnv(ep config.Endpoint, defPrefix string, getenv func(string) string) (Conn, error) {
	p := ep.EnvPrefix(defPrefix)
	c := Conn{Type: ep.Type, Path: ep.Path}
	if config.IsFile(ep.Type) {
		if v := getenv(p + "_PATH"); v != "" {
			c.Path = v
		}
		if c.Path == "" {
			return c, fmt.Errorf("%s endpoint has no path: set path in the config, or %s_PATH", ep.Type, p)
		}
		return c, nil
	}
	c.DSN = getenv(p + "_DSN")
	c.Host = getenv(p + "_HOST")
	c.Port = getenv(p + "_PORT")
	c.User = getenv(p + "_USER")
	c.Password = getenv(p + "_PASSWORD")
	c.Database = getenv(p + "_DATABASE")
	c.Params = getenv(p + "_PARAMS")
	if c.DSN == "" && c.Host == "" {
		return c, fmt.Errorf("no connection for the %s endpoint: set %s_DSN, or %s_HOST with _PORT, _USER, _PASSWORD and _DATABASE", ep.Type, p, p)
	}
	return c, nil
}

var defaultPorts = map[string]string{config.MySQL: "3306", config.Postgres: "5432", config.MSSQL: "1433"}

// redact removes the password from an error message before it is shown.
func (c Conn) redact(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	secrets := []string{c.Password, url.QueryEscape(c.Password), url.PathEscape(c.Password)}
	if c.DSN != "" {
		secrets = append(secrets, c.DSN)
		if u, perr := url.Parse(c.DSN); perr == nil && u.User != nil {
			if pw, ok := u.User.Password(); ok {
				secrets = append(secrets, pw, url.QueryEscape(pw))
			}
		}
	}
	for _, s := range secrets {
		if len(s) >= 3 {
			msg = strings.ReplaceAll(msg, s, "***")
		}
	}
	return fmt.Errorf("%s", msg)
}

func (c Conn) port() string {
	if c.Port != "" {
		return c.Port
	}
	return defaultPorts[c.Type]
}

// driverDSN returns the database/sql driver name and data source name.
func (c Conn) driverDSN(readOnly bool) (string, string, error) {
	switch c.Type {
	case config.SQLite:
		u := url.URL{Scheme: "file", Opaque: c.Path}
		q := url.Values{}
		if readOnly {
			q.Set("mode", "ro")
		}
		q.Add("_pragma", "busy_timeout(5000)")
		u.RawQuery = q.Encode()
		return "sqlite", u.String(), nil

	case config.Postgres:
		if c.DSN != "" {
			return "pgx", c.DSN, nil
		}
		u := url.URL{Scheme: "postgres", Host: net.JoinHostPort(c.Host, c.port()), Path: "/" + c.Database, RawQuery: c.Params}
		if c.User != "" {
			u.User = url.UserPassword(c.User, c.Password)
		}
		return "pgx", u.String(), nil

	case config.MSSQL:
		if c.DSN != "" {
			return "sqlserver", c.DSN, nil
		}
		q, _ := url.ParseQuery(c.Params)
		if c.Database != "" {
			q.Set("database", c.Database)
		}
		u := url.URL{Scheme: "sqlserver", Host: net.JoinHostPort(c.Host, c.port()), RawQuery: q.Encode()}
		if c.User != "" {
			u.User = url.UserPassword(c.User, c.Password)
		}
		return "sqlserver", u.String(), nil

	case config.MySQL:
		cfg := mysql.NewConfig()
		cfg.Net = "tcp"
		params := c.Params
		if c.DSN != "" {
			if !strings.Contains(c.DSN, "://") {
				return "mysql", c.DSN, nil // already in the driver's own format
			}
			u, err := url.Parse(c.DSN)
			if err != nil {
				return "", "", fmt.Errorf("the MySQL DSN is not a valid URL")
			}
			host, port := u.Hostname(), u.Port()
			if port == "" {
				port = "3306"
			}
			cfg.Addr = net.JoinHostPort(host, port)
			cfg.User = u.User.Username()
			cfg.Passwd, _ = u.User.Password()
			cfg.DBName = strings.TrimPrefix(u.Path, "/")
			params = u.RawQuery
		} else {
			cfg.Addr = net.JoinHostPort(c.Host, c.port())
			cfg.User, cfg.Passwd, cfg.DBName = c.User, c.Password, c.Database
		}
		if q, err := url.ParseQuery(params); err == nil && len(q) > 0 {
			cfg.Params = map[string]string{}
			for k, v := range q {
				if len(v) == 0 {
					continue
				}
				switch k {
				case "tls":
					cfg.TLSConfig = v[0]
				default:
					cfg.Params[k] = v[0]
				}
			}
		}
		return "mysql", cfg.FormatDSN(), nil
	}
	return "", "", fmt.Errorf("%q is not a database type", c.Type)
}

func (c Conn) openDB(ctx context.Context, readOnly bool) (*sql.DB, error) {
	driver, dsn, err := c.driverDSN(readOnly)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, c.redact(err)
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, c.redact(err)
	}
	return db, nil
}

// OpenSource opens a connection for reading.
func OpenSource(ctx context.Context, c Conn) (Source, error) {
	switch c.Type {
	case config.Parquet:
		return openParquet(ctx, c.Path)
	case config.CSV:
		return openCSV(c.Path)
	case config.JSON, config.JSONL:
		return OpenJSON(c.Path)
	case config.SQLite, config.MySQL, config.Postgres, config.MSSQL:
		db, err := c.openDB(ctx, true)
		if err != nil {
			return nil, err
		}
		return &SQLSource{db: db, d: dialects[c.Type], conn: c}, nil
	}
	return nil, fmt.Errorf("%q is not a source type", c.Type)
}
