package engine

import (
	"fmt"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// --- phone -------------------------------------------------------------------

var phoneExtRe = regexp.MustCompile(`(?i)(\s*(?:ext\.?|extension|x)\s*)(\d+)\s*$`)

// phone keeps the punctuation, country code and area code and replaces the
// last seven digits. The mapping is keyed on the digits alone, so the same
// number written as "(312) 555-0199" and "312.555.0199" stays the same number.
func (e *Engine) phone(v string) string {
	main, ext := v, ""
	if m := phoneExtRe.FindStringSubmatchIndex(v); m != nil {
		main = v[:m[0]]
		ext = v[m[0]:m[4]] + e.number(v[m[4]:m[5]]) + v[m[5]:]
	}
	digits := digitsOnly(main)
	n := len(digits)
	if n < 7 {
		return e.scramble("phone:short", main) + ext
	}
	key := digits
	nanp := n == 10 || (n == 11 && digits[0] == '1')
	if n == 11 && digits[0] == '1' {
		key = digits[1:]
	}
	prefix := key[:len(key)-7]
	// The seven subscriber digits are permuted, so that no two numbers can
	// become the same one and nothing has to be remembered. A leading digit
	// stays on its side of what a real number allows: exchanges never start
	// with 0 or 1 in North America, nor with 0 elsewhere.
	lo := 1
	if nanp {
		lo = 2
	}
	vals := digitVals(key[len(key)-7:])
	radices := []int{10 - lo, 10, 10, 10, 10, 10, 10}
	ns, shift := "phone:"+prefix, lo
	if vals[0] < lo {
		radices[0], ns, shift = lo, "phone:odd:"+prefix, 0
	}
	vals[0] -= shift
	out := e.permute(ns, radices, vals)
	out[0] += shift
	mapped := prefix + digitText(out)
	return fillDigits(main, digits[:n-7]+mapped[len(mapped)-7:]) + ext
}

// --- identifiers -------------------------------------------------------------

// ssn produces a structurally valid US Social Security number (no 000, 666 or
// 9xx area, no 00 group, no 0000 serial) in the source's own punctuation.
func (e *Engine) ssn(v string) string {
	digits := digitsOnly(v)
	if len(digits) != 9 {
		return e.scramble("ssn:other", v)
	}
	// A number the rules allow (area 001-899 but not 666, group 01-99,
	// serial 0001-9999) is permuted among the allowed ones; any other stays
	// among the impossible ones. Either way it is a permutation: no two
	// numbers can become the same, and nothing has to be remembered.
	valid := func(d string) (area, group, serial int, ok bool) {
		area, _ = strconv.Atoi(d[:3])
		group, _ = strconv.Atoi(d[3:5])
		serial, _ = strconv.Atoi(d[5:])
		return area, group, serial, area >= 1 && area <= 899 && area != 666 && group >= 1 && serial >= 1
	}
	if area, group, serial, ok := valid(digits); ok {
		if area > 666 {
			area--
		}
		out := e.permute("ssn", []int{898, 99, 9999}, []int{area - 1, group - 1, serial - 1})
		if out[0]++; out[0] >= 666 {
			out[0]++
		}
		return fillDigits(v, fmt.Sprintf("%03d%02d%04d", out[0], out[1]+1, out[2]+1))
	}
	radices := []int{10, 10, 10, 10, 10, 10, 10, 10, 10}
	vals := digitVals(digits)
	for {
		vals = e.permute("ssn:impossible", radices, vals)
		if _, _, _, ok := valid(digitText(vals)); !ok {
			return fillDigits(v, digitText(vals))
		}
	}
}

func digitVals(s string) []int {
	out := make([]int, len(s))
	for i := range s {
		out[i] = int(s[i] - '0')
	}
	return out
}

func digitText(vals []int) string {
	b := make([]byte, len(vals))
	for i, v := range vals {
		b[i] = byte('0' + v)
	}
	return string(b)
}

func luhnCheckDigit(body string) byte {
	sum := 0
	double := true
	for i := len(body) - 1; i >= 0; i-- {
		d := int(body[i] - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return byte('0' + (10-sum%10)%10)
}

func luhnValid(digits string) bool {
	n := len(digits)
	return n >= 2 && luhnCheckDigit(digits[:n-1]) == digits[n-1]
}

// creditCard keeps the issuer prefix (first six digits) and the length, and
// replaces the account digits. A number that passed the Luhn check still
// passes it afterwards; one that failed still fails.
func (e *Engine) creditCard(v string) string {
	digits := digitsOnly(v)
	n := len(digits)
	if n < 12 || n > 19 {
		return e.scramble("card:other", v)
	}
	// The account digits between the issuer prefix and the check digit are
	// permuted, so no two cards can become the same and nothing has to be
	// remembered. The check digit keeps its distance from the right one: a
	// valid number stays valid and an invalid one stays invalid.
	off := (int(digits[n-1]-'0') - int(luhnCheckDigit(digits[:n-1])-'0') + 10) % 10
	vals := digitVals(digits[6 : n-1])
	radices := make([]int, len(vals))
	for i := range radices {
		radices[i] = 10
	}
	body := digits[:6] + digitText(e.permute("card:"+digits[:6], radices, vals))
	check := byte('0' + (int(luhnCheckDigit(body)-'0')+off)%10)
	return fillDigits(v, body+string(check))
}

// uuid remaps the hex digits and keeps the version and variant nibbles, so
// the result is still a UUID of the same version.
func (e *Engine) uuid(v string) string {
	var fixed []int
	if len(v) == 36 {
		fixed = []int{14, 19}
	}
	if out, ok := e.permuteText("uuid", v, true, false, fixed...); ok {
		return out
	}
	return e.scramble("uuid:other", v)
}

// --- network -----------------------------------------------------------------

var ipv4Re = regexp.MustCompile(`^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})(/\d{1,2})?$`)

func looksLikeIPv4(v string) bool { return ipv4Re.MatchString(v) }

// ipv4 keeps an address in the same kind of network: private ranges stay in
// their range, loopback and broadcast are untouched, public stays public.
func (e *Engine) ipv4(v string) string {
	m := ipv4Re.FindStringSubmatch(v)
	if m == nil {
		return e.scramble("ip:other", v)
	}
	var o [4]int
	for i := range o {
		o[i], _ = strconv.Atoi(m[i+1])
		if o[i] > 255 {
			return e.scramble("ip:other", v)
		}
	}
	keep := 0
	switch {
	case o[0] == 127, o[0] == 0, o[0] == 255:
		return v
	case o[0] == 10:
		keep = 1
	case o[0] == 172 && o[1] >= 16 && o[1] <= 31, o[0] == 192 && o[1] == 168, o[0] == 169 && o[1] == 254:
		keep = 2
	}
	addr := strings.Join(m[1:5], ".")
	mapped := e.mapInjective("ipv4", addr, func(r *rand.Rand, _ int) string {
		n := o
		for i := keep; i < 4; i++ {
			n[i] = r.IntN(256)
		}
		for keep == 0 && (n[0] == 0 || n[0] == 10 || n[0] == 127 || n[0] == 169 || n[0] == 172 || n[0] == 192 || n[0] >= 224) {
			n[0] = 1 + r.IntN(223)
		}
		if n[3] == 0 || n[3] == 255 {
			n[3] = 1 + r.IntN(254)
		}
		return fmt.Sprintf("%d.%d.%d.%d", n[0], n[1], n[2], n[3])
	})
	return mapped + m[5]
}

func (e *Engine) ipv6(v string) string {
	lc := strings.ToLower(v)
	if lc == "::1" || lc == "::" {
		return v
	}
	return e.mapInjective("ipv6", lc, func(r *rand.Rand, _ int) string {
		groups := strings.Split(v, ":")
		for i, g := range groups {
			gl := strings.ToLower(g)
			if i == 0 && (strings.HasPrefix(gl, "fe80") || strings.HasPrefix(gl, "fc") || strings.HasPrefix(gl, "fd")) {
				continue
			}
			if strings.ContainsAny(g, "./%") { // embedded IPv4, prefix length or zone
				continue
			}
			groups[i] = scrambleHex(r, g)
		}
		return strings.Join(groups, ":")
	})
}

func (e *Engine) ip(v string) string {
	if strings.Contains(v, ":") {
		return e.ipv6(v)
	}
	return e.ipv4(v)
}

// mac keeps the vendor prefix (first three octets) and remaps the rest.
func (e *Engine) mac(v string) string {
	var fixed []int
	seen := 0
	for i := 0; i < len(v) && seen < 6; i++ {
		c := v[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			seen++
			fixed = append(fixed, i)
		}
	}
	out, ok := e.permuteText("mac", v, true, false, fixed...)
	if !ok {
		return e.scramble("mac:other", v)
	}
	// Mixed-case input: keep each position's case where it is still a letter.
	b := []byte(out)
	for i := range b {
		if i < len(v) && v[i] >= 'a' && v[i] <= 'f' && b[i] >= 'A' && b[i] <= 'F' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

// --- dates -------------------------------------------------------------------

var monthNames = []string{"january", "february", "march", "april", "may", "june", "july",
	"august", "september", "october", "november", "december"}

func monthIndex(name string) int {
	lc := strings.ToLower(strings.TrimSuffix(name, "."))
	if len(lc) < 3 {
		return 0
	}
	for i, m := range monthNames {
		if lc == m || lc == m[:3] || (lc == "sept" && i == 8) {
			return i + 1
		}
	}
	return 0
}

var (
	dateISORe     = regexp.MustCompile(`^(\s*)(\d{4})([-/.])(\d{1,2})([-/.])(\d{1,2})`)
	dateNumericRe = regexp.MustCompile(`^(\s*)(\d{1,2})([-/.])(\d{1,2})([-/.])(\d{4}|\d{2})`)
	dateCompactRe = regexp.MustCompile(`^(\d{4})(\d{2})(\d{2})$`)
	dateMDYRe     = regexp.MustCompile(`^(\s*)([A-Za-z]{3,9}\.?)(\s+)(\d{1,2})(,?\s+)(\d{4})`)
	dateDMYRe     = regexp.MustCompile(`^(\s*)(\d{1,2})([ -])([A-Za-z]{3,9}\.?)([ ,-]+)(\d{4})`)
	epochRe       = regexp.MustCompile(`^\d{10}(\d{3})?$`)
)

func pad(n int, like string) string {
	if len(like) >= 2 {
		return fmt.Sprintf("%0*d", len(like), n)
	}
	return strconv.Itoa(n)
}

func monthLike(m time.Month, like string) string {
	name := m.String()
	dot := ""
	if strings.HasSuffix(like, ".") {
		dot = "."
		like = strings.TrimSuffix(like, ".")
	}
	if len(like) <= 4 && strings.ToLower(like) != "june" && strings.ToLower(like) != "july" || len(like) == 3 {
		name = name[:3]
	}
	return styleLike(like, name) + dot
}

func validDate(y, m, d int) (time.Time, bool) {
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	return t, t.Year() == y && int(t.Month()) == m && t.Day() == d
}

// shiftDateString finds the calendar date inside v, moves it with move, and
// writes it back in the same layout. Anything after the date (time of day,
// zone) is left exactly as it was. ok is false when no date was recognized.
func shiftDateString(v string, dayFirst bool, move func(time.Time) time.Time) (string, bool) {
	if epochRe.MatchString(v) {
		n, _ := strconv.ParseInt(v, 10, 64)
		ms := len(v) == 13
		if ms {
			n /= 1000
		}
		t := time.Unix(n, 0).UTC()
		day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		out := n + int64(move(day).Sub(day).Seconds())
		if ms {
			return strconv.FormatInt(out, 10) + v[10:], true
		}
		return strconv.FormatInt(out, 10), true
	}
	if m := dateCompactRe.FindStringSubmatch(v); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		d, _ := strconv.Atoi(m[3])
		if t, ok := validDate(y, mo, d); ok {
			return move(t).Format("20060102"), true
		}
	}
	if m := dateISORe.FindStringSubmatch(v); m != nil {
		y, _ := strconv.Atoi(m[2])
		mo, _ := strconv.Atoi(m[4])
		d, _ := strconv.Atoi(m[6])
		if t, ok := validDate(y, mo, d); ok {
			n := move(t)
			return m[1] + fmt.Sprintf("%04d", n.Year()) + m[3] + pad(int(n.Month()), m[4]) + m[5] + pad(n.Day(), m[6]) + v[len(m[0]):], true
		}
	}
	if m := dateNumericRe.FindStringSubmatch(v); m != nil {
		a, _ := strconv.Atoi(m[2])
		b, _ := strconv.Atoi(m[4])
		y, _ := strconv.Atoi(m[6])
		short := len(m[6]) == 2
		if short {
			if y < 70 {
				y += 2000
			} else {
				y += 1900
			}
		}
		df := dayFirst || m[3] == "." || a > 12
		mo, d := a, b
		if df {
			mo, d = b, a
		}
		if t, ok := validDate(y, mo, d); ok {
			n := move(t)
			year := fmt.Sprintf("%04d", n.Year())
			if short {
				year = year[2:]
			}
			first, second := pad(int(n.Month()), m[2]), pad(n.Day(), m[4])
			if df {
				first, second = pad(n.Day(), m[2]), pad(int(n.Month()), m[4])
			}
			return m[1] + first + m[3] + second + m[5] + year + v[len(m[0]):], true
		}
	}
	if m := dateMDYRe.FindStringSubmatch(v); m != nil {
		if mo := monthIndex(m[2]); mo > 0 {
			d, _ := strconv.Atoi(m[4])
			y, _ := strconv.Atoi(m[6])
			if t, ok := validDate(y, mo, d); ok {
				n := move(t)
				return m[1] + monthLike(n.Month(), m[2]) + m[3] + pad(n.Day(), m[4]) + m[5] + fmt.Sprintf("%04d", n.Year()) + v[len(m[0]):], true
			}
		}
	}
	if m := dateDMYRe.FindStringSubmatch(v); m != nil {
		if mo := monthIndex(m[4]); mo > 0 {
			d, _ := strconv.Atoi(m[2])
			y, _ := strconv.Atoi(m[6])
			if t, ok := validDate(y, mo, d); ok {
				n := move(t)
				return m[1] + pad(n.Day(), m[2]) + m[3] + monthLike(n.Month(), m[4]) + m[5] + fmt.Sprintf("%04d", n.Year()) + v[len(m[0]):], true
			}
		}
	}
	return v, false
}

// dateDelta is the number of days a row's dates move. Every date column in a
// row shares one delta, which keeps intervals ("shipped three days after
// ordering") and ordering intact.
func (e *Engine) dateDelta(c *Ctx, v string) int {
	max := c.optInt("max_days", 30)
	if max < 1 {
		max = 1
	}
	key := c.Anchor
	if key == "" || c.opt("consistency", "row") == "value" {
		key = v
	}
	r := e.rng("date", key, 0)
	d := 1 + r.IntN(max)
	if r.IntN(2) == 0 {
		d = -d
	}
	return d
}

func (e *Engine) date(c *Ctx, v string) string {
	delta := e.dateDelta(c, v)
	out, ok := shiftDateString(v, c.optBool("day_first", false), func(t time.Time) time.Time {
		return t.AddDate(0, 0, delta)
	})
	if !ok {
		return e.scramble("date:unparsed", v)
	}
	return out
}

// moveBirthDate keeps the year, so ages stay right, and picks another day of
// that year. Everyone born on one day shares the same replacement day.
func (e *Engine) moveBirthDate(t time.Time) time.Time {
	start := time.Date(t.Year(), 1, 1, 0, 0, 0, 0, t.Location())
	days := start.AddDate(1, 0, 0).Sub(start).Hours() / 24
	r := e.rng("dob", t.Format("2006-01-02"), 0)
	off := r.IntN(int(days))
	if off == t.YearDay()-1 {
		off = (off + 1 + r.IntN(int(days)-1)) % int(days)
	}
	n := start.AddDate(0, 0, off)
	return time.Date(n.Year(), n.Month(), n.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), t.Location())
}

func (e *Engine) dateOfBirth(c *Ctx, v string) string {
	out, ok := shiftDateString(v, c.optBool("day_first", false), e.moveBirthDate)
	if !ok {
		return e.scramble("dob:unparsed", v)
	}
	return out
}

// ShiftTime applies a date pattern to a native timestamp value.
func (e *Engine) ShiftTime(c *Ctx, pattern string, t time.Time) time.Time {
	if pattern == "date_of_birth" {
		return e.moveBirthDate(t)
	}
	return t.AddDate(0, 0, e.dateDelta(c, t.Format("2006-01-02")))
}

// --- numbers -----------------------------------------------------------------

var numberRe = regexp.MustCompile(`^(\s*[^\d\s.-]?\s*)(-?)(\d[\d,]*)(\.\d+)?(.*)$`)

// numericNoise moves a number by up to ±percent, keeping the sign, the number
// of decimal places, thousands separators and any currency symbol.
func (e *Engine) numericNoise(c *Ctx, v string) string {
	m := numberRe.FindStringSubmatch(v)
	if m == nil {
		return e.scramble("number:unparsed", v)
	}
	intPart := strings.ReplaceAll(m[3], ",", "")
	f, err := strconv.ParseFloat(intPart+m[4], 64)
	if err != nil {
		return e.scramble("number:unparsed", v)
	}
	pct := float64(c.optInt("percent", 10)) / 100
	r := e.rng("noise", c.Anchor+"\x00"+v, 0)
	f *= 1 + (r.Float64()*2-1)*pct
	decimals := 0
	if m[4] != "" {
		decimals = len(m[4]) - 1
	}
	s := strconv.FormatFloat(f, 'f', decimals, 64)
	if strings.Contains(m[3], ",") {
		whole, frac, _ := strings.Cut(s, ".")
		var b strings.Builder
		for i, ch := range whole {
			if i > 0 && (len(whole)-i)%3 == 0 {
				b.WriteByte(',')
			}
			b.WriteRune(ch)
		}
		s = b.String()
		if frac != "" {
			s += "." + frac
		}
	}
	return m[1] + m[2] + s + m[5]
}

// --- other -------------------------------------------------------------------

func (e *Engine) mask(v string) string {
	var b strings.Builder
	for _, ch := range v {
		if ch == ' ' || ch == '-' || ch == '.' || ch == '@' || ch == '/' || ch == '(' || ch == ')' || ch == ',' {
			b.WriteRune(ch)
		} else {
			b.WriteByte('*')
		}
	}
	return b.String()
}

// token is an opaque keyed digest, for values that only need to stay joinable.
func (e *Engine) token(v string) string {
	const hexdigits = "0123456789abcdef"
	seed := e.seed("token", v, 0)
	n := utf8.RuneCountInString(v)
	if n < 8 {
		n = 8
	}
	if n > 64 {
		n = 64
	}
	out := make([]byte, n)
	for i := range out {
		b := seed[i/2]
		if i%2 == 0 {
			b >>= 4
		}
		out[i] = hexdigits[b&0xf]
	}
	return string(out)
}

// --- free text ---------------------------------------------------------------

var freeTextRe = regexp.MustCompile(strings.Join([]string{
	`(?P<email>[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+)`,
	`(?P<url>https?://[^\s<>"')\]]+)`,
	`(?P<ip>\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b)`,
	`(?P<ssn>\b\d{3}-\d{2}-\d{4}\b)`,
	`(?P<card>\b\d(?:[ -]?\d){12,18}\b)`,
	`(?P<phone>(?:\+\d{1,3}[ .-]?)?(?:\(\d{3}\)[ .-]?|\b\d{3}[ .-])\d{3}[ .-]\d{4}\b)`,
	`(?P<word>\p{L}{2,})`,
}, "|"))

// freeText replaces the identifiers it can recognize inside prose: emails,
// URLs, IP addresses, SSNs, card numbers, phone numbers, and the names found
// in the row's own name columns. It is a best-effort pattern: a name that is
// not in a name column of the same row is not recognized.
func (e *Engine) freeText(c *Ctx, v string) string {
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
	return freeTextRe.ReplaceAllStringFunc(v, func(m string) string {
		idx := freeTextRe.FindStringSubmatchIndex(m)
		group := func(name string) bool {
			i := freeTextRe.SubexpIndex(name)
			return idx != nil && idx[2*i] == 0 && idx[2*i+1] == len(m)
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
			return m
		case group("phone"):
			return e.phone(m)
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
	})
}
