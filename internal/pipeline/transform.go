// Package pipeline applies a config to a source and writes the result.
package pipeline

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/NerfBlasters/pseudonom/internal/config"
	"github.com/NerfBlasters/pseudonom/internal/engine"
	"github.com/NerfBlasters/pseudonom/internal/store"
)

// ColStat counts what happened to one column's values.
type ColStat struct {
	Name    string `json:"name"`
	Pattern string `json:"pattern"`
	// Changed values were replaced by something different.
	Changed int64 `json:"changed"`
	// Unchanged values came out identical to the input even though a
	// pattern was applied. A large share is worth a look: the pattern may
	// not suit the column.
	Unchanged int64 `json:"unchanged"`
	// Empty values were NULL or blank and were left that way.
	Empty int64 `json:"empty"`
}

// anchorExcluded lists patterns whose columns do not take part in the default
// date anchor: either they do not identify the row or they are dates.
var anchorExcluded = map[string]bool{
	engine.Keep: true, engine.Null: true, "fixed": true, "mask": true,
	"date": true, "date_of_birth": true, "numeric_noise": true, "state": true, "entities": true,
}

// reportsUnchanged is false for patterns that are meant to leave values alone.
func reportsUnchanged(pattern string) bool {
	return pattern != engine.Keep && pattern != "state"
}

// Transformer rewrites the rows of one table.
type Transformer struct {
	eng    *engine.Engine
	cols   []config.Column
	emit   []int                     // source column indexes written to the output, in order
	roles  map[string]map[string]int // group -> role -> column index
	anchor []int
	Stats  []ColStat
}

type rowRec struct {
	t   *Transformer
	row []any
}

// RoleOptions returns the config options of the column bound to role.
func (r rowRec) RoleOptions(group, role string) map[string]string {
	for _, g := range []string{group, ""} {
		if i, ok := r.t.roles[g][role]; ok {
			return r.t.cols[i].Options
		}
		if group == "" {
			break
		}
	}
	return nil
}

func (r rowRec) Role(group, role string) (string, bool) {
	for _, g := range []string{group, ""} {
		if i, ok := r.t.roles[g][role]; ok {
			return store.Text(r.row[i]), true
		}
		if group == "" {
			break
		}
	}
	return "", false
}

// NewTransformer builds a transformer. cols is aligned with the source
// columns; drop marks source columns left out of the output.
func NewTransformer(eng *engine.Engine, cols []config.Column, drop map[int]bool, dateAnchor []string) *Transformer {
	t := &Transformer{eng: eng, cols: cols, roles: map[string]map[string]int{}, Stats: make([]ColStat, len(cols))}
	explicit := map[string]bool{}
	for _, a := range dateAnchor {
		explicit[a] = true
	}
	for i, c := range cols {
		t.Stats[i] = ColStat{Name: c.Name, Pattern: c.Pattern}
		if !drop[i] {
			t.emit = append(t.emit, i)
		}
		if p, ok := engine.Lookup(c.Pattern); ok && p.Role != "" {
			if t.roles[c.Group] == nil {
				t.roles[c.Group] = map[string]int{}
			}
			if _, taken := t.roles[c.Group][p.Role]; !taken {
				t.roles[c.Group][p.Role] = i
			}
		}
		if len(dateAnchor) > 0 {
			if explicit[c.Name] {
				t.anchor = append(t.anchor, i)
			}
		} else if !anchorExcluded[c.Pattern] && !drop[i] {
			t.anchor = append(t.anchor, i)
		}
	}
	return t
}

// NeedsLearning reports whether the table pairs name columns with values
// that are rebuilt from them. Such tables are read once before anything is
// written, so that the replacements they decide are known to every table.
func (t *Transformer) NeedsLearning() bool {
	if len(t.learn()) == 0 {
		return false
	}
	for _, roles := range t.roles {
		for role := range roles {
			if role == engine.RoleGiven || role == engine.RoleFamily || role == engine.RoleFull {
				return true
			}
		}
	}
	return false
}

func (t *Transformer) learn() []int {
	var out []int
	for i, c := range t.cols {
		if engine.LearnsFromRow(c.Pattern) {
			out = append(out, i)
		}
	}
	return out
}

// Learn records the row-derived replacements of one row without producing
// output or statistics.
func (t *Transformer) Learn(row []any) {
	rec := rowRec{t, row}
	var discard ColStat
	for _, i := range t.learn() {
		c := t.cols[i]
		applyValue(t.eng, c.Pattern, &engine.Ctx{Rec: rec, Group: c.Group, Options: c.Options}, row[i], &discard)
	}
}

// OutputColumns filters and orders source columns the way Apply emits them.
func (t *Transformer) OutputColumns(src []store.Column) []store.Column {
	out := make([]store.Column, len(t.emit))
	for i, idx := range t.emit {
		out[i] = src[idx]
	}
	return out
}

// Apply returns the sanitized copy of a row.
func (t *Transformer) Apply(row []any) []any {
	var anchor strings.Builder
	for _, i := range t.anchor {
		anchor.WriteString(store.Text(row[i]))
		anchor.WriteByte(0x1f)
	}
	rec := rowRec{t, row}
	out := make([]any, len(t.emit))
	for o, i := range t.emit {
		c := t.cols[i]
		ctx := &engine.Ctx{Rec: rec, Group: c.Group, Options: c.Options, Anchor: anchor.String()}
		out[o] = applyValue(t.eng, c.Pattern, ctx, row[i], &t.Stats[i])
	}
	return out
}

// applyValue applies a pattern to one value of any driver type and returns a
// value of the same type wherever the result still fits it.
func applyValue(eng *engine.Engine, pattern string, ctx *engine.Ctx, v any, st *ColStat) any {
	if pattern == engine.Keep {
		return v
	}
	if v == nil {
		st.Empty++
		return nil
	}
	if pattern == engine.Null {
		st.Changed++
		return nil
	}
	count := func(same bool) {
		switch {
		case !same:
			st.Changed++
		case reportsUnchanged(pattern):
			st.Unchanged++
		}
	}
	text := func(s string) (string, bool) {
		if strings.TrimSpace(s) == "" {
			st.Empty++
			return s, false
		}
		out := eng.Apply(pattern, ctx, s)
		count(out == s)
		return out, true
	}
	switch x := v.(type) {
	case string:
		out, _ := text(x)
		return out
	case []byte:
		if utf8.Valid(x) {
			out, _ := text(string(x))
			return out
		}
		// Binary data cannot be pseudonymized meaningfully; it is emptied
		// rather than copied through.
		st.Changed++
		return []byte{}
	case time.Time:
		p := pattern
		if !engine.IsDate(p) {
			p = "date"
		}
		out := eng.ShiftTime(ctx, p, x)
		count(out.Equal(x))
		return out
	case bool:
		return x
	case int64:
		out, ok := text(strconv.FormatInt(x, 10))
		if n, err := strconv.ParseInt(out, 10, 64); ok && err == nil {
			return n
		}
		if !ok {
			return x
		}
		return out
	case float64:
		out, ok := text(strconv.FormatFloat(x, 'f', -1, 64))
		if f, err := strconv.ParseFloat(out, 64); ok && err == nil {
			return f
		}
		if !ok {
			return x
		}
		return out
	case json.Number:
		out, ok := text(x.String())
		if !ok {
			return x
		}
		if _, err := strconv.ParseFloat(out, 64); err == nil && json.Valid([]byte(out)) {
			return json.Number(out)
		}
		return out
	}
	switch n := v.(type) {
	case int:
		return applyValue(eng, pattern, ctx, int64(n), st)
	case int32:
		return applyValue(eng, pattern, ctx, int64(n), st)
	case int16:
		return applyValue(eng, pattern, ctx, int64(n), st)
	case float32:
		return applyValue(eng, pattern, ctx, float64(n), st)
	}
	out, _ := text(fmt.Sprint(v))
	return out
}

// --- JSON records ------------------------------------------------------------

func splitPath(p string) []string {
	var segs []string
	for _, part := range strings.Split(p, ".") {
		n := 0
		for strings.HasSuffix(part, "[]") {
			part = strings.TrimSuffix(part, "[]")
			n++
		}
		if part != "" {
			segs = append(segs, part)
		}
		for ; n > 0; n-- {
			segs = append(segs, "[]")
		}
	}
	return segs
}

type rolePath struct {
	name string
	segs []string
}

// JSONTransformer rewrites JSON records in place. Related values are found by
// position in the tree: a "zip" looks for the "city" nearest to it, so an
// array of addresses resolves each element against its own siblings.
type JSONTransformer struct {
	eng     *engine.Engine
	cols    map[string]config.Column
	roles   map[string]map[string][]rolePath // group -> role -> candidate paths
	anchor  map[string]bool
	unknown string
	Stats   map[string]*ColStat
	order   []string
}

// NewJSONTransformer builds a transformer for one JSON file.
func NewJSONTransformer(eng *engine.Engine, tbl config.Table, unknown string) *JSONTransformer {
	t := &JSONTransformer{eng: eng, cols: map[string]config.Column{}, roles: map[string]map[string][]rolePath{},
		anchor: map[string]bool{}, unknown: unknown, Stats: map[string]*ColStat{}}
	for _, c := range tbl.Columns {
		t.cols[c.Name] = c
		t.order = append(t.order, c.Name)
		t.Stats[c.Name] = &ColStat{Name: c.Name, Pattern: c.Pattern}
		if p, ok := engine.Lookup(c.Pattern); ok && p.Role != "" {
			if t.roles[c.Group] == nil {
				t.roles[c.Group] = map[string][]rolePath{}
			}
			t.roles[c.Group][p.Role] = append(t.roles[c.Group][p.Role], rolePath{c.Name, splitPath(c.Name)})
		}
		if len(tbl.DateAnchor) == 0 && !anchorExcluded[c.Pattern] {
			t.anchor[c.Name] = true
		}
	}
	for _, a := range tbl.DateAnchor {
		t.anchor[a] = true
	}
	return t
}

// ColStats returns the statistics in config order.
func (t *JSONTransformer) ColStats() []ColStat {
	out := make([]ColStat, 0, len(t.order))
	for _, name := range t.order {
		out = append(out, *t.Stats[name])
	}
	return out
}

type jsonLeaf struct {
	path  string
	segs  []string
	nodes []any // nodes[k] is the container reached after segs[:k]
	value any
	set   func(any)
	drop  func()
}

type jsonRec struct {
	t    *JSONTransformer
	leaf *jsonLeaf
}

// nearest returns the path bound to role that shares the longest prefix with
// the leaf being transformed, and the length of that prefix.
func (r jsonRec) nearest(group, role string) (rolePath, int, bool) {
	for _, g := range []string{group, ""} {
		best, bestLen := -1, -1
		cands := r.t.roles[g][role]
		for i, c := range cands {
			k := 0
			for k < len(c.segs) && k < len(r.leaf.segs) && c.segs[k] == r.leaf.segs[k] {
				k++
			}
			if k > bestLen {
				best, bestLen = i, k
			}
		}
		if best >= 0 {
			return cands[best], bestLen, true
		}
		if group == "" {
			break
		}
	}
	return rolePath{}, 0, false
}

// RoleOptions returns the config options of the path bound to role.
func (r jsonRec) RoleOptions(group, role string) map[string]string {
	if c, _, ok := r.nearest(group, role); ok {
		return r.t.cols[c.name].Options
	}
	return nil
}

func (r jsonRec) Role(group, role string) (string, bool) {
	c, bestLen, found := r.nearest(group, role)
	if !found {
		return "", false
	}
	if bestLen == len(c.segs) && bestLen == len(r.leaf.segs) {
		return store.Text(r.leaf.value), true
	}
	if bestLen >= len(r.leaf.nodes) {
		bestLen = len(r.leaf.nodes) - 1
	}
	node := r.leaf.nodes[bestLen]
	for _, seg := range c.segs[bestLen:] {
		switch n := node.(type) {
		case *store.Object:
			if seg == "[]" {
				return "", false
			}
			node, _ = n.Get(seg)
		case []any:
			if seg != "[]" || len(n) == 0 {
				return "", false
			}
			node = n[0]
		default:
			return "", false
		}
	}
	switch node.(type) {
	case nil, *store.Object, []any:
		return "", false
	}
	return store.Text(node), true
}

func collectLeaves(node any, path string, segs []string, nodes []any, out *[]jsonLeaf) {
	here := append(append([]any(nil), nodes...), node)
	switch n := node.(type) {
	case *store.Object:
		for i, k := range n.Keys {
			p := k
			if path != "" {
				p = path + "." + k
			}
			childSegs := append(append([]string(nil), segs...), k)
			switch child := n.Vals[i].(type) {
			case *store.Object, []any:
				collectLeaves(child, p, childSegs, here, out)
			default:
				obj, key := n, k
				*out = append(*out, jsonLeaf{path: p, segs: childSegs, nodes: here, value: child,
					set: func(v any) {
						for j, kk := range obj.Keys {
							if kk == key {
								obj.Vals[j] = v
								return
							}
						}
					},
					drop: func() {
						for j, kk := range obj.Keys {
							if kk == key {
								obj.Keys = append(obj.Keys[:j], obj.Keys[j+1:]...)
								obj.Vals = append(obj.Vals[:j], obj.Vals[j+1:]...)
								return
							}
						}
					}})
			}
		}
	case []any:
		p := path + "[]"
		childSegs := append(append([]string(nil), segs...), "[]")
		for i, child := range n {
			switch c := child.(type) {
			case *store.Object, []any:
				collectLeaves(c, p, childSegs, here, out)
			default:
				arr, idx := n, i
				*out = append(*out, jsonLeaf{path: p, segs: childSegs, nodes: here, value: c,
					set:  func(v any) { arr[idx] = v },
					drop: func() { arr[idx] = nil }})
			}
		}
	}
}

// Learn records the row-derived replacements of one record; see
// Transformer.Learn.
func (t *JSONTransformer) Learn(rec any) {
	var leaves []jsonLeaf
	collectLeaves(rec, "", nil, nil, &leaves)
	var discard ColStat
	for i := range leaves {
		l := &leaves[i]
		if c, ok := t.cols[l.path]; ok && engine.LearnsFromRow(c.Pattern) {
			applyValue(t.eng, c.Pattern, &engine.Ctx{Rec: jsonRec{t, l}, Group: c.Group, Options: c.Options}, l.value, &discard)
		}
	}
}

// NeedsLearning reports whether any path is rebuilt from name paths.
func (t *JSONTransformer) NeedsLearning() bool {
	names := false
	for _, roles := range t.roles {
		for role := range roles {
			if role == engine.RoleGiven || role == engine.RoleFamily || role == engine.RoleFull {
				names = true
			}
		}
	}
	if !names {
		return false
	}
	for _, c := range t.cols {
		if engine.LearnsFromRow(c.Pattern) {
			return true
		}
	}
	return false
}

// Apply rewrites one record in place.
func (t *JSONTransformer) Apply(rec any) error {
	var leaves []jsonLeaf
	collectLeaves(rec, "", nil, nil, &leaves)
	var anchor strings.Builder
	for i := range leaves {
		l := &leaves[i]
		if _, ok := t.cols[l.path]; !ok {
			if t.unknown == "fail" || t.unknown == "" {
				return fmt.Errorf("path %q is not in the config; add it (with pattern keep if it is harmless) or set options.on_unknown_column", l.path)
			}
			continue
		}
		if t.anchor[l.path] {
			anchor.WriteString(store.Text(l.value))
			anchor.WriteByte(0x1f)
		}
	}
	// Every replacement is computed from the untouched record before any is
	// written, so patterns always see original sibling values.
	results := make([]any, len(leaves))
	for i := range leaves {
		l := &leaves[i]
		c, ok := t.cols[l.path]
		if !ok {
			continue
		}
		ctx := &engine.Ctx{Rec: jsonRec{t, l}, Group: c.Group, Options: c.Options, Anchor: anchor.String()}
		results[i] = applyValue(t.eng, c.Pattern, ctx, l.value, t.Stats[l.path])
	}
	for i := len(leaves) - 1; i >= 0; i-- {
		l := &leaves[i]
		if _, ok := t.cols[l.path]; ok {
			l.set(results[i])
		} else if t.unknown == "drop" {
			l.drop()
		}
	}
	return nil
}
