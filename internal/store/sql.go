package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	mssql "github.com/microsoft/go-mssqldb"
	"modernc.org/sqlite"

	"github.com/NerfBlasters/pseudonom/internal/config"
)

type dialect struct {
	kind        string
	quote       func(string) string
	placeholder func(n int) string
	tables      string
	defSchema   string
	maxParams   int
	// selectExpr wraps a column in the SELECT list.
	selectExpr func(quoted string) string
}

func dq(s string) string    { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func bt(s string) string    { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }
func br(s string) string    { return "[" + strings.ReplaceAll(s, "]", "]]") + "]" }
func qmark(int) string      { return "?" }
func plain(q string) string { return q }
func dollar(n int) string   { return fmt.Sprintf("$%d", n) }
func atParam(n int) string  { return fmt.Sprintf("@p%d", n) }
func noAffinity(q string) string {
	// Unary plus strips the declared type, which stops the SQLite driver
	// from re-parsing DATE/DATETIME text into a timestamp and so losing the
	// column's original date format.
	return "+" + q + " AS " + q
}

var dialects = map[string]dialect{
	config.SQLite: {kind: config.SQLite, quote: dq, placeholder: qmark, maxParams: 30000, selectExpr: noAffinity,
		tables: `SELECT '' AS s, name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`},
	config.MySQL: {kind: config.MySQL, quote: bt, placeholder: qmark, maxParams: 60000, selectExpr: plain,
		tables: `SELECT '' AS s, table_name FROM information_schema.tables WHERE table_schema = DATABASE() AND table_type = 'BASE TABLE' ORDER BY table_name`},
	config.Postgres: {kind: config.Postgres, quote: dq, placeholder: dollar, defSchema: "public", maxParams: 60000, selectExpr: plain,
		tables: `SELECT table_schema, table_name FROM information_schema.tables WHERE table_type = 'BASE TABLE' AND table_schema NOT IN ('pg_catalog', 'information_schema') ORDER BY 1, 2`},
	config.MSSQL: {kind: config.MSSQL, quote: br, placeholder: atParam, defSchema: "dbo", maxParams: 2000, selectExpr: plain,
		tables: `SELECT TABLE_SCHEMA, TABLE_NAME FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_TYPE = 'BASE TABLE' ORDER BY 1, 2`},
}

// table quotes a possibly schema-qualified table name.
func (d dialect) table(name string) string {
	if d.defSchema != "" {
		if schema, tbl, ok := strings.Cut(name, "."); ok {
			return d.quote(schema) + "." + d.quote(tbl)
		}
	}
	return d.quote(name)
}

// SQLSource reads from a database/sql connection.
type SQLSource struct {
	db   *sql.DB
	d    dialect
	conn Conn
}

func (s *SQLSource) Kind() string { return s.d.kind }
func (s *SQLSource) Close() error { return s.db.Close() }

func (s *SQLSource) Tables(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, s.d.tables)
	if err != nil {
		return nil, s.conn.redact(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var schema, name string
		if err := rows.Scan(&schema, &name); err != nil {
			return nil, err
		}
		if schema != "" && schema != s.d.defSchema {
			name = schema + "." + name
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func columnsOf(rows *sql.Rows) ([]Column, error) {
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}
	cols := make([]Column, len(types))
	for i, t := range types {
		cols[i] = Column{Name: t.Name(), Type: t.DatabaseTypeName()}
		// An exact numeric keeps its precision and scale, so an output
		// that declares types (Parquet) can hold every value exactly.
		if up := strings.ToUpper(cols[i].Type); (strings.Contains(up, "DEC") || strings.Contains(up, "NUMERIC")) && !strings.Contains(up, "(") {
			if p, sc, ok := t.DecimalSize(); ok && p > 0 && p <= 76 && sc >= 0 && sc <= p {
				cols[i].Type += fmt.Sprintf("(%d,%d)", p, sc)
			}
		}
		if n, ok := t.Length(); ok && n > 0 && n < 1<<30 {
			cols[i].MaxLen = n
		}
		if nullable, ok := t.Nullable(); ok {
			cols[i].Nullable = nullable
		} else {
			cols[i].Nullable = true
		}
	}
	return cols, nil
}

func (s *SQLSource) Columns(ctx context.Context, table string) ([]Column, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT * FROM "+s.d.table(table)+" WHERE 1 = 0")
	if err != nil {
		return nil, s.conn.redact(err)
	}
	defer rows.Close()
	return columnsOf(rows)
}

func (s *SQLSource) Count(ctx context.Context, table string) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+s.d.table(table)).Scan(&n)
	return n, s.conn.redact(err)
}

func isBinaryType(t string) bool {
	t = strings.ToUpper(t)
	return strings.Contains(t, "BLOB") || strings.Contains(t, "BINARY") || t == "BYTEA" || t == "IMAGE"
}

func (s *SQLSource) query(ctx context.Context, table string, limit int, fn func([]any) error) error {
	cols, err := s.Columns(ctx, table)
	if err != nil {
		return err
	}
	list := make([]string, len(cols))
	for i, c := range cols {
		list[i] = s.d.selectExpr(s.d.quote(c.Name))
	}
	q := "SELECT " + strings.Join(list, ", ") + " FROM " + s.d.table(table)
	if limit > 0 {
		if s.d.kind == config.MSSQL {
			q = fmt.Sprintf("SELECT TOP %d %s FROM %s", limit, strings.Join(list, ", "), s.d.table(table))
		} else {
			q += fmt.Sprintf(" LIMIT %d", limit)
		}
	}
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return s.conn.redact(err)
	}
	defer rows.Close()
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		row := normalize(cols, vals)
		if err := fn(row); err != nil {
			return err
		}
	}
	return rows.Err()
}

// normalize copies a scanned row, turning driver byte slices into strings
// where the column holds text.
func normalize(cols []Column, vals []any) []any {
	row := make([]any, len(vals))
	for i, v := range vals {
		if b, ok := v.([]byte); ok {
			switch {
			case strings.EqualFold(cols[i].Type, "UNIQUEIDENTIFIER") && len(b) == 16:
				var u mssql.UniqueIdentifier
				if u.Scan(b) == nil {
					v = u.String()
				}
			case !isBinaryType(cols[i].Type) && utf8.Valid(b):
				v = string(b)
			default:
				v = append([]byte(nil), b...)
			}
		}
		row[i] = v
	}
	return row
}

func (s *SQLSource) Sample(ctx context.Context, table string, n int) ([][]any, error) {
	var out [][]any
	err := s.query(ctx, table, n, func(r []any) error { out = append(out, r); return nil })
	return out, err
}

func (s *SQLSource) Read(ctx context.Context, table string, fn func([]any) error) error {
	return s.query(ctx, table, 0, fn)
}

// DDL returns the CREATE statements for a table and its indexes. Only SQLite
// can supply them; other databases return nothing.
func (s *SQLSource) DDL(ctx context.Context, table string) []string {
	if s.d.kind != config.SQLite {
		return nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT sql FROM sqlite_master WHERE tbl_name = ? AND sql IS NOT NULL AND type IN ('table', 'index') ORDER BY type = 'table' DESC, name`, table)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var q string
		if rows.Scan(&q) == nil {
			out = append(out, q)
		}
	}
	return out
}

// SQLSink writes rows into database tables.
type SQLSink struct {
	db       *sql.DB
	conn     *sql.Conn
	d        dialect
	c        Conn
	ifExists string

	ctx     context.Context
	tx      *sql.Tx
	table   string
	cols    []Column
	indexes []string
	perStmt int
	// numeric marks SQLite columns whose affinity turns text that looks
	// like a number into an INTEGER or REAL.
	numeric []bool
	// jsonDecls, on SQL Server, holds each column's declared type when rows
	// can be sent as one JSON parameter; see mssql_json.go.
	jsonDecls []string
	buf       []any
	rows      int
	pending   int
}

// OpenSQLSink opens a database for writing.
func OpenSQLSink(ctx context.Context, c Conn, ifExists string) (*SQLSink, error) {
	db, err := c.openDB(ctx, false)
	if err != nil {
		return nil, err
	}
	// One connection for the whole run: session settings such as SQL
	// Server's IDENTITY_INSERT must apply to the statements that follow.
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, c.redact(err)
	}
	return &SQLSink{db: db, conn: conn, d: dialects[c.Type], c: c, ifExists: ifExists}, nil
}

var precisionOf = regexp.MustCompile(`\(\s*(\d+)`)

func sqliteType(t string) string {
	t = strings.ToUpper(t)
	switch {
	case strings.Contains(t, "INT") || t == "BIT" || t == "BOOL" || t == "BOOLEAN" || t == "YEAR":
		return "INTEGER"
	case strings.Contains(t, "FLOAT") || strings.Contains(t, "DOUBLE") || strings.Contains(t, "REAL"):
		return "REAL"
	case strings.Contains(t, "DEC") || strings.Contains(t, "NUMERIC") || strings.Contains(t, "MONEY"):
		// SQLite turns a number with more than 15 significant digits into
		// a float; only a TEXT column keeps it exactly.
		if m := precisionOf.FindStringSubmatch(t); m != nil {
			if p, _ := strconv.Atoi(m[1]); p > 15 {
				return "TEXT"
			}
		}
		return "NUMERIC"
	case isBinaryType(t):
		return "BLOB"
	}
	return "TEXT"
}

func (s *SQLSink) exists(table string) bool {
	rows, err := s.conn.QueryContext(s.ctx, "SELECT 1 FROM "+s.d.table(table)+" WHERE 1 = 0")
	if err != nil {
		return false
	}
	rows.Close()
	return true
}

func (s *SQLSink) Begin(ctx context.Context, table string, cols []Column, ddl []string) (err error) {
	s.ctx, s.table, s.cols, s.indexes, s.rows = ctx, table, cols, nil, 0
	name := s.d.table(table)
	if !s.exists(table) {
		if s.d.kind != config.SQLite {
			return fmt.Errorf("table %s does not exist in the output database: create the schema there first (for example with your migrations), then run again", table)
		}
		create := ""
		if len(ddl) > 0 {
			create, s.indexes = ddl[0], ddl[1:]
		} else {
			defs := make([]string, len(cols))
			for i, c := range cols {
				defs[i] = s.d.quote(c.Name) + " " + sqliteType(c.Type)
			}
			create = "CREATE TABLE " + name + " (" + strings.Join(defs, ", ") + ")"
		}
		if _, err := s.conn.ExecContext(ctx, create); err != nil {
			return fmt.Errorf("creating table %s: %w", table, s.c.redact(err))
		}
	} else {
		var n int64
		if err := s.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+name).Scan(&n); err != nil {
			return s.c.redact(err)
		}
		switch {
		case n == 0 || s.ifExists == "append":
		case s.ifExists == "replace":
			if _, err := s.conn.ExecContext(ctx, "DELETE FROM "+name); err != nil {
				return fmt.Errorf("emptying table %s: %w", table, s.c.redact(err))
			}
		default:
			return fmt.Errorf("output table %s already holds %d rows: set output.if_exists to replace or append to write into it", table, n)
		}
	}
	s.numeric = nil
	if s.d.kind == config.SQLite {
		if s.numeric, err = s.sqliteNumeric(ctx, table); err != nil {
			return err
		}
	}
	if s.d.kind == config.MSSQL {
		// Lets explicit values be written into identity columns; it fails
		// harmlessly on tables that have none.
		s.conn.ExecContext(ctx, "SET IDENTITY_INSERT "+name+" ON")
	}
	s.perStmt = s.paramRows()
	s.jsonDecls = nil
	if s.d.kind == config.MSSQL {
		if byName, err := mssqlDecls(ctx, s.conn, name); err == nil {
			decls := make([]string, len(cols))
			ok := true
			for i, c := range cols {
				if decls[i] = wideDecl(byName[c.Name]); decls[i] == "" {
					ok = false
				}
			}
			if ok {
				s.jsonDecls, s.perStmt = decls, 1000
			}
		}
	}
	s.buf = s.buf[:0]
	s.pending = 0
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return s.c.redact(err)
	}
	s.tx = tx
	return nil
}

// paramRows is how many rows fit in one parameterized INSERT.
func (s *SQLSink) paramRows() int {
	n := s.d.maxParams / len(s.cols)
	if n > 500 {
		n = 500
	}
	if n < 1 {
		n = 1
	}
	return n
}

func (s *SQLSink) flush() error {
	if len(s.buf) == 0 {
		return nil
	}
	if s.jsonDecls != nil {
		if s.insertJSON() == nil {
			s.buf = s.buf[:0]
			return nil
		}
		// Not for this table after all: carry on with parameters. A failed
		// statement leaves the transaction usable on SQL Server.
		s.jsonDecls = nil
		s.perStmt = s.paramRows()
	}
	all := s.buf
	step := s.paramRows() * len(s.cols)
	for len(all) > 0 {
		s.buf = all[:min(step, len(all))]
		all = all[len(s.buf):]
		if err := s.insertParams(); err != nil {
			return err
		}
	}
	s.buf = s.buf[:0]
	return nil
}

// insertJSON writes the buffered rows as one JSON parameter.
func (s *SQLSink) insertJSON() error {
	doc, err := jsonRows(s.buf, len(s.cols), s.jsonDecls)
	if err != nil {
		return err
	}
	names, aliases := make([]string, len(s.cols)), make([]string, len(s.cols))
	for i, c := range s.cols {
		names[i], aliases[i] = s.d.quote(c.Name), fmt.Sprintf("c%d", i)
	}
	_, err = s.tx.ExecContext(s.ctx, "INSERT INTO "+s.d.table(s.table)+" ("+strings.Join(names, ", ")+") SELECT "+
		strings.Join(aliases, ", ")+" FROM "+openJSON(aliases, s.jsonDecls), doc)
	return err
}

// insertParams writes the buffered rows as one parameterized statement.
func (s *SQLSink) insertParams() error {
	n := len(s.buf) / len(s.cols)
	var b strings.Builder
	b.WriteString("INSERT INTO " + s.d.table(s.table) + " (")
	for i, c := range s.cols {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(s.d.quote(c.Name))
	}
	b.WriteString(") VALUES ")
	p := 1
	for r := 0; r < n; r++ {
		if r > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('(')
		for i := range s.cols {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(s.d.placeholder(p))
			p++
		}
		b.WriteByte(')')
	}
	if _, err := s.tx.ExecContext(s.ctx, b.String(), s.buf...); err != nil {
		return refused(s.table, s.c.redact(err))
	}
	return nil
}

// refused reports that the database rejected rows it was given. The
// database's own message is withheld: servers quote the value they refused
// ("invalid input syntax for type uuid", "The duplicate key value is (...)",
// "Truncated value: '...'"), a trigger can say anything, and a value must
// never reach a log. The error code and the names of the constraint, table
// and column, which are schema rather than data, are kept.
func refused(table string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var detail []string
	var pe *pgconn.PgError
	var me *mysql.MySQLError
	var se mssql.Error
	var le *sqlite.Error
	var ne net.Error
	switch {
	case errors.As(err, &pe):
		detail = append(detail, "SQLSTATE "+pe.Code)
		for _, kv := range [][2]string{{"constraint", pe.ConstraintName}, {"table", pe.TableName}, {"column", pe.ColumnName}} {
			if kv[1] != "" {
				detail = append(detail, kv[0]+" "+kv[1])
			}
		}
	case errors.As(err, &me):
		detail = append(detail, fmt.Sprintf("MySQL error %d", me.Number))
	case errors.As(err, &se):
		detail = append(detail, fmt.Sprintf("SQL Server error %d", se.Number))
	case errors.As(err, &le):
		detail = append(detail, fmt.Sprintf("SQLite error %d", le.Code()))
	case errors.As(err, &ne):
		return fmt.Errorf("writing to %s: the connection failed: %w", table, err)
	}
	msg := "writing to " + table + ": the database refused the rows"
	if len(detail) > 0 {
		msg += " (" + strings.Join(detail, ", ") + ")"
	}
	return errors.New(msg + "; its own message is not shown because it can quote the values")
}

// sqliteNumeric reports, for each output column, whether its declared type
// gives it INTEGER, REAL or NUMERIC affinity (SQLite's rules, section 3.1 of
// "Datatypes In SQLite").
func (s *SQLSink) sqliteNumeric(ctx context.Context, table string) ([]bool, error) {
	rows, err := s.conn.QueryContext(ctx, "SELECT name, type FROM pragma_table_info(?)", table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	decl := map[string]string{}
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			return nil, err
		}
		// SQLite matches identifiers without regard to ASCII case.
		decl[strings.ToLower(name)] = strings.ToUpper(typ)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]bool, len(s.cols))
	for i, c := range s.cols {
		t := decl[strings.ToLower(c.Name)]
		out[i] = !(strings.Contains(t, "CHAR") || strings.Contains(t, "CLOB") || strings.Contains(t, "TEXT") ||
			strings.Contains(t, "BLOB") || t == "") || strings.Contains(t, "INT")
	}
	return out, nil
}

var exactNumber = regexp.MustCompile(`^[+-]?0*([0-9]*)(?:\.([0-9]*?)0*)?$`)

// roundedBySQLite reports whether SQLite would store text as a float that no
// longer holds every digit: more than 15 significant digits.
func roundedBySQLite(v string) bool {
	if len(v) < 16 {
		return false
	}
	m := exactNumber.FindStringSubmatch(v)
	if m == nil {
		return false
	}
	digits := strings.TrimLeft(m[1]+m[2], "0")
	return len(digits) > 15
}

func (s *SQLSink) Write(row []any) error {
	for i, v := range row {
		if n, ok := v.(json.Number); ok {
			v = string(n)
		}
		if f, ok := v.(float64); ok && s.d.kind != config.Postgres && (math.IsNaN(f) || math.IsInf(f, 0)) {
			// SQLite would store NULL; MySQL and SQL Server refuse it.
			return fmt.Errorf("column %s: NaN and infinity cannot be stored in this database", s.cols[i].Name)
		}
		if f, ok := v.(float32); ok && s.d.kind != config.Postgres && (math.IsNaN(float64(f)) || math.IsInf(float64(f), 0)) {
			return fmt.Errorf("column %s: NaN and infinity cannot be stored in this database", s.cols[i].Name)
		}
		if t, ok := v.(string); ok && s.numeric != nil && s.numeric[i] && roundedBySQLite(t) {
			return fmt.Errorf("column %s: SQLite would round an exact number with more than 15 digits in a column of this type; declare the column TEXT", s.cols[i].Name)
		}
		if t, ok := v.(time.Time); ok && s.d.kind == config.SQLite {
			v = timeText(t, s.cols[i].Type)
		}
		if v == nil && s.d.kind == config.MSSQL && isBinaryType(s.cols[i].Type) {
			// SQL Server types an untyped NULL as nvarchar, which it will
			// not convert to varbinary. A nil byte slice is a binary NULL.
			v = []byte(nil)
		}
		s.buf = append(s.buf, v)
	}
	s.rows++
	s.pending++
	if len(s.buf)/len(s.cols) >= s.perStmt {
		if err := s.flush(); err != nil {
			return err
		}
	}
	if s.pending >= 20000 {
		if err := s.tx.Commit(); err != nil {
			return refused(s.table, err)
		}
		tx, err := s.conn.BeginTx(s.ctx, nil)
		if err != nil {
			return s.c.redact(err)
		}
		s.tx, s.pending = tx, 0
	}
	return nil
}

func (s *SQLSink) End() error {
	if s.tx == nil {
		return nil
	}
	err := s.flush() // already reported through refused
	if err == nil {
		err = refused(s.table, s.tx.Commit())
	} else {
		s.tx.Rollback()
	}
	s.tx = nil
	if s.d.kind == config.MSSQL {
		s.conn.ExecContext(s.ctx, "SET IDENTITY_INSERT "+s.d.table(s.table)+" OFF")
	}
	if err != nil {
		return err
	}
	for _, q := range s.indexes {
		if _, err := s.conn.ExecContext(s.ctx, q); err != nil {
			return fmt.Errorf("creating index on %s: %w", s.table, err)
		}
	}
	return nil
}

func (s *SQLSink) Close() error {
	if s.tx != nil {
		s.tx.Rollback()
		s.tx = nil
	}
	s.conn.Close()
	return s.db.Close()
}

// timeText renders a native timestamp for a text-typed destination, in the
// form the source column's type implies. Times are written in UTC so that
// the output does not depend on the time zone of the machine running it.
func timeText(t time.Time, colType string) string {
	ct := strings.ToUpper(colType)
	switch {
	case ct == "DATE":
		return t.Format("2006-01-02")
	case strings.Contains(ct, "TZ") || strings.Contains(ct, "OFFSET"):
		return t.UTC().Format("2006-01-02 15:04:05.999999999Z07:00")
	}
	return t.Format("2006-01-02 15:04:05.999999999")
}
