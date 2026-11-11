package pipeline

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/NerfBlasters/pseudonom/internal/config"
	"github.com/NerfBlasters/pseudonom/internal/engine"
	"github.com/NerfBlasters/pseudonom/internal/store"
)

// MaxSampleRows is the most rows per table a sample run reads.
const MaxSampleRows = 500

// SampleTable is the first rows of one table before and after the config is
// applied. A nil cell is NULL (or, in JSON, a missing or null field).
type SampleTable struct {
	Name string `json:"name"`
	// Total is the number of rows in the whole table, or -1 if unknown.
	Total int64 `json:"total"`
	// Truncated tables are emptied by an in-place run and have no rows here.
	Truncated bool        `json:"truncated,omitempty"`
	Columns   []string    `json:"columns"`
	Patterns  []string    `json:"patterns"` // aligned with Columns
	Before    [][]*string `json:"before"`
	After     [][]*string `json:"after"`
	Stats     []ColStat   `json:"stats"`
	// Unlisted are source columns the config does not mention. A real run
	// treats them as options.on_unknown_column says; here they are shown
	// unchanged.
	Unlisted []string `json:"unlisted,omitempty"`
}

// SampleResult is the outcome of a sample run.
type SampleResult struct {
	Tables     []SampleTable `json:"tables"`
	Warnings   []string      `json:"warnings,omitempty"`
	Wordlists  []string      `json:"wordlists,omitempty"`
	Collisions int64         `json:"collisions"`
	Rows       int           `json:"rows"`
}

func cell(v any) *string {
	if v == nil {
		return nil
	}
	if num, ok := v.(json.Number); ok {
		v = num.String()
	}
	s := store.Text(v)
	return &s
}

func cells(row []any) []*string {
	out := make([]*string, len(row))
	for i, v := range row {
		out[i] = cell(v)
	}
	return out
}

// Sample applies a config to the first n rows of each of its tables and
// returns them before and after. It reads only, and writes nothing anywhere.
//
// It goes through the same steps as a run, with one difference that follows
// from reading less: values that are rebuilt from a name (an email address in
// a table that has no name columns) are matched to the people found in the
// sampled rows only, where a full run knows everyone.
func Sample(ctx context.Context, src store.Source, cfg *config.Config, eng *engine.Engine, n int) (*SampleResult, error) {
	if n < 1 {
		n = 1
	}
	if n > MaxSampleRows {
		n = MaxSampleRows
	}
	res := &SampleResult{Rows: n}
	srcTables, err := src.Tables(ctx)
	if err != nil {
		return nil, err
	}
	inSource := map[string]bool{}
	for _, t := range srcTables {
		inSource[t] = true
	}
	resolve := func(name string) (string, error) {
		if inSource[name] {
			return name, nil
		}
		if _, isSQL := src.(*store.SQLSource); !isSQL && len(srcTables) == 1 {
			return srcTables[0], nil // a file's table name is just its file name
		}
		return "", fmt.Errorf("table %s is in the config but not in the source", name)
	}

	if js, ok := src.(*store.JSONSource); ok {
		if len(cfg.Tables) != 1 {
			return nil, fmt.Errorf("a JSON source holds one table; the config lists %d", len(cfg.Tables))
		}
		tbl := cfg.Tables[0]
		name, err := resolve(tbl.Name)
		if err != nil {
			return nil, err
		}
		srcCols, err := src.Columns(ctx, name)
		if err != nil {
			return nil, err
		}
		st := SampleTable{Name: tbl.Name, Total: -1}
		pattern := map[string]string{}
		for _, c := range tbl.Columns {
			pattern[c.Name] = c.Pattern
		}
		idx := map[string]int{}
		for i, c := range srcCols {
			idx[c.Name] = i
			st.Columns = append(st.Columns, c.Name)
			p, listed := pattern[c.Name]
			if !listed {
				p = engine.Keep
				st.Unlisted = append(st.Unlisted, c.Name)
			}
			st.Patterns = append(st.Patterns, p)
		}
		// A path that repeats inside a record (orders[].zip) is shown by its
		// first value.
		flat := func(rec any) []*string {
			row := make([]*string, len(st.Columns))
			seen := make([]bool, len(st.Columns))
			store.Leaves(rec, "", func(p string, v any) {
				if i, ok := idx[p]; ok && !seen[i] {
					seen[i] = true
					row[i] = cell(v)
				}
			})
			return row
		}
		tr := NewJSONTransformer(eng, tbl, "keep")
		var recs []any
		if err := js.Records(ctx, n, func(rec any) error { recs = append(recs, rec); return nil }); err != nil {
			return nil, err
		}
		if tr.NeedsLearning() {
			for _, rec := range recs {
				tr.Learn(rec)
			}
		}
		for _, rec := range recs {
			st.Before = append(st.Before, flat(rec))
			if err := tr.Apply(rec); err != nil {
				return nil, err
			}
			st.After = append(st.After, flat(rec))
		}
		st.Stats = tr.ColStats()
		res.Tables = append(res.Tables, st)
		finishSample(res, eng)
		return res, nil
	}

	type work struct {
		st   *SampleTable
		tr   *Transformer
		rows [][]any
	}
	var todo []*work
	res.Tables = make([]SampleTable, len(cfg.Tables))
	for i, tbl := range cfg.Tables {
		st := &res.Tables[i]
		st.Name, st.Total = tbl.Name, -1
		name, err := resolve(tbl.Name)
		if err != nil {
			return nil, err
		}
		if c, err := src.Count(ctx, name); err == nil {
			st.Total = c
		}
		if tbl.Truncate {
			st.Truncated = true
			continue
		}
		srcCols, err := src.Columns(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("table %s: %w", tbl.Name, err)
		}
		cols, drop, _, kept, err := plan(tbl, srcCols, "keep")
		if err != nil {
			return nil, err
		}
		st.Unlisted = kept
		for j, c := range srcCols {
			st.Columns = append(st.Columns, c.Name)
			st.Patterns = append(st.Patterns, cols[j].Pattern)
		}
		rows, err := src.Sample(ctx, name, n)
		if err != nil {
			return nil, fmt.Errorf("table %s: %w", tbl.Name, err)
		}
		todo = append(todo, &work{st: st, tr: NewTransformer(eng, cols, drop, tbl.DateAnchor), rows: rows})
	}
	// Learning pass over every table first, as in a run: see Engine.recall.
	for _, w := range todo {
		if w.tr.NeedsLearning() {
			for _, r := range w.rows {
				w.tr.Learn(r)
			}
		}
	}
	for _, w := range todo {
		for _, r := range w.rows {
			w.st.Before = append(w.st.Before, cells(r))
			w.st.After = append(w.st.After, cells(w.tr.Apply(r)))
		}
		w.st.Stats = w.tr.Stats
	}
	finishSample(res, eng)
	return res, nil
}

func finishSample(res *SampleResult, eng *engine.Engine) {
	res.Collisions = eng.Collisions
	if res.Collisions > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("%d values could not be given a unique replacement and share one with another value", res.Collisions))
	}
	for _, t := range res.Tables {
		res.Warnings = append(res.Warnings, unchangedWarnings(t.Name, t.Stats, 5)...)
	}
}

// Preview returns the first n rows of one table before and after its config
// is applied, as display strings. Nothing is written anywhere.
func Preview(ctx context.Context, src store.Source, tbl config.Table, eng *engine.Engine, n int) (cols []string, before, after [][]string, err error) {
	res, err := Sample(ctx, src, &config.Config{Tables: []config.Table{tbl}}, eng, n)
	if err != nil {
		return nil, nil, nil, err
	}
	text := func(rows [][]*string) [][]string {
		out := make([][]string, len(rows))
		for i, r := range rows {
			out[i] = make([]string, len(r))
			for j, c := range r {
				if c != nil {
					out[i][j] = *c
				}
			}
		}
		return out
	}
	t := res.Tables[0]
	return t.Columns, text(t.Before), text(t.After), nil
}
