package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/NerfBlasters/pseudonom/internal/config"
)

// StateTable is the marker an in-place run leaves in the database. It
// records that the database has been (or is being) sanitized, which is what
// lets a second run be refused. It holds no data from the database.
const StateTable = "pseudonom_state"

// Target is a database that is rewritten in place.
type Target struct {
	*SQLSource
}

// OpenTarget opens a database for an in-place run.
func OpenTarget(ctx context.Context, c Conn) (*Target, error) {
	if c.Type != config.SQLite && !config.IsServer(c.Type) {
		return nil, fmt.Errorf("%q cannot be sanitized in place; only databases can", c.Type)
	}
	db, err := c.openDB(ctx, false)
	if err != nil {
		return nil, err
	}
	return &Target{&SQLSource{db: db, d: dialects[c.Type], conn: c}}, nil
}

// DatabaseName returns the name the server gives the connected database,
// or the file name for SQLite. It is what the caller's confirmation is
// checked against.
func (t *SQLSource) DatabaseName(ctx context.Context) (string, error) {
	q := map[string]string{config.Postgres: "SELECT current_database()", config.MySQL: "SELECT DATABASE()", config.MSSQL: "SELECT DB_NAME()"}[t.d.kind]
	if q == "" {
		return filepath.Base(t.conn.Path), nil
	}
	var name sql.NullString
	if err := t.db.QueryRowContext(ctx, q).Scan(&name); err != nil {
		return "", t.conn.redact(err)
	}
	if name.String == "" {
		return "", fmt.Errorf("the connection has no database selected")
	}
	return name.String, nil
}

// PrimaryKey returns the columns that identify a row. For a SQLite table
// with no declared key it is the implicit rowid.
func (t *Target) PrimaryKey(ctx context.Context, table string) ([]string, error) {
	schema, name := t.d.defSchema, table
	if t.d.defSchema != "" {
		if s, n, ok := strings.Cut(table, "."); ok {
			schema, name = s, n
		}
	}
	var rows *sql.Rows
	var err error
	switch t.d.kind {
	case config.SQLite:
		rows, err = t.db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?) WHERE pk > 0 ORDER BY pk`, table)
	case config.Postgres:
		rows, err = t.db.QueryContext(ctx, `SELECT a.attname FROM pg_index i
			JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
			WHERE i.indrelid = $1::regclass AND i.indisprimary ORDER BY array_position(i.indkey, a.attnum)`, t.d.table(table))
	case config.MySQL:
		rows, err = t.db.QueryContext(ctx, `SELECT column_name FROM information_schema.key_column_usage
			WHERE table_schema = DATABASE() AND table_name = ? AND constraint_name = 'PRIMARY' ORDER BY ordinal_position`, table)
	case config.MSSQL:
		rows, err = t.db.QueryContext(ctx, `SELECT k.COLUMN_NAME FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS c
			JOIN INFORMATION_SCHEMA.KEY_COLUMN_USAGE k ON k.CONSTRAINT_NAME = c.CONSTRAINT_NAME AND k.TABLE_SCHEMA = c.TABLE_SCHEMA AND k.TABLE_NAME = c.TABLE_NAME
			WHERE c.CONSTRAINT_TYPE = 'PRIMARY KEY' AND c.TABLE_SCHEMA = @p1 AND c.TABLE_NAME = @p2 ORDER BY k.ORDINAL_POSITION`, schema, name)
	}
	if err != nil {
		return nil, t.conn.redact(err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(keys) == 0 && t.d.kind == config.SQLite {
		return []string{"rowid"}, nil
	}
	return keys, nil
}

// ReadBatch returns up to n rows whose key is greater than after (nil for
// the first batch), in key order. Each row holds the table's columns
// followed by its key values. Reading in complete batches means no cursor
// is open while the same rows are being updated.
func (t *Target) ReadBatch(ctx context.Context, table string, cols []Column, keys []string, after []any, n int) ([][]any, error) {
	list := make([]string, 0, len(cols)+len(keys))
	for _, c := range cols {
		list = append(list, t.d.selectExpr(t.d.quote(c.Name)))
	}
	for i, k := range keys {
		list = append(list, fmt.Sprintf("%s AS %s", t.d.quote(k), t.d.quote(fmt.Sprintf("pseudonom_key_%d", i))))
	}
	var where strings.Builder
	var args []any
	if after != nil {
		// (k1, k2) > (a1, a2), spelled out because not every database
		// accepts row comparisons.
		where.WriteString(" WHERE ")
		for i := range keys {
			if i > 0 {
				where.WriteString(" OR ")
			}
			where.WriteByte('(')
			for j := 0; j < i; j++ {
				args = append(args, after[j])
				fmt.Fprintf(&where, "%s = %s AND ", t.d.quote(keys[j]), t.d.placeholder(len(args)))
			}
			args = append(args, after[i])
			fmt.Fprintf(&where, "%s > %s)", t.d.quote(keys[i]), t.d.placeholder(len(args)))
		}
	}
	order := make([]string, len(keys))
	for i, k := range keys {
		order[i] = t.d.quote(k)
	}
	head, tail := "SELECT ", fmt.Sprintf(" LIMIT %d", n)
	if t.d.kind == config.MSSQL {
		head, tail = fmt.Sprintf("SELECT TOP %d ", n), ""
	}
	q := head + strings.Join(list, ", ") + " FROM " + t.d.table(table) + where.String() + " ORDER BY " + strings.Join(order, ", ") + tail
	rows, err := t.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, t.conn.redact(err)
	}
	defer rows.Close()
	types, err := columnsOf(rows)
	if err != nil {
		return nil, err
	}
	vals := make([]any, len(types))
	ptrs := make([]any, len(types))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	var out [][]any
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		out = append(out, normalize(types, vals))
	}
	return out, rows.Err()
}

// Change is one row's new values.
type Change struct {
	Values []any // one per updated column
	Key    []any
}

// Update writes a batch of changes in one transaction.
func (t *Target) Update(ctx context.Context, table string, set []Column, keys []string, changes []Change) error {
	if len(changes) == 0 {
		return nil
	}
	var q strings.Builder
	q.WriteString("UPDATE " + t.d.table(table) + " SET ")
	p := 0
	for i, c := range set {
		if i > 0 {
			q.WriteString(", ")
		}
		p++
		q.WriteString(t.d.quote(c.Name) + " = " + t.d.placeholder(p))
	}
	q.WriteString(" WHERE ")
	for i, k := range keys {
		if i > 0 {
			q.WriteString(" AND ")
		}
		p++
		q.WriteString(t.d.quote(k) + " = " + t.d.placeholder(p))
	}
	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return t.conn.redact(err)
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, q.String())
	if err != nil {
		return t.conn.redact(err)
	}
	defer stmt.Close()
	args := make([]any, 0, len(set)+len(keys))
	for _, ch := range changes {
		args = args[:0]
		for i, v := range ch.Values {
			if v == nil && t.d.kind == config.MSSQL && isBinaryType(set[i].Type) {
				v = []byte(nil)
			}
			args = append(args, v)
		}
		args = append(args, ch.Key...)
		res, err := stmt.ExecContext(ctx, args...)
		if err != nil {
			return t.conn.redact(err)
		}
		if n, err := res.RowsAffected(); err == nil && n > 1 {
			return fmt.Errorf("an update meant for one row of %s matched %d; the key does not identify rows uniquely", table, n)
		}
	}
	return t.conn.redact(tx.Commit())
}

// Truncate deletes every row of a table.
func (t *Target) Truncate(ctx context.Context, table string) (int64, error) {
	res, err := t.db.ExecContext(ctx, "DELETE FROM "+t.d.table(table))
	if err != nil {
		return 0, t.conn.redact(err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// State returns the marker's status: "" when the database has never been
// touched by an in-place run, otherwise "running" or "complete".
func (t *Target) State(ctx context.Context) (string, error) {
	var status string
	err := t.db.QueryRowContext(ctx, "SELECT status FROM "+t.d.quote(StateTable)).Scan(&status)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		// The table not existing is the normal first-run case; any other
		// failure shows up when SetState tries to create it.
		return "", nil
	}
	return status, nil
}

// SetState records the status of the run in the marker table.
func (t *Target) SetState(ctx context.Context, status string) error {
	q := t.d.quote(StateTable)
	t.db.ExecContext(ctx, "CREATE TABLE "+q+" (status VARCHAR(20) NOT NULL)")
	if _, err := t.db.ExecContext(ctx, "DELETE FROM "+q); err != nil {
		return fmt.Errorf("could not write the %s marker table (the account needs CREATE TABLE): %w", StateTable, t.conn.redact(err))
	}
	_, err := t.db.ExecContext(ctx, "INSERT INTO "+q+" (status) VALUES ("+t.d.placeholder(1)+")", status)
	return t.conn.redact(err)
}
