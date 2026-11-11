package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// SQL Server takes a long time to compile a statement with hundreds of
// parameters, which is what a multi-row INSERT or UPDATE is: around a tenth
// of a second each, however few rows it carries. The rows are instead sent
// as one JSON parameter and unpacked on the server with OPENJSON, declared
// with the exact types of the table's columns.
//
// This is used only when every column involved has one of the types below,
// whose text form converts exactly. For any other table, on servers older
// than SQL Server 2016, and whenever the statement fails, the ordinary
// parameterized statements are used instead.

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// mssqlDecls returns, for each column of a table whose type the JSON form
// supports, its type as T-SQL declares it ("varchar(40)", "decimal(12,2)").
func mssqlDecls(ctx context.Context, q querier, object string) (map[string]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT c.name, t.name, c.max_length, c.precision, c.scale
		FROM sys.columns c JOIN sys.types t ON t.user_type_id = c.system_type_id
		WHERE c.object_id = OBJECT_ID(@p1)`, object)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, typ string
		var length, precision, scale int
		if err := rows.Scan(&name, &typ, &length, &precision, &scale); err != nil {
			return nil, err
		}
		size := func(n int) string {
			if n < 0 {
				return "(max)"
			}
			return "(" + strconv.Itoa(n) + ")"
		}
		switch typ {
		case "bigint", "int", "smallint", "tinyint", "bit", "float", "real", "date", "datetime", "uniqueidentifier":
			out[name] = typ
		case "decimal", "numeric":
			out[name] = fmt.Sprintf("%s(%d,%d)", typ, precision, scale)
		case "char", "varchar":
			out[name] = typ + size(length)
		case "nchar", "nvarchar":
			if length > 0 {
				length /= 2
			}
			out[name] = typ + size(length)
		case "datetime2":
			out[name] = fmt.Sprintf("datetime2(%d)", scale)
		}
	}
	return out, rows.Err()
}

// wideDecl widens a string declaration to nvarchar(max). OPENJSON converts
// each value to the type it is declared with, and converting to a shorter
// string type truncates without a word; read at full width, an over-long
// value instead reaches the column and is refused there.
func wideDecl(decl string) string {
	for _, p := range []string{"char", "varchar", "nchar", "nvarchar"} {
		if strings.HasPrefix(decl, p+"(") {
			return "nvarchar(max)"
		}
	}
	return decl
}

// jsonRows encodes rows of width values each as a JSON array of arrays.
// decls gives the declared type of each position, which decides how a time
// is written. It fails on a value that has no exact JSON form.
func jsonRows(vals []any, width int, decls []string) (string, error) {
	var b strings.Builder
	b.WriteByte('[')
	for i, v := range vals {
		col := i % width
		switch {
		case i == 0:
			b.WriteByte('[')
		case col == 0:
			b.WriteString("],[")
		default:
			b.WriteByte(',')
		}
		switch x := v.(type) {
		case nil:
			b.WriteString("null")
		case string:
			if !utf8.ValidString(x) {
				// json.Marshal would replace the bad bytes and say nothing.
				return "", fmt.Errorf("text that is not valid UTF-8 cannot be sent as JSON")
			}
			enc, err := json.Marshal(x)
			if err != nil {
				return "", err
			}
			b.Write(enc)
		case int64:
			b.WriteString(strconv.FormatInt(x, 10))
		case int:
			b.WriteString(strconv.Itoa(x))
		case int32:
			b.WriteString(strconv.FormatInt(int64(x), 10))
		case float64:
			if math.IsNaN(x) || math.IsInf(x, 0) {
				return "", fmt.Errorf("a non-finite number cannot be sent as JSON")
			}
			b.WriteString(strconv.FormatFloat(x, 'g', -1, 64))
		case bool:
			b.WriteString(strconv.FormatBool(x))
		case json.Number:
			b.WriteString(x.String())
		case time.Time:
			layout := "2006-01-02T15:04:05.9999999"
			switch {
			case decls[col] == "date":
				layout = "2006-01-02"
			case decls[col] == "datetime":
				layout = "2006-01-02T15:04:05.000"
			case !strings.HasPrefix(decls[col], "datetime2"):
				return "", fmt.Errorf("a time cannot be sent as JSON for a %s column", decls[col])
			}
			b.WriteString(`"` + x.Format(layout) + `"`)
		default:
			return "", fmt.Errorf("a %T value cannot be sent as JSON", v)
		}
	}
	if len(vals) > 0 {
		b.WriteByte(']')
	}
	b.WriteByte(']')
	return b.String(), nil
}

// openJSON renders "OPENJSON(@p1) WITH (alias type '$[0]', ...)".
func openJSON(aliases, decls []string) string {
	parts := make([]string, len(aliases))
	for i := range aliases {
		parts[i] = fmt.Sprintf("%s %s '$[%d]'", aliases[i], decls[i], i)
	}
	return "OPENJSON(@p1) WITH (" + strings.Join(parts, ", ") + ")"
}
