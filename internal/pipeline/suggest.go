package pipeline

import (
	"context"
	"fmt"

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

// MatchForeignKeys gives both ends of every foreign key the same pattern.
// A value is replaced the same way wherever it appears only if the columns
// holding it use the same pattern, so a suggestion made for one end is
// carried to the other. It returns a description of each column it changed.
func MatchForeignKeys(tables []config.Table, fks []store.ForeignKey) []string {
	find := func(table, column string) *config.Column {
		for i := range tables {
			if tables[i].Name != table {
				continue
			}
			for j := range tables[i].Columns {
				if tables[i].Columns[j].Name == column {
					return &tables[i].Columns[j]
				}
			}
		}
		return nil
	}
	var notes []string
	for changed := true; changed; {
		changed = false
		for _, fk := range fks {
			child, parent := find(fk.Table, fk.Column), find(fk.RefTable, fk.RefColumn)
			if child == nil || parent == nil {
				continue
			}
			from, to, name := parent, child, fk.Table+"."+fk.Column
			if parent.Pattern == engine.Keep {
				from, to, name = child, parent, fk.RefTable+"."+fk.RefColumn
			}
			if from.Pattern == engine.Keep || to.Pattern != engine.Keep || !engine.ValueOnly(from.Pattern, from.Options) {
				continue
			}
			to.Pattern, to.Options = from.Pattern, from.Options
			notes = append(notes, fmt.Sprintf("%s -> %s, to match the column it is linked to by foreign key", name, to.Pattern))
			changed = true
		}
	}
	return notes
}
