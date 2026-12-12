package store

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	pq "github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/format"
)

// A Parquet file whose fields repeat (lists, maps) is read as a stream of
// JSON-shaped records, like a JSON source: a struct is an object, a list an
// array, and a map an array of {"key": …, "value": …} objects, so map keys
// never become column names. Paths are the ones JSON patterns use:
// "contact.email", "tags[]", "items[].sku", "attrs[].key".

const (
	pnStruct = iota
	pnList
	pnMap
)

type pnode struct {
	name     string
	def, rep int // definition and repetition level of this node
	repeated bool
	kind     int
	children []*pnode
	leaf     int   // index into the file's leaf columns, or -1
	leaves   []int // every leaf under this node, in column order
	listElem bool  // for a list: the element is the repeated node's only child
}

// buildRecordTree turns the validated footer schema into the record layout,
// refusing list and map shapes it does not know.
func buildRecordTree(schema []format.SchemaElement) (*pnode, error) {
	pos, leaf := 0, 0
	var build func(parent *pnode, depth int) (*pnode, error)
	build = func(parent *pnode, depth int) (*pnode, error) {
		if pos >= len(schema) || depth > 16 {
			return nil, errParquet
		}
		e := schema[pos]
		pos++
		n := &pnode{name: e.Name, leaf: -1}
		if parent != nil {
			if ambiguousRecordKey(e.Name) {
				return nil, errors.New("Parquet field name cannot be represented as a record path")
			}
			n.def, n.rep = parent.def, parent.rep
			switch e.RepetitionType.V {
			case format.Optional:
				n.def++
			case format.Repeated:
				n.def++
				n.rep++
				n.repeated = true
			}
		}
		if e.Type.Valid {
			n.leaf = leaf
			n.leaves = []int{leaf}
			leaf++
			return n, nil
		}
		switch e.LogicalType.Value.(type) {
		case *format.ListType:
			n.kind = pnList
		case *format.MapType:
			n.kind = pnMap
		}
		if e.ConvertedType.Valid {
			switch e.ConvertedType.V {
			case deprecated.List:
				n.kind = pnList
			case deprecated.Map:
				n.kind = pnMap
			case deprecated.MapKeyValue:
				// Legacy writers put it on the map itself or on the
				// repeated entry group inside it; the entry is a struct.
				if !n.repeated {
					n.kind = pnMap
				}
			}
		}
		for range int(e.NumChildren.V) {
			c, err := build(n, depth+1)
			if err != nil {
				return nil, err
			}
			n.children = append(n.children, c)
			n.leaves = append(n.leaves, c.leaves...)
		}
		if n.kind != pnStruct {
			if parent == nil || n.repeated || len(n.children) != 1 || !n.children[0].repeated {
				return nil, errors.New("unsupported Parquet list or map layout")
			}
			r := n.children[0]
			switch n.kind {
			case pnList:
				// The three-level form wraps each element in a repeated group
				// of one field; the legacy two-level forms repeat the element
				// itself (a primitive, a group of several fields, or a group
				// named "array" or "<list>_tuple").
				n.listElem = r.leaf < 0 && len(r.children) == 1 && r.name != "array" && r.name != n.name+"_tuple"
			case pnMap:
				// An entry holds a required key and at most one value.
				if r.leaf >= 0 || r.kind != pnStruct || len(r.children) < 1 || len(r.children) > 2 ||
					r.children[0].repeated || r.children[0].def != r.def {
					return nil, errors.New("unsupported Parquet list or map layout")
				}
			}
		}
		return n, nil
	}
	root, err := build(nil, 0)
	if err != nil {
		return nil, err
	}
	if pos != len(schema) {
		return nil, errParquet
	}
	if err := checkRecordPaths(root); err != nil {
		return nil, err
	}
	return root, nil
}

// recordPaths lists the leaf paths of a node whose own repetition, if any,
// is already expressed in path.
func recordPaths(n *pnode, path string, fn func(path string, leaf int)) {
	switch {
	case n.leaf >= 0:
		fn(path, n.leaf)
	case n.kind == pnList:
		r := n.children[0]
		if n.listElem {
			fieldPaths(r.children[0], path+"[]", fn)
		} else {
			recordPaths(r, path+"[]", fn) // the element is r itself
		}
	case n.kind == pnMap:
		r := n.children[0]
		fieldPaths(r.children[0], path+"[].key", fn)
		if len(r.children) > 1 {
			fieldPaths(r.children[1], path+"[].value", fn)
		}
	default:
		for _, c := range n.children {
			name := c.name
			if path != "" {
				name = path + "." + c.name
			}
			fieldPaths(c, name, fn)
		}
	}
}

// fieldPaths is recordPaths for a field, which may itself repeat.
func fieldPaths(n *pnode, path string, fn func(string, int)) {
	if n.repeated {
		path += "[]"
	}
	recordPaths(n, path, fn)
}

func (s *ParquetSource) recordColumns() []Column {
	var cols []Column
	recordPaths(s.tree, "", func(path string, leaf int) {
		cols = append(cols, Column{Name: path, Type: portableOf(s.leaves[leaf].Node.Type()).sqlType, Nullable: true})
	})
	return cols
}

// checkRecordPaths refuses a schema in which two leaves share a path, or two
// table columns share a name: a pattern or a column could not tell them apart.
func checkRecordPaths(root *pnode) error {
	seen := map[string]bool{}
	var dup bool
	recordPaths(root, "", func(path string, _ int) {
		dup = dup || seen[path]
		seen[path] = true
	})
	names := map[string]bool{}
	for _, c := range flatColumns(root, nil, "", nil) {
		dup = dup || names[c.Name]
		names[c.Name] = true
	}
	if dup {
		return errors.New("two Parquet fields resolve to the same path")
	}
	return nil
}

// FlatColumn is a column of a nested Parquet file written as a table: a
// scalar outside any list is its own column, typed; a list, map or repeated
// field is one column holding JSON text.
type FlatColumn struct {
	Column
	Segs []string // the keys leading to the value in a record
	JSON bool
}

func flatColumns(n *pnode, segs []string, name string, leaves []pq.LeafColumn) []FlatColumn {
	var out []FlatColumn
	for _, c := range n.children {
		cs := append(append([]string(nil), segs...), c.name)
		cn := c.name
		if name != "" {
			cn = name + "." + c.name
		}
		switch {
		case c.repeated || c.kind != pnStruct:
			out = append(out, FlatColumn{Column{Name: cn, Type: "JSON", Nullable: true}, cs, true})
		case c.leaf >= 0:
			typ := "TEXT"
			if leaves != nil {
				typ = portableOf(leaves[c.leaf].Node.Type()).sqlType
			}
			out = append(out, FlatColumn{Column{Name: cn, Type: typ, Nullable: true}, cs, false})
		default:
			out = append(out, flatColumns(c, cs, cn, leaves)...)
		}
	}
	return out
}

// FlatColumns returns the table columns of a nested file (see FlatColumn).
func (s *ParquetSource) FlatColumns() []FlatColumn { return flatColumns(s.tree, nil, "", s.leaves) }

// FlattenBy writes a record as a row of the given columns. A missing or
// null value, or one under a null struct, is nil.
func FlattenBy(rec any, cols []FlatColumn) ([]any, error) {
	row := make([]any, len(cols))
	for i, c := range cols {
		var v any = rec
		for _, k := range c.Segs {
			obj, ok := v.(*Object)
			if !ok {
				v = nil
				break
			}
			v, _ = obj.Get(k)
		}
		switch {
		case v == nil:
		case c.JSON:
			var sb strings.Builder
			w := bufio.NewWriter(&sb)
			if err := EncodeJSON(w, v); err != nil {
				return nil, err
			}
			w.Flush()
			row[i] = sb.String()
		default:
			if _, nested := v.(*Object); nested {
				return nil, errParquet
			}
			// A record holds binary as 0x-hex text; a table gets the bytes
			// back, so a database stores a BLOB. A pattern's output that is
			// not hex stays text.
			if str, ok := v.(string); ok && c.Type == "BLOB" && strings.HasPrefix(str, "0x") {
				if b, err := hex.DecodeString(str[2:]); err == nil {
					v = b
				}
			}
			row[i] = v
		}
	}
	return row, nil
}

// Nested reports whether the file has lists or maps and is read as records.
func (s *ParquetSource) Nested() bool { return s.nested }

// Records calls fn with each row of the file as a JSON-shaped record: see
// the comment at the top of this file. limit 0 means every row.
func (s *ParquetSource) Records(ctx context.Context, limit int, fn func(rec any) error) (err error) {
	tree := s.tree
	if tree == nil {
		if tree, err = buildRecordTree(s.file.Metadata().Schema); err != nil {
			return err
		}
	}
	defer func() {
		if recover() != nil {
			err = errParquet
		}
	}()
	conv := make([]portableLeaf, len(s.leaves))
	for i, l := range s.leaves {
		conv[i] = portableOf(l.Node.Type())
	}
	a := &assembler{s: s, conv: conv}
	n := 0
	for _, g := range s.file.RowGroups() {
		rows := g.Rows()
		var batch [1]pq.Row
		var count int64
		for {
			if e := ctx.Err(); e != nil {
				rows.Close()
				return e
			}
			k, e := rows.ReadRows(batch[:])
			if e != nil && e != io.EOF {
				rows.Close()
				return errParquet
			}
			if k > 0 {
				count++
				if count > g.NumRows() {
					rows.Close()
					return errParquet
				}
				rec, err := a.record(tree, batch[0])
				if err != nil {
					rows.Close()
					return err
				}
				if err := fn(rec); err != nil {
					rows.Close()
					return err
				}
				if n++; limit > 0 && n >= limit {
					rows.Close()
					return nil
				}
			}
			if e == io.EOF {
				break
			}
			if k == 0 {
				rows.Close()
				return errParquet
			}
		}
		rows.Close()
		if count != g.NumRows() {
			return errParquet
		}
	}
	return nil
}

type assembler struct {
	s     *ParquetSource
	conv  []portableLeaf
	bytes int
}

func (a *assembler) record(root *pnode, row pq.Row) (any, error) {
	cols := make([][]pq.Value, len(a.s.leaves))
	start := 0
	for i := 1; i <= len(row); i++ {
		if i == len(row) || row[i].Column() != row[start].Column() {
			c := row[start].Column()
			if c < 0 || c >= len(cols) || cols[c] != nil {
				return nil, errParquet
			}
			cols[c] = row[start:i]
			start = i
		}
	}
	for _, c := range cols {
		if len(c) == 0 {
			return nil, errParquet
		}
	}
	a.bytes = 0
	obj := &Object{}
	for _, c := range root.children {
		v, err := a.field(c, cols)
		if err != nil {
			return nil, err
		}
		obj.Keys = append(obj.Keys, c.name)
		obj.Vals = append(obj.Vals, v)
	}
	return obj, nil
}

// field assembles a field of a struct, which may repeat.
func (a *assembler) field(n *pnode, cols [][]pq.Value) (any, error) {
	if n.repeated {
		return a.instances(n, cols, func(inst [][]pq.Value) (any, error) { return a.present(n, inst) })
	}
	return a.present(n, cols)
}

// present assembles one occurrence of a node, or nil when it is null.
func (a *assembler) present(n *pnode, cols [][]pq.Value) (any, error) {
	if cols[n.leaves[0]][0].DefinitionLevel() < n.def {
		return nil, nil
	}
	switch {
	case n.leaf >= 0:
		vals := cols[n.leaf]
		if len(vals) != 1 {
			return nil, errParquet
		}
		return a.leafValue(n.leaf, vals[0])
	case n.kind == pnList:
		r := n.children[0]
		return a.instances(r, cols, func(inst [][]pq.Value) (any, error) {
			if n.listElem {
				return a.field(r.children[0], inst)
			}
			return a.present(r, inst)
		})
	case n.kind == pnMap:
		r := n.children[0]
		return a.instances(r, cols, func(inst [][]pq.Value) (any, error) {
			obj := &Object{}
			names := []string{"key", "value"}
			for i, c := range r.children {
				v, err := a.field(c, inst)
				if err != nil {
					return nil, err
				}
				obj.Keys = append(obj.Keys, names[i])
				obj.Vals = append(obj.Vals, v)
			}
			return obj, nil
		})
	}
	obj := &Object{}
	for _, c := range n.children {
		v, err := a.field(c, cols)
		if err != nil {
			return nil, err
		}
		obj.Keys = append(obj.Keys, c.name)
		obj.Vals = append(obj.Vals, v)
	}
	return obj, nil
}

// instances splits the values under a repeated node into its occurrences.
func (a *assembler) instances(r *pnode, cols [][]pq.Value, fn func([][]pq.Value) (any, error)) (any, error) {
	out := []any{}
	if cols[r.leaves[0]][0].DefinitionLevel() < r.def {
		return out, nil // an empty list
	}
	var bounds [][]int
	for _, l := range r.leaves {
		vals := cols[l]
		b := []int{0}
		for k := 1; k < len(vals); k++ {
			if vals[k].RepetitionLevel() <= r.rep {
				b = append(b, k)
			}
		}
		b = append(b, len(vals))
		if len(bounds) > 0 && len(b) != len(bounds[0]) {
			return nil, errParquet
		}
		bounds = append(bounds, b)
	}
	sub := make([][]pq.Value, len(cols))
	for j := 0; j+1 < len(bounds[0]); j++ {
		copy(sub, cols)
		for i, l := range r.leaves {
			sub[l] = cols[l][bounds[i][j]:bounds[i][j+1]]
		}
		v, err := fn(sub)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// leafValue converts one Parquet value to the value a JSON record holds:
// text, json.Number, bool or nil.
func (a *assembler) leafValue(i int, v pq.Value) (any, error) {
	if v.IsNull() {
		return nil, nil
	}
	path := a.s.leaves[i].Path
	bad := func() error { return fmt.Errorf("column %s: %w", joinPath(path), errPortable) }
	l := a.conv[i]
	var raw any
	switch v.Kind() {
	case pq.ByteArray, pq.FixedLenByteArray:
		b := v.ByteArray()
		if int64(len(b)) > a.s.limits.valueBytes {
			return nil, errors.New("Parquet value exceeds configured byte limit")
		}
		raw = append([]byte(nil), b...)
	case pq.Int32:
		raw = int64(v.Int32())
	case pq.Int64:
		raw = v.Int64()
		if l.kind == pvUnsigned {
			raw = strconv.FormatUint(v.Uint64(), 10)
		}
	case pq.Boolean:
		raw = v.Boolean()
	case pq.Float:
		raw = float64(v.Float())
	case pq.Double:
		raw = v.Double()
	case pq.Int96:
		t, ok := int96Time(v.Int96())
		if !ok {
			return nil, bad()
		}
		raw = t
	default:
		return nil, errParquet
	}
	if a.bytes += len(v.Bytes()) + 16; a.bytes > 16<<20 {
		return nil, errors.New("Parquet row exceeds size limit")
	}
	if l.kind == pvAsIs && l.sqlType == "TEXT" {
		l.kind = pvText // a STRING leaf arrives here as bytes
	}
	pv, err := l.value(raw)
	if err != nil {
		return nil, bad()
	}
	switch x := pv.(type) {
	case time.Time:
		switch l.sqlType {
		case "DATE":
			return x.Format("2006-01-02"), nil
		case "TIMESTAMPTZ":
			return x.UTC().Format(time.RFC3339Nano), nil
		}
		return x.Format("2006-01-02T15:04:05.999999999"), nil
	case int64:
		return json.Number(strconv.FormatInt(x, 10)), nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, fmt.Errorf("column %s: NaN and infinity have no JSON form", joinPath(path))
		}
		return json.Number(strconv.FormatFloat(x, 'g', -1, 64)), nil
	case []byte:
		return "0x" + hex.EncodeToString(x), nil
	case string:
		if !utf8.ValidString(x) {
			return nil, bad()
		}
	}
	return pv, nil
}

func joinPath(p []string) string {
	out := ""
	for i, s := range p {
		if i > 0 {
			out += "."
		}
		out += s
	}
	return out
}

// int96Time decodes a legacy INT96 timestamp: nanoseconds of the day, then
// a Julian day number. Writers store wall-clock time in it, with no zone.
func int96Time(i deprecated.Int96) (time.Time, bool) {
	nanos := int64(i[1])<<32 | int64(i[0])
	if nanos < 0 || nanos >= int64(24*time.Hour) {
		return time.Time{}, false
	}
	const unixEpochJulian = 2440588
	days := int64(i[2]) - unixEpochJulian
	return time.Unix(days*86400, nanos).UTC(), true
}

// sampleRecords returns, for each of the first n records, the first value
// at each column path. It exists for display.
func sampleRecords(ctx context.Context, cols []Column, records func(context.Context, int, func(any) error) error, n int) ([][]any, error) {
	var out [][]any
	if n <= 0 {
		return out, nil
	}
	idx := map[string]int{}
	for i, c := range cols {
		idx[c.Name] = i
	}
	size := 0
	err := records(ctx, n, func(rec any) error {
		size += 16 * (len(cols) + 1) // the row's slots, whatever they hold
		row := make([]any, len(cols))
		Leaves(rec, "", func(p string, v any) {
			if i, ok := idx[p]; ok && row[i] == nil {
				if num, isNum := v.(json.Number); isNum {
					v = num.String()
				}
				if s, ok := v.(string); ok {
					size += len(s)
				}
				row[i] = v
			}
		})
		if size > sampleLimit {
			return errStopSample
		}
		out = append(out, row)
		return nil
	})
	if err == errStopSample {
		err = nil
	}
	return out, err
}
