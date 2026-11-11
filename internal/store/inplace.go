package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	mssql "github.com/microsoft/go-mssqldb"

	"github.com/NerfBlasters/pseudonom/internal/config"
)

// StateTable is the marker an in-place run leaves in the database. It
// records that the database has been (or is being) sanitized, which is what
// lets a second run be refused. It holds no data from the database.
const StateTable = "pseudonom_state"

// Target is a database that is rewritten in place.
type Target struct {
	*SQLSource
	// work is the open transaction that single-row updates are grouped
	// into; see Begin.
	work    *sql.Tx
	workOps int
	// rowByRow marks tables whose columns the multi-row form of Update
	// could not handle; see Update.
	rowByRow map[string]string
	types    map[string]map[string]string // see pgTypes
	// jsonDecls caches mssqlDecls per table; a nil entry means the lookup
	// failed.
	jsonDecls map[string]map[string]string
}

// RowByRow returns the tables that had to be updated one row per statement,
// each with the error that ruled out the faster form.
func (t *Target) RowByRow() map[string]string { return t.rowByRow }

// OpenTarget opens a database for an in-place run.
func OpenTarget(ctx context.Context, c Conn) (*Target, error) {
	if c.Type != config.SQLite && !config.IsServer(c.Type) {
		return nil, fmt.Errorf("%q cannot be sanitized in place; only databases can", c.Type)
	}
	db, err := c.openDB(ctx, false)
	if err != nil {
		return nil, err
	}
	return &Target{SQLSource: &SQLSource{db: db, d: dialects[c.Type], conn: c}}, nil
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
func (t *SQLSource) PrimaryKey(ctx context.Context, table string) ([]string, error) {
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
				fmt.Fprintf(&where, "src.%s = %s AND ", t.d.quote(keys[j]), t.d.placeholder(len(args)))
			}
			args = append(args, after[i])
			fmt.Fprintf(&where, "src.%s > %s)", t.d.quote(keys[i]), t.d.placeholder(len(args)))
		}
	}
	order := make([]string, len(keys))
	for i, k := range keys {
		// Qualified, so that it names the table's indexed column and not a
		// selected expression of the same name: SQLite would otherwise sort
		// the whole table again for every batch.
		order[i] = "src." + t.d.quote(k)
	}
	head, tail := "SELECT ", fmt.Sprintf(" LIMIT %d", n)
	if t.d.kind == config.MSSQL {
		head, tail = fmt.Sprintf("SELECT TOP %d ", n), ""
	}
	q := head + strings.Join(list, ", ") + " FROM " + t.d.table(table) + " AS src" + where.String() + " ORDER BY " + strings.Join(order, ", ") + tail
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

func (t *Target) updateSQL(table string, set []Column, keys []string) string {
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
	return q.String()
}

func (t *Target) updateArgs(set []Column, ch Change) []any {
	args := make([]any, 0, len(ch.Values)+len(ch.Key))
	for i, v := range ch.Values {
		if v == nil && t.d.kind == config.MSSQL && isBinaryType(set[i].Type) {
			v = []byte(nil)
		}
		args = append(args, v)
	}
	return append(args, ch.Key...)
}

// isUniqueViolation recognizes each engine's "that value is already taken".
func isUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code == "23505"
	}
	var my *mysql.MySQLError
	if errors.As(err, &my) {
		return my.Number == 1062
	}
	var ms mssql.Error
	if errors.As(err, &ms) {
		return ms.Number == 2627 || ms.Number == 2601
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "PRIMARY KEY constraint failed")
}

// Update writes a batch of changes in one transaction. taken is true, and
// nothing is written, when some new value is still held by another row:
// the caller then applies the batch row by row with UpdateOne.
//
// On a server a statement per row means a network round trip per row, which
// is what a run then spends nearly all its time on. So the batch is first
// tried as a few statements that each update many rows by joining the table
// to a list of values. That form depends on the server working out the
// values' types, which it cannot do for every column type; when it fails the
// table is written row by row from then on, as before.
func (t *Target) Update(ctx context.Context, table string, set []Column, keys []string, changes []Change) (taken bool, err error) {
	if len(changes) == 0 {
		return false, nil
	}
	if _, slow := t.rowByRow[table]; t.d.kind != config.SQLite && !slow {
		err := t.updateSet(ctx, table, set, keys, changes)
		if err == nil {
			return false, nil
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if isUniqueViolation(err) {
			return true, nil
		}
		if t.rowByRow == nil {
			t.rowByRow = map[string]string{}
		}
		t.rowByRow[table] = t.conn.redact(err).Error()
	}
	return t.updateRows(ctx, table, set, keys, changes)
}

// updateSetSQL builds one statement that updates rows rows. Its arguments
// are, for each row, the key values followed by the new values.
//
// types is for PostgreSQL only: the type of each key and then each set
// column, as the server spells it.
func (t *Target) updateSetSQL(table string, set []Column, keys []string, types []string, rows int) string {
	var q strings.Builder
	name := t.d.table(table)
	p := 0
	tuple := func(open, close string, alias bool) {
		q.WriteString(open)
		for i := 0; i < len(keys)+len(set); i++ {
			if i > 0 {
				q.WriteString(", ")
			}
			p++
			q.WriteString(t.d.placeholder(p))
			if alias {
				q.WriteString(" AS " + valueAlias(i, len(keys)))
			}
		}
		q.WriteString(close)
	}
	assign := func(prefix string) {
		for i, c := range set {
			if i > 0 {
				q.WriteString(", ")
			}
			q.WriteString(prefix + t.d.quote(c.Name) + " = v." + valueAlias(len(keys)+i, len(keys)))
		}
	}
	on := func() {
		for i, k := range keys {
			if i > 0 {
				q.WriteString(" AND ")
			}
			q.WriteString("t." + t.d.quote(k) + " = v." + valueAlias(i, len(keys)))
		}
	}
	switch t.d.kind {
	case config.Postgres:
		// A bare parameter in a VALUES list is taken to be text, so each is
		// cast to the type of the column it is for.
		q.WriteString("UPDATE " + name + " AS t SET ")
		assign("")
		q.WriteString(" FROM (VALUES ")
		for r := 0; r < rows; r++ {
			if r > 0 {
				q.WriteString(", ")
			}
			q.WriteString("(")
			for i := 0; i < len(keys)+len(set); i++ {
				if i > 0 {
					q.WriteString(", ")
				}
				p++
				q.WriteString(t.d.placeholder(p) + "::" + types[i])
			}
			q.WriteString(")")
		}
		q.WriteString(") AS v(")
		for i := 0; i < len(keys)+len(set); i++ {
			if i > 0 {
				q.WriteString(", ")
			}
			q.WriteString(valueAlias(i, len(keys)))
		}
		q.WriteString(") WHERE ")
		on()
	case config.MySQL:
		q.WriteString("UPDATE " + name + " AS t JOIN (")
		for r := 0; r < rows; r++ {
			if r > 0 {
				q.WriteString(" UNION ALL ")
			}
			tuple("SELECT ", "", r == 0)
		}
		q.WriteString(") AS v ON ")
		on()
		q.WriteString(" SET ")
		assign("t.")
	case config.MSSQL:
		q.WriteString("UPDATE t SET ")
		assign("")
		q.WriteString(" FROM " + name + " AS t JOIN (VALUES ")
		for r := 0; r < rows; r++ {
			if r > 0 {
				q.WriteString(", ")
			}
			tuple("(", ")", false)
		}
		q.WriteString(") AS v(")
		for i := 0; i < len(keys)+len(set); i++ {
			if i > 0 {
				q.WriteString(", ")
			}
			q.WriteString(valueAlias(i, len(keys)))
		}
		q.WriteString(") ON ")
		on()
	}
	return q.String()
}

// pgTypes returns the type of every column of a table, ready to cast to.
//
// It is the bare type, with no length or precision: casting to "varchar(4)"
// would quietly cut a longer value down to four characters, where assigning
// a plain varchar to that column fails as it should. Types whose bare name
// means a length of one ("bit") are left out, which sends the table down
// the row-by-row path.
func (t *Target) pgTypes(ctx context.Context, table string) (map[string]string, error) {
	if m, ok := t.types[table]; ok {
		return m, nil
	}
	rows, err := t.db.QueryContext(ctx, `SELECT a.attname,
			CASE WHEN ty.typname IN ('bit') THEN ''
			     ELSE quote_ident(n.nspname) || '.' || quote_ident(ty.typname) END
		FROM pg_attribute a JOIN pg_type ty ON ty.oid = a.atttypid JOIN pg_namespace n ON n.oid = ty.typnamespace
		WHERE a.attrelid = $1::regclass AND a.attnum > 0 AND NOT a.attisdropped`, t.d.table(table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]string{}
	for rows.Next() {
		var name, ty string
		if err := rows.Scan(&name, &ty); err != nil {
			return nil, err
		}
		m[name] = ty
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if t.types == nil {
		t.types = map[string]map[string]string{}
	}
	t.types[table] = m
	return m, nil
}

// valueAlias names the i-th column of the value list: keys first.
func valueAlias(i, keys int) string {
	if i < keys {
		return fmt.Sprintf("pk%d", i)
	}
	return fmt.Sprintf("nv%d", i-keys)
}

// updateSet applies the changes with many rows per statement, in one
// transaction. Any error leaves nothing written.
func (t *Target) updateSet(ctx context.Context, table string, set []Column, keys []string, changes []Change) error {
	per := t.d.maxParams / (len(set) + len(keys))
	if per > 500 {
		per = 500
	}
	if per < 2 {
		return fmt.Errorf("too many columns for a multi-row update")
	}
	var types []string
	if t.d.kind == config.Postgres {
		byName, err := t.pgTypes(ctx, table)
		if err != nil {
			return err
		}
		for _, k := range keys {
			types = append(types, byName[k])
		}
		for _, c := range set {
			types = append(types, byName[c.Name])
		}
		for _, ty := range types {
			if ty == "" {
				return fmt.Errorf("a column of %s has a type the multi-row form does not cover", table)
			}
		}
	}
	if t.d.kind == config.MSSQL {
		if err := t.updateJSON(ctx, table, set, keys, changes); err == nil || isUniqueViolation(err) {
			return err
		}
		// Otherwise try the parameterized form below.
	}
	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	args := make([]any, 0, per*(len(set)+len(keys)))
	for start := 0; start < len(changes); start += per {
		chunk := changes[start:min(start+per, len(changes))]
		args = args[:0]
		for _, ch := range chunk {
			args = append(args, ch.Key...)
			args = append(args, t.updateArgs(set, ch)[:len(ch.Values)]...)
		}
		res, err := tx.ExecContext(ctx, t.updateSetSQL(table, set, keys, types, len(chunk)), args...)
		if err != nil {
			return err
		}
		// MySQL counts changed rows, the others matched ones; either way
		// more than were asked for means the key is not unique.
		if n, err := res.RowsAffected(); err == nil && n > int64(len(chunk)) {
			return fmt.Errorf("an update meant for %d rows of %s matched %d; the key does not identify rows uniquely", len(chunk), table, n)
		}
	}
	return tx.Commit()
}

// updateJSON is updateSet for SQL Server with the rows sent as one JSON
// parameter; see mssql_json.go.
func (t *Target) updateJSON(ctx context.Context, table string, set []Column, keys []string, changes []Change) error {
	if _, tried := t.jsonDecls[table]; !tried {
		if t.jsonDecls == nil {
			t.jsonDecls = map[string]map[string]string{}
		}
		byName, err := mssqlDecls(ctx, t.db, t.d.table(table))
		if err != nil {
			byName = nil
		}
		t.jsonDecls[table] = byName
	}
	byName := t.jsonDecls[table]
	width := len(keys) + len(set)
	aliases, decls := make([]string, width), make([]string, width)
	var assign, on []string
	for i := 0; i < width; i++ {
		name := ""
		aliases[i] = valueAlias(i, len(keys))
		if i < len(keys) {
			name = keys[i]
			on = append(on, "t."+t.d.quote(name)+" = v."+aliases[i])
		} else {
			name = set[i-len(keys)].Name
			assign = append(assign, t.d.quote(name)+" = v."+aliases[i])
		}
		if decls[i] = byName[name]; decls[i] == "" {
			return fmt.Errorf("column %s has a type the JSON form does not cover", name)
		}
		if i >= len(keys) {
			// A new value is read at full width, so that one too long for
			// its column is refused on assignment rather than cut short
			// here. Keys are the table's own values and keep their exact
			// type, which lets the join use the key's index.
			decls[i] = wideDecl(decls[i])
		}
	}
	vals := make([]any, 0, len(changes)*width)
	for _, ch := range changes {
		vals = append(vals, ch.Key...)
		vals = append(vals, ch.Values...)
	}
	doc, err := jsonRows(vals, width, decls)
	if err != nil {
		return err
	}
	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "UPDATE t SET "+strings.Join(assign, ", ")+" FROM "+t.d.table(table)+" AS t JOIN "+
		openJSON(aliases, decls)+" AS v ON "+strings.Join(on, " AND "), doc)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n > int64(len(changes)) {
		return fmt.Errorf("an update meant for %d rows of %s matched %d; the key does not identify rows uniquely", len(changes), table, n)
	}
	return tx.Commit()
}

// updateRows applies the changes one statement per row, in one transaction.
func (t *Target) updateRows(ctx context.Context, table string, set []Column, keys []string, changes []Change) (taken bool, err error) {
	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return false, t.conn.redact(err)
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, t.updateSQL(table, set, keys))
	if err != nil {
		return false, t.conn.redact(err)
	}
	defer stmt.Close()
	for _, ch := range changes {
		res, err := stmt.ExecContext(ctx, t.updateArgs(set, ch)...)
		if err != nil {
			if isUniqueViolation(err) {
				return true, nil
			}
			return false, t.conn.redact(err)
		}
		if n, err := res.RowsAffected(); err == nil && n > 1 {
			return false, fmt.Errorf("an update meant for one row of %s matched %d; the key does not identify rows uniquely", table, n)
		}
	}
	if err := tx.Commit(); err != nil {
		if isUniqueViolation(err) {
			return true, nil
		}
		return false, t.conn.redact(err)
	}
	return false, nil
}

// Begin groups the UpdateOne calls that follow into transactions, so that
// each does not wait for its own flush to disk. Flush must be called before
// the target is used for anything else.
func (t *Target) Begin(ctx context.Context) error {
	if t.work != nil {
		return nil
	}
	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return t.conn.redact(err)
	}
	t.work, t.workOps = tx, 0
	return nil
}

// Flush commits what Begin started.
func (t *Target) Flush() error {
	if t.work == nil {
		return nil
	}
	err := t.work.Commit()
	t.work = nil
	return t.conn.redact(err)
}

// UpdateOne writes one row. taken is true when a new value is still held by
// another row; the row is then unchanged.
func (t *Target) UpdateOne(ctx context.Context, table string, set []Column, keys []string, ch Change) (taken bool, err error) {
	q, args := t.updateSQL(table, set, keys), t.updateArgs(set, ch)
	if t.work == nil {
		_, err = t.db.ExecContext(ctx, q, args...)
		if err != nil && isUniqueViolation(err) {
			return true, nil
		}
		return false, t.conn.redact(err)
	}
	// In PostgreSQL a failed statement poisons its transaction, so each
	// attempt gets a savepoint to fall back to. The other engines undo just
	// the failed statement on their own.
	pg := t.d.kind == config.Postgres
	if pg {
		if _, err := t.work.ExecContext(ctx, "SAVEPOINT pseudonom_try"); err != nil {
			return false, t.conn.redact(err)
		}
	}
	_, err = t.work.ExecContext(ctx, q, args...)
	if err != nil {
		unique := isUniqueViolation(err)
		if pg {
			if _, rerr := t.work.ExecContext(ctx, "ROLLBACK TO SAVEPOINT pseudonom_try"); rerr != nil {
				return false, t.conn.redact(rerr)
			}
		}
		if unique {
			return true, nil
		}
		return false, t.conn.redact(err)
	}
	if pg {
		if _, err := t.work.ExecContext(ctx, "RELEASE SAVEPOINT pseudonom_try"); err != nil {
			return false, t.conn.redact(err)
		}
	}
	if t.workOps++; t.workOps >= 5000 {
		if err := t.Flush(); err != nil {
			return false, err
		}
		return false, t.Begin(ctx)
	}
	return false, nil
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

// ForeignKey is one column pair of a foreign key constraint.
type ForeignKey struct {
	Name      string `json:"name"`  // constraint name; synthetic for SQLite
	Table     string `json:"table"` // the referencing (child) table
	Column    string `json:"column"`
	RefTable  string `json:"ref_table"` // the referenced (parent) table
	RefColumn string `json:"ref_column"`
	Def       string `json:"-"` // PostgreSQL: the definition, to re-create it
}

func (t *SQLSource) qualified(schema, name string) string {
	if schema != "" && schema != t.d.defSchema {
		return schema + "." + name
	}
	return name
}

// ForeignKeys lists every foreign key column pair in the database.
func (t *SQLSource) ForeignKeys(ctx context.Context) ([]ForeignKey, error) {
	var out []ForeignKey
	if t.d.kind == config.SQLite {
		tables, err := t.Tables(ctx)
		if err != nil {
			return nil, err
		}
		for _, tbl := range tables {
			rows, err := t.db.QueryContext(ctx, `SELECT id, "table", "from", "to" FROM pragma_foreign_key_list(?) ORDER BY id, seq`, tbl)
			if err != nil {
				return nil, err
			}
			var fks []ForeignKey
			for rows.Next() {
				var id int
				var ref, from string
				var to sql.NullString
				if err := rows.Scan(&id, &ref, &from, &to); err != nil {
					rows.Close()
					return nil, err
				}
				fks = append(fks, ForeignKey{Name: fmt.Sprintf("%s#%d", tbl, id), Table: tbl, Column: from, RefTable: ref, RefColumn: to.String})
			}
			rows.Close()
			for i := range fks {
				if fks[i].RefColumn == "" { // "REFERENCES parent" means its primary key
					pk, err := t.PrimaryKey(ctx, fks[i].RefTable)
					if err != nil || len(pk) != 1 {
						return nil, fmt.Errorf("cannot resolve the column that %s.%s references in %s", tbl, fks[i].Column, fks[i].RefTable)
					}
					fks[i].RefColumn = pk[0]
				}
			}
			out = append(out, fks...)
		}
		return out, nil
	}
	q := map[string]string{
		config.Postgres: `SELECT c.conname, cn.nspname, cl.relname, a.attname, fn.nspname, fl.relname, fa.attname, pg_get_constraintdef(c.oid)
			FROM pg_constraint c
			JOIN pg_class cl ON cl.oid = c.conrelid JOIN pg_namespace cn ON cn.oid = cl.relnamespace
			JOIN pg_class fl ON fl.oid = c.confrelid JOIN pg_namespace fn ON fn.oid = fl.relnamespace
			CROSS JOIN LATERAL unnest(c.conkey, c.confkey) WITH ORDINALITY AS u(k, fk, ord)
			JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = u.k
			JOIN pg_attribute fa ON fa.attrelid = c.confrelid AND fa.attnum = u.fk
			WHERE c.contype = 'f' ORDER BY cn.nspname, cl.relname, c.conname, u.ord`,
		config.MySQL: `SELECT constraint_name, '', table_name, column_name, '', referenced_table_name, referenced_column_name, ''
			FROM information_schema.key_column_usage
			WHERE table_schema = DATABASE() AND referenced_table_name IS NOT NULL AND referenced_table_schema = DATABASE()
			ORDER BY table_name, constraint_name, ordinal_position`,
		config.MSSQL: `SELECT fk.name, ps.name, pt.name, pc.name, rs.name, rt.name, rc.name, ''
			FROM sys.foreign_key_columns k
			JOIN sys.foreign_keys fk ON fk.object_id = k.constraint_object_id
			JOIN sys.tables pt ON pt.object_id = k.parent_object_id JOIN sys.schemas ps ON ps.schema_id = pt.schema_id
			JOIN sys.columns pc ON pc.object_id = k.parent_object_id AND pc.column_id = k.parent_column_id
			JOIN sys.tables rt ON rt.object_id = k.referenced_object_id JOIN sys.schemas rs ON rs.schema_id = rt.schema_id
			JOIN sys.columns rc ON rc.object_id = k.referenced_object_id AND rc.column_id = k.referenced_column_id
			ORDER BY ps.name, pt.name, fk.name, k.constraint_column_id`,
	}[t.d.kind]
	rows, err := t.db.QueryContext(ctx, q)
	if err != nil {
		return nil, t.conn.redact(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, cs, ct, cc, rs, rt, rc, def string
		if err := rows.Scan(&name, &cs, &ct, &cc, &rs, &rt, &rc, &def); err != nil {
			return nil, err
		}
		out = append(out, ForeignKey{Name: name, Table: t.qualified(cs, ct), Column: cc, RefTable: t.qualified(rs, rt), RefColumn: rc, Def: def})
	}
	return out, rows.Err()
}

// constraints groups column pairs back into constraints, in a stable order.
func constraints(fks []ForeignKey) [][]ForeignKey {
	var out [][]ForeignKey
	idx := map[string]int{}
	for _, fk := range fks {
		k := fk.Table + "\x00" + fk.Name
		i, ok := idx[k]
		if !ok {
			i = len(out)
			idx[k] = i
			out = append(out, nil)
		}
		out[i] = append(out[i], fk)
	}
	return out
}

// SuspendForeignKeys stops the database enforcing (and cascading) the given
// constraints, so parent and child rows can be rewritten one table at a
// time. While a parent has its new values and a child still has the old
// ones the constraint is, briefly, genuinely violated.
func (t *Target) SuspendForeignKeys(ctx context.Context, fks []ForeignKey) error {
	switch t.d.kind {
	case config.SQLite:
		// Enforcement is a per-connection setting that is off unless asked
		// for, and this connection does not ask for it.
		return nil
	case config.MySQL:
		// A session setting, so the pool is pinned to the one connection
		// that has it.
		t.db.SetMaxOpenConns(1)
		_, err := t.db.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 0")
		return t.conn.redact(err)
	}
	for _, c := range constraints(fks) {
		q := "ALTER TABLE " + t.d.table(c[0].Table) + " DROP CONSTRAINT " + t.d.quote(c[0].Name)
		if t.d.kind == config.MSSQL {
			q = "ALTER TABLE " + t.d.table(c[0].Table) + " NOCHECK CONSTRAINT " + t.d.quote(c[0].Name)
		}
		if _, err := t.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("suspending foreign key %s on %s (the account must own the table): %w", c[0].Name, c[0].Table, t.conn.redact(err))
		}
	}
	return nil
}

// RestoreForeignKeys puts the constraints back. PostgreSQL and SQL Server
// validate every row as they do, so success is the database's own
// confirmation that each link still holds.
func (t *Target) RestoreForeignKeys(ctx context.Context, fks []ForeignKey) error {
	switch t.d.kind {
	case config.SQLite:
		return nil
	case config.MySQL:
		_, err := t.db.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 1")
		return t.conn.redact(err)
	}
	for _, c := range constraints(fks) {
		q := "ALTER TABLE " + t.d.table(c[0].Table) + " ADD CONSTRAINT " + t.d.quote(c[0].Name) + " " + c[0].Def
		if t.d.kind == config.MSSQL {
			q = "ALTER TABLE " + t.d.table(c[0].Table) + " WITH CHECK CHECK CONSTRAINT " + t.d.quote(c[0].Name)
		}
		if _, err := t.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("restoring foreign key %s on %s: %w", c[0].Name, c[0].Table, t.conn.redact(err))
		}
	}
	return nil
}

// Orphans counts child rows whose foreign key points at no parent row,
// across the given constraints. It works on every engine, including the
// ones that do not re-validate when enforcement is switched back on.
func (t *Target) Orphans(ctx context.Context, fks []ForeignKey) (int64, error) {
	var total int64
	for _, c := range constraints(fks) {
		var notNull, match []string
		for _, fk := range c {
			notNull = append(notNull, "c."+t.d.quote(fk.Column)+" IS NOT NULL")
			match = append(match, "p."+t.d.quote(fk.RefColumn)+" = c."+t.d.quote(fk.Column))
		}
		q := "SELECT COUNT(*) FROM " + t.d.table(c[0].Table) + " c WHERE " + strings.Join(notNull, " AND ") +
			" AND NOT EXISTS (SELECT 1 FROM " + t.d.table(c[0].RefTable) + " p WHERE " + strings.Join(match, " AND ") + ")"
		var n int64
		if err := t.db.QueryRowContext(ctx, q).Scan(&n); err != nil {
			return 0, t.conn.redact(err)
		}
		total += n
	}
	return total, nil
}

// Keys reads every key of a table into memory. It is used for tables whose
// key is itself being replaced: paging by a key that changes underfoot could
// meet a row twice, so the keys are fixed before the first update.
func (t *Target) Keys(ctx context.Context, table string, keys []string) ([][]any, error) {
	list := make([]string, len(keys))
	for i, k := range keys {
		list[i] = t.d.quote(k)
	}
	rows, err := t.db.QueryContext(ctx, "SELECT "+strings.Join(list, ", ")+" FROM "+t.d.table(table))
	if err != nil {
		return nil, t.conn.redact(err)
	}
	defer rows.Close()
	types, err := columnsOf(rows)
	if err != nil {
		return nil, err
	}
	vals := make([]any, len(keys))
	ptrs := make([]any, len(keys))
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

// ReadByKeys returns the rows with the given keys, in the same layout as
// ReadBatch: the table's columns followed by the key values.
func (t *Target) ReadByKeys(ctx context.Context, table string, cols []Column, keys []string, want [][]any) ([][]any, error) {
	list := make([]string, 0, len(cols)+len(keys))
	for _, c := range cols {
		list = append(list, t.d.selectExpr(t.d.quote(c.Name)))
	}
	for i, k := range keys {
		list = append(list, fmt.Sprintf("%s AS %s", t.d.quote(k), t.d.quote(fmt.Sprintf("pseudonom_key_%d", i))))
	}
	var where strings.Builder
	var args []any
	for i, key := range want {
		if i > 0 {
			where.WriteString(" OR ")
		}
		where.WriteByte('(')
		for j, k := range keys {
			if j > 0 {
				where.WriteString(" AND ")
			}
			args = append(args, key[j])
			where.WriteString(t.d.quote(k) + " = " + t.d.placeholder(len(args)))
		}
		where.WriteByte(')')
	}
	rows, err := t.db.QueryContext(ctx, "SELECT "+strings.Join(list, ", ")+" FROM "+t.d.table(table)+" WHERE "+where.String(), args...)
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

// KeyChunk is how many keys ReadByKeys can take at once.
func (t *Target) KeyChunk(keyColumns int) int {
	n := t.d.maxParams / keyColumns
	if n > 500 {
		n = 500
	}
	return n
}
