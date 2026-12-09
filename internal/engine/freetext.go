package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// RoleEntities binds the column that lists a row's sensitive strings, for
// free_text to find in the row's prose.
const RoleEntities = "entities"

// RoleOptioner is implemented by records that can also report the config
// options of the column bound to a role. free_text uses it to read the
// entities column's options, so the text and the list are mapped alike.
type RoleOptioner interface {
	RoleOptions(group, role string) map[string]string
}

// Optional detectors for free_text. Each is off by default so that existing
// configs keep producing exactly the same output.
const (
	ftDates = 1 << iota
	ftPhones
	ftIDs
	ftAll = ftDates | ftPhones | ftIDs
)

const monthAlt = `(?i:jan(?:uary)?|feb(?:ruary)?|mar(?:ch)?|apr(?:il)?|may|june?|july?|aug(?:ust)?|sep(?:t(?:ember)?)?|oct(?:ober)?|nov(?:ember)?|dec(?:ember)?)\.?`

// The alternatives are tried in order at each position, so the specific ones
// come before the generic word.
func freeTextPattern(flags int) *regexp.Regexp {
	parts := []string{
		`(?P<email>[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+)`,
		`(?P<url>https?://[^\s<>"')\]]+)`,
		`(?P<ip>\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b)`,
		`(?P<ssn>\b\d{3}-\d{2}-\d{4}\b)`,
		`(?P<card>\b\d(?:[ -]?\d){12,18}\b)`,
		`(?P<phone>(?:\+\d{1,3}[ .-]?)?(?:\(\d{3}\)[ .-]?|\b\d{3}[ .-])\d{3}[ .-]\d{4}\b)`,
	}
	if flags&ftDates != 0 {
		parts = append(parts, `(?P<date>\b(?:\d{4}[-/.]\d{1,2}[-/.]\d{1,2}|\d{1,2}[-/.]\d{1,2}[-/.](?:\d{4}|\d{2})|`+
			monthAlt+`\s+\d{1,2}(?:st|nd|rd|th)?,?\s+\d{4}|`+
			`\d{1,2}(?:st|nd|rd|th)?(?:\s+day)?\s+(?:of\s+)?`+monthAlt+`,?\s+\d{4})\b)`)
	}
	if flags&ftPhones != 0 {
		parts = append(parts, `(?P<intl>(?:\+\d{1,3}[ .-]?(?:\(\d{1,5}\)[ .-]?)?|\(0\d{1,5}\)[ .-]?)\d{1,5}(?:[ .-]?\d{2,5}){1,5}\b)`)
	}
	if flags&ftIDs != 0 {
		parts = append(parts, `(?P<id>\b[A-Za-z]*\d[A-Za-z0-9]*(?:[-/][A-Za-z0-9]+)*\b)`)
	}
	parts = append(parts, `(?P<word>\p{L}{2,})`)
	return regexp.MustCompile(strings.Join(parts, "|"))
}

var freeTextRes = func() [ftAll + 1]*regexp.Regexp {
	var out [ftAll + 1]*regexp.Regexp
	for f := range out {
		out[f] = freeTextPattern(f)
	}
	return out
}()

func freeTextFlags(c *Ctx) int {
	f := 0
	if c.optBool("dates", false) {
		f |= ftDates
	}
	if c.optBool("international_phones", false) {
		f |= ftPhones
	}
	if c.optBool("ids", false) {
		f |= ftIDs
	}
	return f
}

// freeText replaces the identifiers it can recognize inside prose: emails,
// URLs, IP addresses, SSNs, card and phone numbers, the names found in the
// row's own name columns, every string listed in the row's entities column,
// and, when enabled, dates, international phone numbers and ID-like tokens.
// A name that is in neither a name column nor the entity list is not
// recognized.
//
// Detectors and entities are resolved against the original text in one pass:
// a listed string may not cut into an email, URL, number or date that a
// detector recognizes (it would leave part of it behind) unless it covers
// the whole of it.
func (e *Engine) freeText(c *Ctx, v string) string {
	re, handle := e.freeTextReplacer(c)
	var m *entityMatcher
	if list, ok := c.role(RoleEntities); ok {
		var opts map[string]string
		if ro, ok := c.Rec.(RoleOptioner); ok {
			opts = ro.RoleOptions(c.Group, RoleEntities)
		}
		m = newEntityMatcher(e.entityPairs(c, entityList(list), (&Ctx{Options: opts}).optBool("scramble_unrecognized", false)))
	}
	if m == nil {
		// Without an entity list this is exactly the replacement free_text
		// has always made.
		return re.ReplaceAllStringFunc(v, handle)
	}
	matches := re.FindAllStringSubmatchIndex(v, -1)
	word := 2 * re.SubexpIndex("word")
	isWord := func(mt []int) bool { return mt[word] >= 0 }
	var b strings.Builder
	k := 0 // next match not yet behind i
	for i := 0; i < len(v); {
		for k < len(matches) && matches[k][1] <= i {
			k++
		}
		// An entity may start here unless i is inside a detected match.
		inside := k < len(matches) && matches[k][0] < i && !isWord(matches[k])
		if !inside {
			if repl, end, ok := m.at(v, i); ok {
				fits := true
				for j := k; j < len(matches) && matches[j][0] < end; j++ {
					if !isWord(matches[j]) && matches[j][1] > end {
						fits = false
						break
					}
				}
				if fits {
					b.WriteString(repl)
					i = end
					continue
				}
			}
		}
		if k < len(matches) && matches[k][0] == i {
			b.WriteString(handle(v[matches[k][0]:matches[k][1]]))
			i = matches[k][1]
			continue
		}
		_, size := utf8.DecodeRuneInString(v[i:])
		b.WriteString(v[i : i+size])
		i += size
	}
	return b.String()
}

// freeTextReplacer returns the detector pattern for one value's context and
// the function that replaces one of its matches.
func (e *Engine) freeTextReplacer(c *Ctx) (*regexp.Regexp, func(string) string) {
	flags := freeTextFlags(c)
	re := freeTextRes[flags]
	p := e.rowPerson(c)
	names := map[string]string{}
	add := func(orig string, mapper func(string) string) {
		for _, t := range tokenize(orig) {
			lc := strings.ToLower(t.text)
			if t.kind == 'L' && utf8.RuneCountInString(lc) >= 2 && !nameParticles[lc] && !nameTitles[lc] && !nameSuffixes[lc] {
				names[lc] = strings.ToLower(mapper(t.text))
			}
		}
	}
	if g, ok := c.role(RoleGiven); ok {
		add(g, e.givenName)
	}
	if f, ok := c.role(RoleFamily); ok {
		add(f, e.familyName)
	}
	if full, ok := c.role(RoleFull); ok {
		toks := tokenize(full)
		roles := e.splitFullName(toks)
		for i, t := range toks {
			switch roles[i] {
			case 'g':
				add(t.text, e.givenName)
			case 'f':
				add(t.text, e.familyName)
			}
		}
	}
	sub := c.child()
	return re, func(m string) string {
		idx := re.FindStringSubmatchIndex(m)
		group := func(name string) bool {
			i := re.SubexpIndex(name)
			return i > 0 && idx != nil && idx[2*i] == 0 && idx[2*i+1] == len(m)
		}
		switch {
		case group("email"):
			return e.email(sub, m)
		case group("url"):
			return e.url(m)
		case group("ip"):
			return e.ipv4(m)
		case group("ssn"):
			return e.ssn(m)
		case group("card"):
			if luhnValid(digitsOnly(m)) {
				return e.creditCard(m)
			}
			if flags&ftIDs != 0 {
				return e.scramble("free_text:id", m)
			}
			return m
		case group("phone"):
			return e.phone(m)
		case group("date"):
			return e.proseDate(sub, m)
		case group("intl"):
			if n := len(digitsOnly(m)); n >= 8 && n <= 15 {
				return e.phone(m)
			}
			return m
		case group("id"):
			if len(m) >= 6 && len(digitsOnly(m)) >= 4 {
				return e.scramble("free_text:id", m)
			}
			return m
		case group("word"):
			lc := strings.ToLower(m)
			if alias, ok := names[lc]; ok {
				return styleLike(m, alias)
			}
			if lc == p.given && p.given != "" {
				return styleLike(m, p.givenAlias)
			}
		}
		return m
	}
}

// --- dates in prose ----------------------------------------------------------

var proseDateRe = regexp.MustCompile(`^(\d{1,2})(st|nd|rd|th)?((?:\s+day)?\s+(?:of\s+)?)(` + monthAlt + `)(,?\s+)(\d{4})$|^(` + monthAlt + `)(\s+)(\d{1,2})(st|nd|rd|th)?(,?\s+)(\d{4})$`)

func ordinal(d int, like string) string {
	if like == "" {
		return ""
	}
	suffix := "th"
	if d%100 < 11 || d%100 > 13 {
		switch d % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return styleLike(like, suffix)
}

// proseDate moves a date found inside text by the row's date shift, so it
// keeps its distance from the row's date columns, and writes it back in the
// same layout. A string that is not a valid date is left alone.
func (e *Engine) proseDate(c *Ctx, m string) string {
	delta := e.dateDelta(c, m)
	move := func(y, mo, d int) (int, int, int, bool) {
		t, ok := validDate(y, mo, d)
		if !ok {
			return 0, 0, 0, false
		}
		n := t.AddDate(0, 0, delta)
		return n.Year(), int(n.Month()), n.Day(), true
	}
	if g := proseDateRe.FindStringSubmatch(m); g != nil {
		atoi := func(s string) int { n, _ := strconv.Atoi(s); return n }
		if g[1] != "" { // 4th of March 2020
			mo := monthIndex(g[4])
			if y, mo2, d, ok := move(atoi(g[6]), mo, atoi(g[1])); ok && mo > 0 {
				return pad(d, g[1]) + ordinal(d, g[2]) + g[3] + monthLike(time.Month(mo2), g[4]) + g[5] + fmt.Sprintf("%04d", y)
			}
			return m
		}
		mo := monthIndex(g[7]) // March 4th, 2020
		if y, mo2, d, ok := move(atoi(g[12]), mo, atoi(g[9])); ok && mo > 0 {
			return monthLike(time.Month(mo2), g[7]) + g[8] + pad(d, g[9]) + ordinal(d, g[10]) + g[11] + fmt.Sprintf("%04d", y)
		}
		return m
	}
	out, ok := shiftDateString(m, c.optBool("day_first", false), func(t time.Time) time.Time { return t.AddDate(0, 0, delta) })
	if !ok {
		return m
	}
	return out
}

// --- entity lists ------------------------------------------------------------

type entityPair struct{ orig, repl string }

// decodeJSONDoc decodes a whole JSON object or array. Numbers are kept as
// json.Number, so a value too large for float64 (1e400) does not make a valid
// document look like plain text.
func decodeJSONDoc(s string) (any, bool) {
	if !strings.HasPrefix(s, "{") && !strings.HasPrefix(s, "[") {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var doc any
	if dec.Decode(&doc) != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false // trailing content: not one JSON document
	}
	return doc, true
}

// entityList reads the sensitive strings of an entities value: the keys of a
// JSON object, the strings of a JSON array, or one entry per line or per
// semicolon. Entries shorter than two characters are ignored.
func entityList(v string) []string {
	var raw []string
	trimmed := strings.TrimSpace(v)
	var walk func(x any)
	walk = func(x any) {
		switch t := x.(type) {
		case string:
			raw = append(raw, t)
		case []any:
			for _, y := range t {
				walk(y)
			}
		case map[string]any:
			for k := range t {
				raw = append(raw, k)
			}
		}
	}
	if doc, ok := decodeJSONDoc(trimmed); ok {
		walk(doc)
	} else {
		raw = strings.FieldsFunc(v, func(r rune) bool { return r == '\n' || r == ';' })
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range raw {
		s = strings.TrimSpace(s)
		if utf8.RuneCountInString(s) < 2 || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	// Longest first, so "Maria Hernandez" wins over "Maria"; then by text,
	// so the order never depends on map iteration.
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

var (
	entityEmailRe   = regexp.MustCompile(`^[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+$`)
	entityPhoneRe   = regexp.MustCompile(`^\+?[\d\s().-]+$`)
	entityAddressRe = regexp.MustCompile(`^\d{1,6}[A-Za-z]?(?:[-/][0-9A-Za-z]+)?[\s,]+\p{Lu}`)
	entityDateRe    = regexp.MustCompile(`^(?:\d{4}[-/.]\d{1,2}[-/.]\d{1,2}|\d{1,2}[-/.]\d{1,2}[-/.](?:\d{4}|\d{2})|` +
		monthAlt + `\s+\d{1,2}(?:st|nd|rd|th)?,?\s+\d{4}|\d{1,2}(?:st|nd|rd|th)?(?:\s+day)?\s+(?:of\s+)?` + monthAlt + `,?\s+\d{4})$`)
)

// entityPairs decides the replacement of every listed string. The same
// string always gets the same replacement, wherever it occurs.
//
// Names, places and organizations written as one to four capitalized words
// become realistic names, word by word: a word takes the first- or last-name
// role it has in the row's fuller names, so "Quarrington" on its own maps
// like the "Quarrington" of "Brennagh Quarrington", and known names map like
// name columns. Emails, URLs, IPs, dates, phone numbers and street addresses
// use their own patterns; identifiers keep their letters and get new digits.
// Anything else (a condition, a role, a description) is kept, so the text
// keeps its meaning, unless scrambleOther is set.
func (e *Engine) entityPairs(c *Ctx, list []string, scrambleOther bool) []entityPair {
	sub := c.child()
	roles := map[string]byte{}
	for _, s := range list { // longest first, so full names come first
		if !capitalizedWords(s) {
			continue
		}
		toks := tokenize(s)
		r := e.splitFullName(toks)
		words := 0
		for _, t := range toks {
			if t.kind == 'L' {
				words++
			}
		}
		for i, t := range toks {
			lc := strings.ToLower(t.text)
			if words > 1 && t.kind == 'L' && (r[i] == 'g' || r[i] == 'f') && roles[lc] == 0 {
				roles[lc] = r[i]
			}
		}
	}
	out := make([]entityPair, 0, len(list))
	for _, s := range list {
		out = append(out, entityPair{s, e.entity(sub, s, roles, scrambleOther)})
	}
	return out
}

func (e *Engine) entity(c *Ctx, s string, roles map[string]byte, scrambleOther bool) string {
	digits, letters := 0, 0
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case unicode.IsLetter(r):
			letters++
		}
	}
	newDigits := func() string {
		if scrambleOther {
			return e.scramble("entity", s)
		}
		return fillDigits(s, e.number(digitsOnly(s)))
	}
	switch {
	case entityEmailRe.MatchString(s):
		return e.email(c, s)
	case strings.Contains(s, "@"):
		// Contact details in a form the email pattern does not parse
		// (spaces, non-ASCII, "name @ host"): still replaced, keeping shape.
		return e.scramble("entity", s)
	case strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://"):
		return e.url(s)
	case looksLikeIPv4(s):
		return e.ipv4(s)
	case entityDateRe.MatchString(s):
		if out := e.proseDate(c, s); out != s {
			return out
		}
		return newDigits() // looks like a date but is not a valid one
	case digits >= 7 && entityPhoneRe.MatchString(s):
		return e.phone(s)
	case entityAddressRe.MatchString(s):
		return e.street(s)
	case digits >= 4 || digits >= 2 && 2*digits >= letters:
		return newDigits()
	case capitalizedWords(s):
		return e.entityName(s, roles)
	case scrambleOther:
		return e.scramble("entity", s)
	}
	return s
}

// capitalizedWords reports whether s is one to four words that each start
// with a capital letter (particles such as "van" aside), joined by spaces,
// dashes, apostrophes, periods, commas, "&", brackets or quotes: a name, place or
// organization rather than a phrase.
func capitalizedWords(s string) bool {
	words := 0
	for _, t := range tokenize(s) {
		switch t.kind {
		case 'D':
			return false
		case 'S':
			for _, r := range t.text {
				if !unicode.IsSpace(r) && !unicode.Is(unicode.Pd, r) && !strings.ContainsRune("'’.,&()\"“”‘", r) {
					return false
				}
			}
		case 'L':
			r, _ := utf8.DecodeRuneInString(t.text)
			lc := strings.ToLower(t.text)
			if !unicode.IsUpper(r) && !nameParticles[lc] {
				return false
			}
			words++
		}
	}
	return words >= 1 && words <= 4
}

// entityName maps a capitalized entity to a realistic name, word by word.
// Titles, suffixes and particles are kept.
func (e *Engine) entityName(s string, roles map[string]byte) string {
	toks := tokenize(s)
	split := e.splitFullName(toks)
	var b strings.Builder
	for i, t := range toks {
		lc := strings.ToLower(t.text)
		role := split[i]
		if r, ok := roles[lc]; ok && role != 'k' {
			role = r
		}
		switch {
		case t.kind != 'L' || role == 'k' || nameTitles[lc] || nameSuffixes[lc]:
			b.WriteString(t.text)
		case role == 'f':
			b.WriteString(e.nameToken(nsFamily, e.lists.Family, t.text))
		default:
			b.WriteString(e.nameToken(nsGiven, e.lists.Given, t.text))
		}
	}
	return b.String()
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// entityMatcher finds listed strings in text. Entries are indexed by their
// first two bytes, so a scan costs one lookup per position plus the entries
// that share that start, not one pass per entry.
type entityMatcher struct {
	byPrefix map[string][]entityPair // longest first within a bucket
}

func newEntityMatcher(pairs []entityPair) *entityMatcher {
	m := &entityMatcher{byPrefix: map[string][]entityPair{}}
	for _, p := range pairs {
		// An entry that maps to itself is not replaced, and must not shield
		// a shorter entry inside it either.
		if p.orig == p.repl || len(p.orig) < 2 {
			continue
		}
		k := p.orig[:2]
		m.byPrefix[k] = append(m.byPrefix[k], p)
	}
	for _, list := range m.byPrefix {
		sort.SliceStable(list, func(i, j int) bool { return len(list[i].orig) > len(list[j].orig) })
	}
	return m
}

// at returns the longest listed string that starts at v[i:], is not part of a
// longer word or number, and its replacement.
func (m *entityMatcher) at(v string, i int) (repl string, end int, ok bool) {
	if i+2 > len(v) {
		return "", 0, false
	}
	list := m.byPrefix[v[i:i+2]]
	if len(list) == 0 {
		return "", 0, false
	}
	before, _ := utf8.DecodeLastRuneInString(v[:i])
	for _, p := range list {
		if !strings.HasPrefix(v[i:], p.orig) {
			continue
		}
		e := i + len(p.orig)
		first, _ := utf8.DecodeRuneInString(p.orig)
		last, _ := utf8.DecodeLastRuneInString(p.orig)
		after, _ := utf8.DecodeRuneInString(v[e:])
		if i > 0 && isWordRune(first) && isWordRune(before) || e < len(v) && isWordRune(last) && isWordRune(after) {
			continue
		}
		return p.repl, e, true
	}
	return "", 0, false
}

// replace substitutes every listed string in s, leftmost and longest first.
func (m *entityMatcher) replace(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if repl, end, ok := m.at(s, i); ok {
			b.WriteString(repl)
			i = end
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

// entities rewrites an entity list column with the same replacements
// free_text uses, so the list stays consistent with the text. A JSON
// document is decoded and written back: listed strings are replaced in
// decoded keys and string values, whatever escapes spelled them, while
// numbers, booleans and null are kept as they were. Whitespace and escape
// style follow Go's encoder afterwards. Two keys of one object that would
// end up the same keep apart: the later one becomes an opaque token.
func (e *Engine) entities(c *Ctx, v string) string {
	m := newEntityMatcher(e.entityPairs(c, entityList(v), c.optBool("scramble_unrecognized", false)))
	trimmed := strings.TrimSpace(v)
	if _, ok := decodeJSONDoc(trimmed); ok {
		if out, ok := e.rewriteJSON(trimmed, m); ok {
			return out
		}
	}
	return m.replace(v)
}

func (e *Engine) rewriteJSON(v string, m *entityMatcher) (string, bool) {
	dec := json.NewDecoder(strings.NewReader(v))
	dec.UseNumber()
	type frame struct {
		object, key bool // key: the next token is an object key
		n           int
		keys        map[string]bool
	}
	var stack []*frame
	var b strings.Builder
	str := func(s string) {
		var sb strings.Builder
		enc := json.NewEncoder(&sb)
		enc.SetEscapeHTML(false)
		enc.Encode(s)
		b.WriteString(strings.TrimSuffix(sb.String(), "\n"))
	}
	// before writes the separator a value needs in its container.
	before := func() {
		if len(stack) == 0 {
			return
		}
		f := stack[len(stack)-1]
		if f.object {
			b.WriteByte(':')
			f.key = true
			return
		}
		if f.n > 0 {
			b.WriteByte(',')
		}
		f.n++
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", false
		}
		if len(stack) > 0 {
			if f := stack[len(stack)-1]; f.object && f.key {
				if d, ok := tok.(json.Delim); ok && d == '}' {
					stack = stack[:len(stack)-1]
					b.WriteByte('}')
					continue
				}
				k, ok := tok.(string)
				if !ok {
					return "", false
				}
				if f.n > 0 {
					b.WriteByte(',')
				}
				f.n++
				nk := m.replace(k)
				for attempt := 0; f.keys[nk]; attempt++ {
					nk = e.token(fmt.Sprintf("%s#%d", k, attempt))
				}
				f.keys[nk] = true
				str(nk)
				f.key = false
				continue
			}
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{', '[':
				before()
				b.WriteRune(rune(t))
				stack = append(stack, &frame{object: t == '{', key: t == '{', keys: map[string]bool{}})
			case '}', ']':
				stack = stack[:len(stack)-1]
				b.WriteRune(rune(t))
			}
		case string:
			before()
			str(m.replace(t))
		case json.Number:
			before()
			b.WriteString(t.String())
		case bool:
			before()
			if t {
				b.WriteString("true")
			} else {
				b.WriteString("false")
			}
		case nil:
			before()
			b.WriteString("null")
		}
	}
	return b.String(), true
}
