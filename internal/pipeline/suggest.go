package pipeline

import (
	"context"

	"github.com/NerfBlasters/pseudonom/internal/config"
	"github.com/NerfBlasters/pseudonom/internal/detect"
	"github.com/NerfBlasters/pseudonom/internal/engine"
	"github.com/NerfBlasters/pseudonom/internal/store"
)

// AutoSelectThreshold is the confidence at which a suggestion is applied
// without being asked for. Weaker suggestions are shown but left at keep.
const AutoSelectThreshold = 0.6

// SampleSize is the number of rows examined when suggesting patterns.
const SampleSize = 200

// ColumnInfo is everything known about a column before it is configured.
type ColumnInfo struct {
	store.Column
	Samples    []string          `json:"samples"`
	Suggestion detect.Suggestion `json:"suggestion"`
}

// Inspect samples a table and suggests a pattern for each column.
func Inspect(ctx context.Context, src store.Source, table string) ([]ColumnInfo, error) {
	cols, err := src.Columns(ctx, table)
	if err != nil {
		return nil, err
	}
	rows, err := src.Sample(ctx, table, SampleSize)
	if err != nil {
		return nil, err
	}
	out := make([]ColumnInfo, len(cols))
	for i, c := range cols {
		vals := make([]string, 0, len(rows))
		for _, r := range rows {
			if i < len(r) && r[i] != nil {
				vals = append(vals, store.Text(r[i]))
			}
		}
		out[i] = ColumnInfo{Column: c, Suggestion: detect.Column(c.Name, vals)}
		for _, v := range vals {
			if len(out[i].Samples) == 5 {
				break
			}
			if v != "" {
				out[i].Samples = append(out[i].Samples, v)
			}
		}
	}
	return out, nil
}

// SuggestTable turns an inspection into a table config: confident
// suggestions are applied, everything else is listed as keep so that the
// config names every column.
func SuggestTable(table string, infos []ColumnInfo) config.Table {
	t := config.Table{Name: table}
	for _, c := range infos {
		p := engine.Keep
		if c.Suggestion.Pattern != "" && c.Suggestion.Confidence >= AutoSelectThreshold {
			p = c.Suggestion.Pattern
		}
		t.Columns = append(t.Columns, config.Column{Name: c.Name, Pattern: p})
	}
	return t
}
