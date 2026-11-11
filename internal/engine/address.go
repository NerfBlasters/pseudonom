package engine

import (
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/NerfBlasters/pseudonom/internal/data"
)

// Addresses are sanitized as a unit. The state is kept, the city is replaced
// by another real city in that state, and the ZIP code is replaced by a real
// ZIP code of the replacement city, so the three still agree with each other
// and with anything downstream that validates or geocodes them. Rows whose
// state and ZIP are not recognizably US fall back to shape-preserving
// replacement, which keeps length, case and punctuation but not geography.

var cityCache sync.Map // "ST\x00city" -> *data.City

// zip5 extracts the five-digit ZIP from a postal code value. A four- or
// three-digit value is a ZIP that lost its leading zeros in a numeric column.
func zip5(v string) string {
	t := strings.TrimSpace(v)
	end := 0
	for end < len(t) && t[end] >= '0' && t[end] <= '9' {
		end++
	}
	d := t[:end]
	rest := strings.TrimSpace(t[end:])
	if rest != "" && !strings.HasPrefix(rest, "-") {
		return ""
	}
	switch {
	case len(d) == 5:
		return d
	case len(d) == 9 && rest == "":
		return d[:5]
	case (len(d) == 3 || len(d) == 4) && rest == "":
		return strings.Repeat("0", 5-len(d)) + d
	}
	return ""
}

// targetCity resolves the replacement city for a row's address. It returns
// nil when the address cannot be placed in a US state.
func (e *Engine) targetCity(city, state, zip string) *data.City {
	geo := data.USGeo()
	z := zip5(zip)
	abbr, ok := data.StateAbbr(state)
	byZip := geo.ByZip[z]
	if !ok {
		if byZip == nil {
			return nil
		}
		abbr = byZip.State
	}
	name := strings.TrimSpace(city)
	if name == "" {
		if byZip == nil {
			return nil
		}
		name = byZip.Name
	}
	cities := geo.ByState[abbr]
	if len(cities) < 2 {
		return nil
	}
	key := abbr + "\x00" + strings.ToLower(name)
	if c, ok := cityCache.Load(string(e.key) + key); ok {
		return c.(*data.City)
	}
	// Prefer a city whose name is exactly as long; otherwise the closest
	// length that is not longer, so a fixed-width column still fits.
	n := utf8.RuneCountInString(name)
	best, bestScore := []*data.City{}, 1<<30
	for _, c := range cities {
		if strings.EqualFold(c.Name, name) {
			continue
		}
		d := n - utf8.RuneCountInString(c.Name)
		score := d
		if d < 0 {
			score = 1000 - d
		}
		if score < bestScore {
			best, bestScore = best[:0], score
		}
		if score == bestScore {
			best = append(best, c)
		}
	}
	target := best[e.rng("city", key, 0).IntN(len(best))]
	cityCache.Store(string(e.key)+key, target)
	return target
}

func styleMulti(src, alias string) string {
	var hasUpper, hasLower bool
	for _, c := range src {
		if c >= 'A' && c <= 'Z' {
			hasUpper = true
		}
		if c >= 'a' && c <= 'z' {
			hasLower = true
		}
	}
	switch {
	case hasUpper && !hasLower:
		return strings.ToUpper(alias)
	case hasLower && !hasUpper:
		return strings.ToLower(alias)
	}
	return alias
}

// placeWords is the fallback for place names outside the US table.
func (e *Engine) placeWords(v string) string {
	var b strings.Builder
	for _, t := range tokenize(v) {
		if t.kind != 'L' {
			b.WriteString(t.text)
			continue
		}
		n := utf8.RuneCountInString(t.text)
		if !foldsToASCII(t.text) || n == 1 {
			b.WriteString(e.scramble("place:script", t.text))
			continue
		}
		alias := e.mapInjective("place", fold(t.text), func(r *rand.Rand, _ int) string {
			return synthWord(r, n)
		})
		b.WriteString(styled(t.text, alias))
	}
	return b.String()
}

func (e *Engine) cityValue(v, state, zip string) string {
	if t := e.targetCity(v, state, zip); t != nil {
		return styleMulti(v, t.Name)
	}
	return e.placeWords(v)
}

func (e *Engine) city(c *Ctx, v string) string {
	state, _ := c.role(RoleState)
	zip, _ := c.role(RoleZip)
	return e.cityValue(v, state, zip)
}

func (e *Engine) postalValue(v, city, state string) string {
	z := zip5(v)
	t := e.targetCity(city, state, v)
	if z == "" || t == nil {
		return e.scramble("postal", v)
	}
	newZip := t.Zips[e.rng("zip", z, 0).IntN(len(t.Zips))]
	digits := digitsOnly(v)
	switch {
	case len(digits) < 5: // leading zeros were already lost; lose them again
		n, _ := strconv.Atoi(newZip)
		return strings.Replace(v, digits, strconv.Itoa(n), 1)
	case len(digits) > 5:
		return fillDigits(v, newZip+e.number(digits[5:]))
	}
	return fillDigits(v, newZip)
}

func (e *Engine) postalCode(c *Ctx, v string) string {
	city, _ := c.role(RoleCity)
	state, _ := c.role(RoleState)
	return e.postalValue(v, city, state)
}

var streetKeep = set(
	// directionals
	"n", "s", "e", "w", "ne", "nw", "se", "sw", "north", "south", "east", "west",
	"northeast", "northwest", "southeast", "southwest",
	// street types
	"st", "street", "ave", "avenue", "av", "blvd", "boulevard", "rd", "road", "dr", "drive",
	"ln", "lane", "ct", "court", "pl", "place", "way", "ter", "terrace", "cir", "circle",
	"hwy", "highway", "pkwy", "parkway", "sq", "square", "trl", "trail", "loop", "row",
	"plaza", "plz", "alley", "aly", "route", "rte", "county", "state", "us", "interstate",
	"expy", "expressway", "fwy", "freeway", "xing", "crossing", "run", "pass", "path", "pike",
	"bend", "cv", "cove", "pt", "point", "hts", "heights", "walk", "close", "crescent", "cres",
	// units
	"apt", "apartment", "unit", "suite", "ste", "fl", "floor", "bldg", "building", "rm",
	"room", "lot", "po", "box", "pmb", "dept", "department", "trlr", "trailer", "spc", "space",
	"no", "num", "number", "c", "o", "attn", "and", "of", "the",
	// ordinals
	"nd", "rd", "th",
)

func ordinalSuffix(n string) string {
	if len(n) >= 2 && n[len(n)-2] == '1' {
		return "th"
	}
	switch n[len(n)-1] {
	case '1':
		return "st"
	case '2':
		return "nd"
	case '3':
		return "rd"
	}
	return "th"
}

func isOrdinal(s string) bool {
	switch strings.ToLower(s) {
	case "st", "nd", "rd", "th":
		return true
	}
	return false
}

// street maps a street line. House and unit numbers become other numbers of
// the same length, the street's name becomes another name of the same length,
// and directionals, street types, unit designators and punctuation stay.
func (e *Engine) street(v string) string {
	toks := tokenize(v)
	var b strings.Builder
	for i, t := range toks {
		switch t.kind {
		case 'D':
			b.WriteString(e.number(t.text))
		case 'L':
			lc := strings.ToLower(t.text)
			n := utf8.RuneCountInString(t.text)
			switch {
			case i > 0 && toks[i-1].kind == 'D' && isOrdinal(t.text):
				b.WriteString(styleLike(t.text, ordinalSuffix(e.number(toks[i-1].text))))
			case streetKeep[lc]:
				b.WriteString(t.text)
			case n == 1:
				b.WriteString(styleLike(t.text, e.pick("street:letter", lc, func(r *rand.Rand) string {
					return string(scrambleRune(r, []rune(lc)[0]))
				})))
			case !foldsToASCII(t.text):
				b.WriteString(e.scramble("street:script", t.text))
			default:
				alias := e.mapInjective("street", fold(t.text), func(r *rand.Rand, attempt int) string {
					return poolWord(r, e.lists.Streets, n, attempt)
				})
				b.WriteString(styled(t.text, alias))
			}
		default:
			b.WriteString(t.text)
		}
	}
	return b.String()
}

var oneLineAddressRe = regexp.MustCompile(`^(.*),(\s*)([^,\d]+),(\s*)([A-Za-z]{2})(\.?\s+)(\d{5}(?:-\d{4})?)(.*)$`)

// fullAddress handles a whole address in one field. "123 Main St, Springfield,
// IL 62704" is split into its parts and treated like separate columns;
// anything else is treated as a street line.
func (e *Engine) fullAddress(v string) string {
	m := oneLineAddressRe.FindStringSubmatch(v)
	if m == nil {
		return e.street(v)
	}
	if _, ok := data.StateAbbr(m[5]); !ok {
		return e.street(v)
	}
	city, state, zip := strings.TrimSpace(m[3]), m[5], m[7]
	lead := m[3][:len(m[3])-len(strings.TrimLeft(m[3], " "))]
	trail := m[3][len(strings.TrimRight(m[3], " ")):]
	return e.street(m[1]) + "," + m[2] + lead + e.cityValue(city, state, zip) + trail + "," + m[4] +
		state + m[6] + e.postalValue(zip, city, state) + m[8]
}
