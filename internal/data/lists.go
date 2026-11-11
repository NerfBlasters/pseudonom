package data

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"strings"
)

// List names. These are the keys of the config's "wordlists" section.
const (
	ListGiven      = "given"
	ListFamily     = "family"
	ListStreets    = "streets"
	ListAdjectives = "adjectives"
	ListNouns      = "nouns"
	// ListPlaces is the city/state/ZIP table. It can be read but not replaced.
	ListPlaces = "places"
)

// ListInfo describes one replacement list.
type ListInfo struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	Description string `json:"description"`
	// Editable lists can be replaced by a file named in the config.
	Editable bool `json:"editable"`
}

// ListInfos describes every list, in display order.
var ListInfos = []ListInfo{
	{ListGiven, "First names", "Replacements for first names, and for the first-name part of full names, emails and usernames. Built in: U.S. Census first names.", true},
	{ListFamily, "Last names", "Replacements for surnames, and for the surname part of full names, emails and usernames. Built in: the 6,000 most common U.S. Census surnames.", true},
	{ListStreets, "Street names", "Replacements for the name part of a street address (the number, direction and street type are handled separately).", true},
	{ListAdjectives, "Adjectives", "Joined with a noun to make the words that replace company names and domain names (\"bluekite\").", true},
	{ListNouns, "Nouns", "Used alone and after an adjective to make the words that replace company names and domain names.", true},
	{ListPlaces, "US cities and ZIP codes", "Every US ZIP code with its city and state, tab-separated. City and postal code replacements are real places drawn from this table. Read-only. Source: GeoNames, CC BY 4.0.", false},
}

// Editable reports whether name is a list that a config may replace.
func Editable(name string) bool {
	for _, l := range ListInfos {
		if l.Name == name {
			return l.Editable
		}
	}
	return false
}

// EditableNames lists the lists a config may replace.
func EditableNames() []string {
	var out []string
	for _, l := range ListInfos {
		if l.Editable {
			out = append(out, l.Name)
		}
	}
	return out
}

func builtinRaw(name string) (string, bool) {
	switch name {
	case ListGiven:
		return givenRaw, true
	case ListFamily:
		return familyRaw, true
	case ListStreets:
		return streetsRaw, true
	case ListAdjectives:
		return adjectivesRaw, true
	case ListNouns:
		return nounsRaw, true
	}
	return "", false
}

// BuiltinText returns a built-in list as text, one entry per line.
func BuiltinText(name string) (string, bool) {
	if name == ListPlaces {
		zr, err := gzip.NewReader(bytes.NewReader(usZipGz))
		if err != nil {
			return "", false
		}
		b, err := io.ReadAll(zr)
		if err != nil {
			return "", false
		}
		return "# zip\tcity\tstate\n" + string(b), true
	}
	raw, ok := builtinRaw(name)
	if !ok {
		return "", false
	}
	return strings.Join(lines(raw), "\n") + "\n", true
}

// MaxWordLen is the longest word a list may hold.
const MaxWordLen = 40

// ParseWords reads a word list: one word per line (or several separated by
// spaces), blank lines and lines starting with # ignored. Words are lowered
// and must consist of the letters a to z only, because they are re-cased to
// match the value they replace and are also used inside email addresses and
// domain names. Duplicates are dropped.
func ParseWords(text string) ([]string, error) {
	text = strings.TrimPrefix(text, string(rune(0xFEFF)))
	var out []string
	var bad []string
	seen := map[string]bool{}
	for n, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		for _, w := range strings.Fields(line) {
			w = strings.ToLower(w)
			ok := len(w) <= MaxWordLen
			for i := 0; ok && i < len(w); i++ {
				ok = w[i] >= 'a' && w[i] <= 'z'
			}
			if !ok {
				if len(bad) < 5 {
					if len(w) > 30 {
						w = w[:30] + "..."
					}
					bad = append(bad, fmt.Sprintf("line %d: %q", n+1, w))
				}
				continue
			}
			if !seen[w] {
				seen[w] = true
				out = append(out, w)
			}
		}
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("words must be made of the letters a-z only, at most %d long (%s)", MaxWordLen, strings.Join(bad, "; "))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the list has no words")
	}
	return out, nil
}

// Lists is the set of pools an engine draws replacements from.
type Lists struct {
	Given, Family, Streets, Compounds *Pool
}

var defaultLists = &Lists{Given: Given, Family: Family, Streets: Streets, Compounds: Compounds}

// DefaultLists returns the built-in lists.
func DefaultLists() *Lists { return defaultLists }

// NewLists returns the built-in lists with those named in custom replaced.
// Words of the built-in name lists are still recognized as names.
func NewLists(custom map[string][]string) (*Lists, error) {
	for name, words := range custom {
		if !Editable(name) {
			return nil, fmt.Errorf("%q is not a word list that can be replaced (choose from %s)", name, strings.Join(EditableNames(), ", "))
		}
		if len(words) == 0 {
			return nil, fmt.Errorf("word list %q is empty", name)
		}
	}
	if len(custom) == 0 {
		return defaultLists, nil
	}
	l := *defaultLists
	if w, ok := custom[ListGiven]; ok {
		l.Given = newPool(w, Given.All...)
	}
	if w, ok := custom[ListFamily]; ok {
		l.Family = newPool(w, Family.All...)
	}
	if w, ok := custom[ListStreets]; ok {
		l.Streets = newPool(w)
	}
	_, adjOK := custom[ListAdjectives]
	_, nounOK := custom[ListNouns]
	if adjOK || nounOK {
		adj, noun := lines(adjectivesRaw), lines(nounsRaw)
		if adjOK {
			adj = custom[ListAdjectives]
		}
		if nounOK {
			noun = custom[ListNouns]
		}
		l.Compounds = newPool(compound(adj, noun))
	}
	return &l, nil
}
