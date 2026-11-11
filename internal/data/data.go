// Package data holds the embedded replacement pools.
//
// Sources and licences are recorded in NOTICE.md at the repository root:
// given and family names come from U.S. Census Bureau frequency lists (public
// domain); the city/state/ZIP table is derived from the GeoNames postal code
// dataset (CC BY 4.0).
package data

import (
	"bufio"
	"bytes"
	"compress/gzip"
	_ "embed"
	"sort"
	"strings"
	"sync"
)

//go:embed given.txt
var givenRaw string

//go:embed family.txt
var familyRaw string

//go:embed streets.txt
var streetsRaw string

//go:embed adjectives.txt
var adjectivesRaw string

//go:embed nouns.txt
var nounsRaw string

//go:embed uszip.tsv.gz
var usZipGz []byte

// Pool is a word list indexed by length so a replacement can be chosen with
// the same number of characters as the value it replaces.
type Pool struct {
	All   []string
	ByLen map[int][]string
	set   map[string]struct{}
}

// newPool indexes words. known are further words that Has should recognize
// without their being offered as replacements: when a list is replaced by a
// short one of your own, the built-in words still count as names when values
// are being told apart.
func newPool(words []string, known ...string) *Pool {
	p := &Pool{ByLen: map[int][]string{}, set: map[string]struct{}{}}
	for _, w := range words {
		if w == "" {
			continue
		}
		if _, dup := p.set[w]; dup {
			continue
		}
		p.set[w] = struct{}{}
		p.All = append(p.All, w)
		p.ByLen[len(w)] = append(p.ByLen[len(w)], w)
	}
	for _, w := range known {
		p.set[w] = struct{}{}
	}
	return p
}

// Has reports whether the lower-case word is in the pool.
func (p *Pool) Has(w string) bool {
	_, ok := p.set[w]
	return ok
}

func lines(s string) []string {
	return strings.Fields(s)
}

var (
	Given   = newPool(lines(givenRaw))
	Family  = newPool(lines(familyRaw))
	Streets = newPool(lines(streetsRaw))
	// Compounds are adjective+noun words ("bluekite") used for domain stems
	// and company words.
	Compounds = newPool(compounds())
	Nouns     = newPool(lines(nounsRaw))
)

func compounds() []string {
	return compound(lines(adjectivesRaw), lines(nounsRaw))
}

func compound(adj, noun []string) []string {
	out := make([]string, 0, len(adj)*len(noun)+len(noun))
	out = append(out, noun...)
	for _, a := range adj {
		for _, n := range noun {
			if a != n {
				out = append(out, a+n)
			}
		}
	}
	return out
}

// City is one place with every ZIP code that belongs to it.
type City struct {
	Name  string
	State string
	Zips  []string
}

// Geo is the US city/state/ZIP table.
type Geo struct {
	ByState map[string][]*City          // state abbreviation -> cities, sorted by name
	ByZip   map[string]*City            // 5-digit ZIP -> city
	byName  map[string]map[string]*City // state -> lower(city) -> city
}

var (
	geoOnce sync.Once
	geo     *Geo
)

// USGeo returns the lazily decoded city/state/ZIP table.
func USGeo() *Geo {
	geoOnce.Do(func() {
		g := &Geo{ByState: map[string][]*City{}, ByZip: map[string]*City{}, byName: map[string]map[string]*City{}}
		zr, err := gzip.NewReader(bytes.NewReader(usZipGz))
		if err != nil {
			panic("pseudonom: embedded ZIP table is corrupt: " + err.Error())
		}
		sc := bufio.NewScanner(zr)
		for sc.Scan() {
			f := strings.Split(sc.Text(), "\t")
			if len(f) != 3 {
				continue
			}
			zip, name, st := f[0], f[1], f[2]
			m := g.byName[st]
			if m == nil {
				m = map[string]*City{}
				g.byName[st] = m
			}
			c := m[strings.ToLower(name)]
			if c == nil {
				c = &City{Name: name, State: st}
				m[strings.ToLower(name)] = c
				g.ByState[st] = append(g.ByState[st], c)
			}
			c.Zips = append(c.Zips, zip)
			if _, dup := g.ByZip[zip]; !dup {
				g.ByZip[zip] = c
			}
		}
		for _, cs := range g.ByState {
			sort.Slice(cs, func(i, j int) bool { return cs[i].Name < cs[j].Name })
			for _, c := range cs {
				sort.Strings(c.Zips)
			}
		}
		geo = g
	})
	return geo
}

// Lookup finds a city by state abbreviation and case-insensitive name.
func (g *Geo) Lookup(state, city string) *City {
	return g.byName[state][strings.ToLower(strings.TrimSpace(city))]
}

// States maps USPS abbreviations to full names.
var States = map[string]string{
	"AL": "Alabama", "AK": "Alaska", "AZ": "Arizona", "AR": "Arkansas", "CA": "California",
	"CO": "Colorado", "CT": "Connecticut", "DE": "Delaware", "DC": "District of Columbia",
	"FL": "Florida", "GA": "Georgia", "HI": "Hawaii", "ID": "Idaho", "IL": "Illinois",
	"IN": "Indiana", "IA": "Iowa", "KS": "Kansas", "KY": "Kentucky", "LA": "Louisiana",
	"ME": "Maine", "MD": "Maryland", "MA": "Massachusetts", "MI": "Michigan", "MN": "Minnesota",
	"MS": "Mississippi", "MO": "Missouri", "MT": "Montana", "NE": "Nebraska", "NV": "Nevada",
	"NH": "New Hampshire", "NJ": "New Jersey", "NM": "New Mexico", "NY": "New York",
	"NC": "North Carolina", "ND": "North Dakota", "OH": "Ohio", "OK": "Oklahoma", "OR": "Oregon",
	"PA": "Pennsylvania", "RI": "Rhode Island", "SC": "South Carolina", "SD": "South Dakota",
	"TN": "Tennessee", "TX": "Texas", "UT": "Utah", "VT": "Vermont", "VA": "Virginia",
	"WA": "Washington", "WV": "West Virginia", "WI": "Wisconsin", "WY": "Wyoming",
}

var stateByName = func() map[string]string {
	m := map[string]string{}
	for ab, name := range States {
		m[strings.ToLower(name)] = ab
	}
	return m
}()

// StateAbbr resolves "il", "IL" or "Illinois" to "IL"; ok is false when the
// value is not a US state.
func StateAbbr(v string) (string, bool) {
	t := strings.TrimSpace(v)
	if len(t) == 2 {
		up := strings.ToUpper(t)
		if _, ok := States[up]; ok {
			return up, true
		}
		return "", false
	}
	ab, ok := stateByName[strings.ToLower(t)]
	return ab, ok
}
