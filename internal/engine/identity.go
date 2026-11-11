package engine

import (
	"math/rand/v2"
	"strings"
	"unicode/utf8"

	"github.com/NerfBlasters/pseudonom/internal/data"
)

// Namespaces. A given name and a family name are each one corpus-wide mapping:
// everyone called "Smith" becomes the same replacement surname, in every
// column and table, whether it appears as a last_name value, inside a full
// name, or as part of an email address.
const (
	nsGiven  = "given"
	nsFamily = "family"
	nsHandle = "handle"
	nsNumber = "number"
	nsDomain = "domain"
)

var nameParticles = set("van", "von", "de", "del", "della", "der", "den", "la", "le", "di", "da",
	"dos", "das", "du", "bin", "ibn", "al", "el", "st", "ter", "ten")

var nameTitles = set("mr", "mrs", "ms", "miss", "mx", "dr", "prof", "sir", "rev", "hon")

var nameSuffixes = set("jr", "sr", "ii", "iii", "iv", "phd", "md", "esq", "dds", "cpa", "rn")

// roleAccounts are mailbox and host words that describe a function rather
// than a person, so they are kept.
var roleAccounts = set("info", "admin", "administrator", "support", "sales", "noreply", "no", "reply",
	"contact", "hello", "billing", "help", "office", "team", "test", "postmaster", "webmaster",
	"abuse", "security", "hr", "jobs", "careers", "marketing", "press", "legal", "accounts",
	"service", "services", "orders", "mail", "newsletter", "donotreply", "root", "user", "guest")

var hostWords = set("laptop", "desktop", "srv", "server", "pc", "ws", "web", "db", "app", "mail",
	"dev", "prod", "test", "stage", "staging", "win", "mac", "linux", "vm", "dc", "www", "smtp",
	"imap", "pop", "api", "cdn", "ftp", "vpn", "ns", "mx", "email", "portal", "shop", "blog",
	"static", "img", "docs", "support", "help", "id", "auth", "login", "sso", "host", "node",
	"lab", "corp", "local", "lan", "internal", "intranet", "office", "printer", "nas", "backup")

// publicDomains are shared mail providers and reserved names. They identify
// nobody, and keeping them preserves the realistic mix of consumer versus
// corporate addresses.
var publicDomains = set("gmail.com", "googlemail.com", "yahoo.com", "yahoo.co.uk", "ymail.com",
	"outlook.com", "hotmail.com", "hotmail.co.uk", "live.com", "msn.com", "icloud.com", "me.com",
	"mac.com", "aol.com", "proton.me", "protonmail.com", "gmx.com", "gmx.de", "mail.com",
	"zoho.com", "fastmail.com", "comcast.net", "verizon.net", "att.net", "sbcglobal.net",
	"example.com", "example.org", "example.net", "localhost", "test.com")

var secondLevelSuffix = set("co", "com", "org", "net", "gov", "ac", "edu", "mil")

func set(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// nameToken maps one name word within a namespace, keeping its length, case
// style and any accented letters.
// nameToken replaces one word of a name. Names repeat a great deal, so the
// answers for the most recently seen spellings are kept: the result is the
// same either way, it is only not worked out again.
func (e *Engine) nameToken(ns string, pool *data.Pool, tok string) string {
	key := ns + "\x00" + tok
	e.mu.Lock()
	out, ok := e.names[key]
	e.mu.Unlock()
	if ok {
		return out
	}
	out = e.nameTokenSlow(ns, pool, tok)
	e.mu.Lock()
	if e.names == nil || len(e.names) >= maxNameCache {
		e.names = map[string]string{}
	}
	e.names[key] = out
	e.mu.Unlock()
	return out
}

// maxNameCache bounds the name cache; when full it is simply started again.
const maxNameCache = 200000

func (e *Engine) nameTokenSlow(ns string, pool *data.Pool, tok string) string {
	cf := fold(tok)
	n := utf8.RuneCountInString(tok)
	if n == 1 {
		out := e.pick(ns+":initial", cf, func(r *rand.Rand) string {
			return string(scrambleRune(r, []rune(cf)[0]))
		})
		return styleLike(tok, out)
	}
	if !isLatin(tok) || !isASCII(cf) {
		return e.mapInjective(ns+":script", tok, func(r *rand.Rand, _ int) string {
			return scrambleString(r, tok)
		})
	}
	alias := e.mapInjective(ns, cf, func(r *rand.Rand, attempt int) string {
		w := poolWord(r, pool, n, attempt)
		if nameParticles[w] {
			return "" // particles are kept verbatim, so they cannot also be aliases
		}
		return w
	})
	if isASCII(tok) {
		return styleLike(tok, alias)
	}
	// The spelling with accents is claimed in its own right. Two names
	// whose plain replacements differ only where an accent lands would
	// otherwise come out alike, and a replacement that differs from the
	// original only there would turn back into the original. The first
	// choice is the plain replacement re-accented, so that Maria and María
	// still correspond; after that, other words are tried.
	lc := strings.ToLower(tok)
	out := e.mapInjective(ns+":accent", lc, func(r *rand.Rand, attempt int) string {
		w := alias
		if attempt > 0 {
			w = poolWord(r, pool, n, attempt)
		}
		return carryAccents(lc, w)
	})
	if strings.EqualFold(out, tok) {
		// Every letter is accented, so nothing else can be made of them.
		return styleLike(tok, alias)
	}
	return styleLike(tok, out)
}

// nameWords maps every word of a name in one namespace, keeping separators
// (spaces, hyphens, apostrophes, periods) and particles such as "van".
func (e *Engine) nameWords(ns string, pool *data.Pool, v string) string {
	var b strings.Builder
	toks := tokenize(v)
	for i, t := range toks {
		switch {
		case t.kind != 'L':
			b.WriteString(t.text)
		case nameParticles[strings.ToLower(t.text)], isElidedPrefix(toks, i):
			b.WriteString(t.text)
		default:
			b.WriteString(e.nameToken(ns, pool, t.text))
		}
	}
	return b.String()
}

// isElidedPrefix reports whether token i is the one-letter prefix of a name
// such as O'Brien or D'Angelo. It is kept, like any other particle.
func isElidedPrefix(toks []token, i int) bool {
	if len([]rune(toks[i].text)) != 1 || i+2 >= len(toks) || toks[i+2].kind != 'L' {
		return false
	}
	sep := toks[i+1].text
	return sep == "'" || sep == "’" || sep == "`"
}

func (e *Engine) givenName(v string) string  { return e.nameWords(nsGiven, e.lists.Given, v) }
func (e *Engine) familyName(v string) string { return e.nameWords(nsFamily, e.lists.Family, v) }

// splitFullName assigns each token of a full name to the given or family
// namespace. It returns one role byte per token: 'g', 'f', or 'k' (keep).
func (e *Engine) splitFullName(toks []token) []byte {
	roles := make([]byte, len(toks))
	var words []int
	for i, t := range toks {
		roles[i] = 'k'
		if t.kind != 'L' {
			continue
		}
		lc := strings.ToLower(t.text)
		if nameTitles[lc] || nameSuffixes[lc] {
			continue
		}
		words = append(words, i)
	}
	if len(words) == 0 {
		return roles
	}
	// "Family, Given Middle"
	for i, t := range toks {
		if t.kind == 'S' && strings.Contains(t.text, ",") && i > words[0] {
			after := false
			for _, w := range words {
				if w > i {
					after = true
				}
			}
			if !after {
				break // the comma only introduces a suffix: "John Smith, Jr."
			}
			for _, w := range words {
				if w < i {
					roles[w] = 'f'
				} else {
					roles[w] = 'g'
				}
			}
			return markParticles(toks, roles)
		}
	}
	if len(words) == 1 {
		w := words[0]
		lc := strings.ToLower(toks[w].text)
		if !e.lists.Given.Has(lc) && e.lists.Family.Has(lc) {
			roles[w] = 'f'
		} else {
			roles[w] = 'g'
		}
		return roles
	}
	for _, w := range words {
		roles[w] = 'g'
	}
	// The family name is the last word, extended leftwards across hyphens
	// ("Smith-Jones") and particles ("van der Berg").
	k := len(words) - 1
	roles[words[k]] = 'f'
	for k > 1 {
		prev, cur := words[k-1], words[k]
		joined := cur-prev == 2 && (strings.TrimSpace(toks[prev+1].text) == "-" || isElidedPrefix(toks, prev))
		if joined || nameParticles[strings.ToLower(toks[prev].text)] {
			roles[prev] = 'f'
			k--
			continue
		}
		break
	}
	return markParticles(toks, roles)
}

func markParticles(toks []token, roles []byte) []byte {
	for i, t := range toks {
		if t.kind == 'L' && roles[i] != 'k' && (nameParticles[strings.ToLower(t.text)] || isElidedPrefix(toks, i)) {
			roles[i] = 'k'
		}
	}
	return roles
}

func (e *Engine) fullName(v string) string {
	toks := tokenize(v)
	roles := e.splitFullName(toks)
	var b strings.Builder
	for i, t := range toks {
		switch roles[i] {
		case 'g':
			b.WriteString(e.nameToken(nsGiven, e.lists.Given, t.text))
		case 'f':
			b.WriteString(e.nameToken(nsFamily, e.lists.Family, t.text))
		default:
			b.WriteString(t.text)
		}
	}
	return b.String()
}

// person is the given/family pair a row is about, as found in its name
// columns. It lets a username or email be rebuilt from the same aliases.
type person struct {
	given, family           string // originals, lower-case, letters only
	givenAlias, familyAlias string // replacements, lower-case, letters only
}

func (e *Engine) rowPerson(c *Ctx) person {
	var p person
	g, okG := c.role(RoleGiven)
	f, okF := c.role(RoleFamily)
	if !okG || !okF {
		if full, ok := c.role(RoleFull); ok {
			toks := tokenize(full)
			roles := e.splitFullName(toks)
			var fam strings.Builder
			for i, t := range toks {
				if roles[i] == 'g' && !okG && g == "" {
					g = t.text
				}
				if roles[i] == 'f' && !okF {
					fam.WriteString(t.text)
				}
			}
			if !okF {
				f = fam.String()
			}
		}
	}
	if w := strings.Fields(g); len(w) > 0 {
		g = w[0]
	}
	// Handles are almost always plain ASCII even when the name is not, so
	// both sides are compared with accents folded away.
	if g = fold(lettersOnly(g)); utf8.RuneCountInString(g) >= 2 && isASCII(g) {
		p.given = g
		p.givenAlias = fold(lettersOnly(e.givenName(g)))
	}
	if fl := fold(lettersOnly(f)); utf8.RuneCountInString(fl) >= 2 && isASCII(fl) {
		p.family = fl
		p.familyAlias = fold(lettersOnly(e.familyName(fold(f))))
	}
	return p
}

// morph rebuilds a handle that is composed from the row's own name, keeping
// its pattern: "jsmith" becomes initial+surname of the replacement person,
// "john.smith84" becomes given.family plus remapped digits, and so on. It
// returns "" when the handle is not built from the name.
func (e *Engine) morph(handle string, p person) string {
	if !isASCII(handle) {
		return ""
	}
	lc := strings.ToLower(handle)
	type part struct {
		src, alias string
	}
	try := func(a, b part) string {
		seps := []string{".", "_", "-", ""}
		if b.src == "" {
			seps = []string{""}
		}
		for _, sep := range seps {
			head := a.src + sep + b.src
			if !strings.HasPrefix(lc, head) {
				continue
			}
			extra := handle[len(head):]
			maxLetters := 2
			if b.src == "" {
				maxLetters = 0
			}
			if !validExtra(extra, maxLetters) {
				continue
			}
			out := styleLike(handle[:len(a.src)], a.alias) + handle[len(a.src):len(a.src)+len(sep)]
			if b.src != "" {
				out += styleLike(handle[len(a.src)+len(sep):len(head)], b.alias)
			}
			return out + e.mapExtra(extra)
		}
		return ""
	}
	g, f := part{p.given, p.givenAlias}, part{p.family, p.familyAlias}
	var gi, fi part
	if g.src != "" {
		gi = part{g.src[:1], g.alias[:1]}
	}
	if f.src != "" {
		fi = part{f.src[:1], f.alias[:1]}
	}
	none := part{}
	for _, form := range [][2]part{{g, f}, {f, g}, {gi, f}, {g, fi}, {f, gi}, {f, none}, {g, none}} {
		if form[0].src == "" {
			continue
		}
		if form[1] != none && form[1].src == "" {
			continue
		}
		if out := try(form[0], form[1]); out != "" {
			return out
		}
	}
	return ""
}

// validExtra bounds what may trail a name inside a handle, so that a short
// name cannot "match" the front of an unrelated word.
func validExtra(extra string, maxLetters int) bool {
	if len(extra) > 12 {
		return false
	}
	letters := 0
	for _, c := range extra {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
			letters++
		case c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return letters <= maxLetters
}

func (e *Engine) mapExtra(extra string) string {
	var b strings.Builder
	for _, t := range tokenize(extra) {
		if t.kind == 'D' {
			b.WriteString(e.number(t.text))
		} else {
			b.WriteString(t.text)
		}
	}
	return b.String()
}

// number remaps a run of digits to another run of the same length. It is a
// permutation, so distinct numbers stay distinct.
func (e *Engine) number(digits string) string {
	out, _ := e.permuteText(nsNumber, digits, false, true)
	return out
}

// handleWord maps one alphabetic word of a username, mailbox or host name.
func (e *Engine) handleWord(word string, p person, keep map[string]bool, preferFamily bool) string {
	lc := strings.ToLower(word)
	n := utf8.RuneCountInString(word)
	switch {
	case keep[lc]:
		return word
	case lc == p.given && p.given != "":
		return styleLike(word, p.givenAlias)
	case lc == p.family && p.family != "":
		return styleLike(word, p.familyAlias)
	case n == 1:
		return styleLike(word, e.pick(nsHandle+":initial", lc, func(r *rand.Rand) string {
			return string(scrambleRune(r, []rune(lc)[0]))
		}))
	case !isASCII(word):
		return e.mapInjective(nsHandle+":script", word, func(r *rand.Rand, _ int) string {
			return scrambleString(r, word)
		})
	case preferFamily && e.lists.Family.Has(lc):
		return e.nameToken(nsFamily, e.lists.Family, word)
	case e.lists.Given.Has(lc):
		return e.nameToken(nsGiven, e.lists.Given, word)
	case e.lists.Family.Has(lc):
		return e.nameToken(nsFamily, e.lists.Family, word)
	}
	return styleLike(word, e.mapInjective(nsHandle, lc, func(r *rand.Rand, _ int) string {
		return synthWord(r, n)
	}))
}

// handle maps a username or mailbox name. viaRow reports whether the result
// was derived from the row's own name columns, in which case it cannot be
// recomputed from the value alone and has to be remembered.
func (e *Engine) handle(v string, p person, keep map[string]bool) (out string, viaRow bool) {
	if out := e.morph(v, p); out != "" {
		return out, true
	}
	toks := tokenize(v)
	words, seen := 0, 0
	for _, t := range toks {
		if t.kind == 'L' {
			words++
		}
	}
	var b strings.Builder
	for _, t := range toks {
		switch t.kind {
		case 'L':
			seen++
			lc := strings.ToLower(t.text)
			if (lc == p.given && p.given != "") || (lc == p.family && p.family != "") {
				viaRow = true
			}
			// In "first.last" the last word is far more likely a surname,
			// even when it also exists as a first name.
			b.WriteString(e.handleWord(t.text, p, keep, words >= 2 && seen == words))
		case 'D':
			b.WriteString(e.number(t.text))
		default:
			b.WriteString(t.text)
		}
	}
	return b.String(), viaRow
}

// unique makes a composed value injective: if the natural result is already
// taken by a different input, digits are appended until it is free.
func (e *Engine) unique(ns, input, natural string, vary func(r *rand.Rand, attempt int) string) string {
	return e.mapInjective(ns, strings.ToLower(input), func(r *rand.Rand, attempt int) string {
		if attempt == 0 {
			return natural
		}
		return vary(r, attempt)
	})
}

// recall returns the replacement already decided for a composed identity.
//
// An email or login is rebuilt from the name columns of the row it sits in.
// The same address in another table, with no name beside it, has nothing to
// be rebuilt from. So the first row-derived answer is remembered and every
// later occurrence, in any table, reuses it. The pipeline reads the tables
// that have name columns before it writes anything, which makes the result
// independent of table order.
func (e *Engine) recall(ns, v string) (string, bool) {
	lc := strings.ToLower(v)
	e.mu.Lock()
	var out string
	var ok bool
	if m := e.memo[ns]; m != nil {
		out, ok = m.get(e.digest(lc), e.check(lc))
	}
	e.mu.Unlock()
	if !ok {
		return "", false
	}
	switch v {
	case strings.ToUpper(v):
		return strings.ToUpper(out), true
	case strings.ToLower(v):
		return strings.ToLower(out), true
	}
	return out, true
}

func (e *Engine) remember(ns, v, out string) {
	lc := strings.ToLower(v)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.memo == nil {
		e.memo = map[string]*memoTable{}
	}
	if e.memo[ns] == nil {
		e.memo[ns] = &memoTable{at: map[uint64]uint64{}}
	}
	e.memo[ns].put(e.digest(lc), e.check(lc), out)
}

func (e *Engine) username(c *Ctx, v string) string {
	if out, ok := e.recall("username", v); ok {
		return out
	}
	natural, viaRow := e.handle(v, e.rowPerson(c), roleAccounts)
	out := e.unique("username", v, natural, func(r *rand.Rand, attempt int) string {
		return natural + randDigits(r, 1+attempt/8)
	})
	if viaRow {
		e.remember("username", v, out)
	}
	return out
}

func (e *Engine) email(c *Ctx, v string) string {
	at := strings.LastIndexByte(v, '@')
	if at <= 0 || at == len(v)-1 {
		return e.scramble("email:malformed", v)
	}
	if out, ok := e.recall("email", v); ok {
		return out
	}
	local, domain := v[:at], v[at+1:]
	tag := ""
	if plus := strings.IndexByte(local, '+'); plus > 0 {
		local, tag = local[:plus], local[plus:]
	}
	newLocal, viaRow := e.handle(local, e.rowPerson(c), roleAccounts)
	if tag != "" {
		t, _ := e.handle(tag[1:], person{}, roleAccounts)
		newLocal += "+" + t
	}
	newDomain := e.domainName(domain, c.optBool("preserve_public_domains", true))
	natural := newLocal + "@" + newDomain
	out := e.unique("email", v, natural, func(r *rand.Rand, attempt int) string {
		return newLocal + randDigits(r, 1+attempt/8) + "@" + newDomain
	})
	if viaRow {
		e.remember("email", v, out)
	}
	return out
}

// domainName maps a DNS name. The public suffix is kept (".com", ".co.uk"),
// the registrable label is mapped injectively, and sub-domain labels are kept
// when they are generic ("www", "mail") and mapped otherwise.
func (e *Engine) domainName(v string, keepPublic bool) string {
	lc := strings.ToLower(strings.TrimSuffix(v, "."))
	if keepPublic && publicDomains[lc] {
		return v
	}
	labels := strings.Split(v, ".")
	n := len(labels)
	if n == 1 {
		return e.hostLabel(v, person{})
	}
	suffix := 1
	if n >= 3 && len(labels[n-1]) == 2 && secondLevelSuffix[strings.ToLower(labels[n-2])] {
		suffix = 2
	}
	if labels[n-1] == "" { // trailing dot
		suffix++
	}
	stem := n - suffix - 1
	if stem < 0 {
		return v
	}
	for i := 0; i < stem; i++ {
		labels[i] = e.hostLabel(labels[i], person{})
	}
	labels[stem] = e.domainStem(labels[stem])
	return strings.Join(labels, ".")
}

func (e *Engine) domainStem(label string) string {
	if strings.HasPrefix(strings.ToLower(label), "xn--") {
		return label[:4] + e.scramble(nsDomain+":idn", label[4:])
	}
	var b strings.Builder
	for _, t := range tokenize(label) {
		switch t.kind {
		case 'L':
			n := utf8.RuneCountInString(t.text)
			lc := strings.ToLower(t.text)
			if !isASCII(t.text) {
				b.WriteString(e.scramble(nsDomain+":script", t.text))
				continue
			}
			alias := e.mapInjective(nsDomain, lc, func(r *rand.Rand, attempt int) string {
				return poolWord(r, e.lists.Compounds, n, attempt)
			})
			b.WriteString(styleLike(t.text, alias))
		case 'D':
			b.WriteString(e.number(t.text))
		default:
			b.WriteString(t.text)
		}
	}
	return b.String()
}

// hostLabel maps a machine name or sub-domain label such as "LAPTOP-JSMITH01".
func (e *Engine) hostLabel(label string, p person) string {
	if out := e.morph(label, p); out != "" {
		return out
	}
	var b strings.Builder
	for _, t := range tokenize(label) {
		switch t.kind {
		case 'L':
			if out := e.morph(t.text, p); out != "" {
				b.WriteString(out)
			} else {
				b.WriteString(e.handleWord(t.text, p, hostWords, false))
			}
		case 'D':
			b.WriteString(e.number(t.text))
		default:
			b.WriteString(t.text)
		}
	}
	return b.String()
}

func (e *Engine) hostname(c *Ctx, v string) string {
	if out, ok := e.recall("hostname", v); ok {
		return out
	}
	p := e.rowPerson(c)
	out := e.hostnameWith(p, v)
	if p.given != "" || p.family != "" {
		if out != e.hostnameWith(person{}, v) {
			e.remember("hostname", v, out)
		}
	}
	return out
}

func (e *Engine) hostnameWith(p person, v string) string {
	if strings.Contains(v, ".") {
		if looksLikeIPv4(v) {
			return e.ipv4(v)
		}
		labels := strings.SplitN(v, ".", 2)
		// host.domain.tld: the first label is a machine, the rest a domain.
		if strings.Contains(labels[1], ".") {
			return e.hostLabel(labels[0], p) + "." + e.domainName(labels[1], false)
		}
		return e.domainName(v, false)
	}
	return e.hostLabel(v, p)
}

// url maps the host of a URL and scrambles credentials and query values. The
// path is kept, because it usually carries routing rather than identity; use
// the scramble pattern for URLs whose paths embed personal data.
func (e *Engine) url(v string) string {
	rest := v
	scheme := ""
	if i := strings.Index(rest, "://"); i > 0 {
		scheme, rest = rest[:i+3], rest[i+3:]
	}
	end := strings.IndexAny(rest, "/?#")
	authority, tail := rest, ""
	if end >= 0 {
		authority, tail = rest[:end], rest[end:]
	}
	userinfo := ""
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		userinfo, authority = e.scramble("url:userinfo", authority[:at])+"@", authority[at+1:]
	}
	host, port := authority, ""
	if colon := strings.LastIndexByte(authority, ':'); colon >= 0 && !strings.Contains(authority[colon:], "]") {
		host, port = authority[:colon], authority[colon:]
	}
	switch {
	case looksLikeIPv4(host):
		host = e.ipv4(host)
	case strings.HasPrefix(host, "["):
		host = "[" + e.ipv6(strings.Trim(host, "[]")) + "]"
	default:
		host = e.domainName(host, true)
	}
	if q := strings.IndexByte(tail, '?'); q >= 0 {
		path, query := tail[:q], tail[q+1:]
		frag := ""
		if h := strings.IndexByte(query, '#'); h >= 0 {
			query, frag = query[:h], query[h:]
		}
		pairs := strings.Split(query, "&")
		for i, kv := range pairs {
			if eq := strings.IndexByte(kv, '='); eq >= 0 {
				pairs[i] = kv[:eq+1] + e.scramble("url:query", kv[eq+1:])
			}
		}
		tail = path + "?" + strings.Join(pairs, "&") + frag
	}
	return scheme + userinfo + host + port + tail
}

var companySuffixes = set("inc", "incorporated", "llc", "ltd", "limited", "corp", "corporation",
	"co", "company", "gmbh", "ag", "sa", "srl", "bv", "nv", "plc", "pty", "lp", "llp", "pllc",
	"group", "holdings", "and", "of", "the", "for", "associates", "partners", "sons",
	"international", "global", "enterprises", "industries", "solutions", "services", "systems",
	"technologies", "consulting", "foundation", "trust", "bank", "university", "college")

// company maps the distinctive words of an organization name and keeps legal
// suffixes and generic words, so "Acme Widgets, Inc." keeps its shape.
func (e *Engine) company(v string) string {
	var b strings.Builder
	for _, t := range tokenize(v) {
		switch t.kind {
		case 'L':
			lc := strings.ToLower(t.text)
			n := utf8.RuneCountInString(t.text)
			switch {
			case companySuffixes[lc]:
				b.WriteString(t.text)
			case n == 1:
				b.WriteString(e.scramble("company:initial", t.text))
			case !foldsToASCII(t.text):
				b.WriteString(e.scramble("company:script", t.text))
			default:
				alias := e.mapInjective("company", fold(t.text), func(r *rand.Rand, attempt int) string {
					return poolWord(r, e.lists.Compounds, n, attempt)
				})
				b.WriteString(styled(t.text, alias))
			}
		case 'D':
			b.WriteString(e.number(t.text))
		default:
			b.WriteString(t.text)
		}
	}
	return b.String()
}

// scramble is the generic format-preserving mapping: every letter becomes a
// letter of the same case and script, every digit a digit, and everything else
// stays where it is. ASCII values go through a keyed permutation, so distinct
// values always stay distinct; values with other scripts are replaced
// character by character and checked for uniqueness instead.
func (e *Engine) scramble(ns, v string) string {
	if out, ok := e.permuteText(ns, v, false, true); ok {
		return out
	}
	return e.mapInjective(ns, v, func(r *rand.Rand, _ int) string {
		return scrambleString(r, v)
	})
}
