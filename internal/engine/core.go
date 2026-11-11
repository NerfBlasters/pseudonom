// Package engine implements the pseudonymization patterns.
//
// Every replacement is derived from HMAC-SHA256(key, namespace, input), so a
// given key maps the same input to the same output in every table, file and
// run. That is what keeps joins, foreign keys and "these two customers share a
// surname" relationships intact after sanitizing. Mappings that must stay
// distinct (emails, usernames, names, phone numbers, ...) are additionally
// kept injective within a run: two different inputs never share an output.
package engine

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"math/bits"
	"math/rand/v2"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/NerfBlasters/pseudonom/internal/data"
)

// maxAttempts bounds the search for an unclaimed output. Generators widen
// their output space as the attempt number grows, so reaching the bound means
// the input space is genuinely larger than the output space (for example a
// one-character value); the collision is then accepted and counted.
const maxAttempts = 48

// claim identifies a value in the engine's tables by a 64-bit keyed hash
// (SipHash) rather than by the value itself. With ten million values the
// chance that any two share a hash by accident is about three in a million;
// if it happens, one value gets its second-choice replacement or, at worst,
// shares one. It cannot be made to happen without the key.
type claim = uint64

// Engine is a keyed, deterministic value mapper. It is safe for concurrent use.
type Engine struct {
	key   []byte
	lists *data.Lists
	macs  sync.Pool
	fpe   fpeKeys

	mu     sync.Mutex
	owners map[string]map[claim]claim
	salt   [4]uint64 // keys the hashes behind claims: two for digest, two for check
	subs   map[string]*Engine
	memo   map[string]*memoTable
	names  map[string]string // see nameToken

	// Collisions counts values for which no unclaimed output was found.
	Collisions int64
}

// New returns an engine for the given secret key.
func New(key []byte) *Engine { return NewWithLists(key, nil) }

// NewWithLists returns an engine that draws its replacement words from lists
// rather than the built-in ones. The lists are part of the mapping: the same
// key with different lists gives different replacements.
func NewWithLists(key []byte, lists *data.Lists) *Engine {
	if lists == nil {
		lists = data.DefaultLists()
	}
	e := &Engine{key: append([]byte(nil), key...), lists: lists, owners: map[string]map[claim]claim{}}
	s := e.seed("claims", "", 0)
	for i := range e.salt {
		e.salt[i] = binary.LittleEndian.Uint64(s[8*i:])
	}
	return e
}

// keyed returns a keyed HMAC ready for writing. Keying one costs two hash
// blocks, as much as the message itself usually does, so they are reused:
// after its first Reset an HMAC restores its keyed state without hashing.
// Hand it back with e.macs.Put when done.
func (e *Engine) keyed() hash.Hash {
	if m, ok := e.macs.Get().(hash.Hash); ok {
		m.Reset()
		return m
	}
	return hmac.New(sha256.New, e.key)
}

func (e *Engine) seed(ns, input string, attempt int) [32]byte {
	m := e.keyed()
	defer e.macs.Put(m)
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(attempt))
	m.Write([]byte(ns))
	m.Write([]byte{0})
	m.Write([]byte(input))
	m.Write([]byte{0})
	m.Write(n[:])
	var out [32]byte
	m.Sum(out[:0])
	return out
}

func (e *Engine) rng(ns, input string, attempt int) *rand.Rand {
	return rand.New(rand.NewChaCha8(e.seed(ns, input, attempt)))
}

// digest hashes a value for the claim tables. The hash is keyed with the
// secret key, so it is the same from run to run, and nobody who lacks the
// key can construct two values that share one.
func (e *Engine) digest(s string) claim { return siphash(e.salt[0], e.salt[1], s) }

// check is a second, independently keyed hash of a value; see memoTable.
func (e *Engine) check(s string) uint64 { return siphash(e.salt[2], e.salt[3], s) }

// siphash is SipHash-2-4, a keyed pseudo-random function made for hashing
// short inputs. Unlike a plain fast hash, its collisions cannot be found
// without the key.
func siphash(k0, k1 uint64, s string) uint64 {
	v0, v1, v2, v3 := k0^0x736f6d6570736575, k1^0x646f72616e646f6d, k0^0x6c7967656e657261, k1^0x7465646279746573
	round := func() {
		v0 += v1
		v1 = bits.RotateLeft64(v1, 13)
		v1 ^= v0
		v0 = bits.RotateLeft64(v0, 32)
		v2 += v3
		v3 = bits.RotateLeft64(v3, 16)
		v3 ^= v2
		v0 += v3
		v3 = bits.RotateLeft64(v3, 21)
		v3 ^= v0
		v2 += v1
		v1 = bits.RotateLeft64(v1, 17)
		v1 ^= v2
		v2 = bits.RotateLeft64(v2, 32)
	}
	n := len(s)
	for len(s) >= 8 {
		m := uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24 |
			uint64(s[4])<<32 | uint64(s[5])<<40 | uint64(s[6])<<48 | uint64(s[7])<<56
		v3 ^= m
		round()
		round()
		v0 ^= m
		s = s[8:]
	}
	m := uint64(n) << 56
	for i := 0; i < len(s); i++ {
		m |= uint64(s[i]) << (8 * i)
	}
	v3 ^= m
	round()
	round()
	v0 ^= m
	v2 ^= 0xff
	round()
	round()
	round()
	round()
	return v0 ^ v1 ^ v2 ^ v3
}

// memoTable remembers a string per value in little space: the strings sit
// end to end in large blocks, and a map from the value's hash holds where
// each one starts together with 24 further hash bits to tell values apart.
type memoTable struct {
	at     map[uint64]uint64 // hash -> block<<44 | offset<<24 | check
	blocks [][]byte
}

const memoBlock = 1 << 20

func (m *memoTable) get(h, check uint64) (string, bool) {
	ref, ok := m.at[h]
	if !ok || ref&0xffffff != check&0xffffff {
		return "", false
	}
	b := m.blocks[ref>>44][(ref>>24)&(memoBlock-1):]
	n, w := binary.Uvarint(b)
	return string(b[w : w+int(n)]), true
}

func (m *memoTable) put(h, check uint64, v string) {
	if _, dup := m.at[h]; dup {
		return
	}
	need := binary.MaxVarintLen32 + len(v)
	if need > memoBlock {
		return // absurdly long; simply not remembered
	}
	if len(m.blocks) == 0 || len(m.blocks[len(m.blocks)-1])+need > memoBlock {
		m.blocks = append(m.blocks, make([]byte, 0, memoBlock))
	}
	last := len(m.blocks) - 1
	off := len(m.blocks[last])
	m.blocks[last] = binary.AppendUvarint(m.blocks[last], uint64(len(v)))
	m.blocks[last] = append(m.blocks[last], v...)
	m.at[h] = uint64(last)<<44 | uint64(off)<<24 | check&0xffffff
}

// pick derives a value from the input with no uniqueness guarantee. Use it
// for low-cardinality values (cities, initials) where sharing is natural.
func (e *Engine) pick(ns, input string, gen func(r *rand.Rand) string) string {
	return gen(e.rng(ns, input, 0))
}

// mapInjective derives a value from the input and guarantees, within this
// run, that no other input in the namespace receives the same output. gen is
// called with increasing attempt numbers until it yields an unclaimed value
// that also differs from the input.
func (e *Engine) mapInjective(ns, input string, gen func(r *rand.Rand, attempt int) string) string {
	in := e.digest(input)
	e.mu.Lock()
	defer e.mu.Unlock()
	owned := e.owners[ns]
	if owned == nil {
		owned = map[claim]claim{}
		e.owners[ns] = owned
	}
	last := ""
	for attempt := 0; attempt < maxAttempts; attempt++ {
		out := gen(e.rng(ns, input, attempt), attempt)
		if out == "" {
			continue
		}
		last = out
		if strings.EqualFold(out, input) {
			continue
		}
		k := e.digest(strings.ToLower(out))
		owner, taken := owned[k]
		if !taken {
			owned[k] = in
			return out
		}
		if owner == in {
			return out
		}
	}
	e.Collisions++
	return last
}

// --- character classes -------------------------------------------------------

const (
	consonants    = "bcdfghjklmnprstvwz"
	vowels        = "aeiou"
	accentedLower = "áàâäãåéèêëíìîïóòôöõúùûü"
	accentedUpper = "ÁÀÂÄÃÅÉÈÊËÍÌÎÏÓÒÔÖÕÚÙÛÜ"
)

var (
	accentedLowerRunes = []rune(accentedLower)
	accentedUpperRunes = []rune(accentedUpper)
)

func span(r *rand.Rand, lo, hi rune) rune { return lo + rune(r.IntN(int(hi-lo)+1)) }

// scrambleRune replaces a character with another of the same class: digit for
// digit, lower-case letter for lower-case letter, and likewise within the
// common non-Latin scripts. Punctuation, whitespace and symbols are returned
// unchanged so the shape of the value survives.
func scrambleRune(r *rand.Rand, c rune) rune {
	switch {
	case c >= '0' && c <= '9':
		return span(r, '0', '9')
	case c >= 'a' && c <= 'z':
		return span(r, 'a', 'z')
	case c >= 'A' && c <= 'Z':
		return span(r, 'A', 'Z')
	case c < 0x80:
		return c
	case c >= 0xC0 && c <= 0x24F && unicode.IsLetter(c):
		if unicode.IsUpper(c) {
			return accentedUpperRunes[r.IntN(len(accentedUpperRunes))]
		}
		return accentedLowerRunes[r.IntN(len(accentedLowerRunes))]
	case c >= 0x410 && c <= 0x42F:
		return span(r, 0x410, 0x42F)
	case c >= 0x430 && c <= 0x44F:
		return span(r, 0x430, 0x44F)
	case c >= 0x391 && c <= 0x3A1:
		return span(r, 0x391, 0x3A1)
	case c >= 0x3B1 && c <= 0x3C1:
		return span(r, 0x3B1, 0x3C1)
	case c >= 0x5D0 && c <= 0x5EA:
		return span(r, 0x5D0, 0x5EA)
	case c >= 0x621 && c <= 0x64A:
		return span(r, 0x621, 0x64A)
	case c >= 0x3041 && c <= 0x3096:
		return span(r, 0x3041, 0x3096)
	case c >= 0x30A1 && c <= 0x30FA:
		return span(r, 0x30A1, 0x30FA)
	case c >= 0x4E00 && c <= 0x9FFF:
		return span(r, 0x4E00, 0x9FA5)
	case c >= 0xAC00 && c <= 0xD7A3:
		return span(r, 0xAC00, 0xD7A3)
	case unicode.IsDigit(c):
		return c
	case unicode.IsLetter(c):
		// A letter in a script with no table above. It cannot be left in
		// place, so it degrades to an ASCII letter of the same case.
		if unicode.IsUpper(c) {
			return span(r, 'A', 'Z')
		}
		return span(r, 'a', 'z')
	}
	return c
}

func scrambleString(r *rand.Rand, s string) string {
	var b strings.Builder
	b.Grow(len(s))
	first := true
	for _, c := range s {
		out := scrambleRune(r, c)
		// A number that did not start with zero must not start with one
		// afterwards, or an integer column would lose a digit.
		if first && c >= '1' && c <= '9' {
			out = span(r, '1', '9')
		}
		if unicode.IsDigit(c) || unicode.IsLetter(c) {
			first = false
		}
		b.WriteRune(out)
	}
	return b.String()
}

func scrambleHex(r *rand.Rand, s string) string {
	const lower, upper = "0123456789abcdef", "0123456789ABCDEF"
	var b strings.Builder
	for _, c := range s {
		switch {
		case (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f'):
			b.WriteByte(lower[r.IntN(16)])
		case c >= 'A' && c <= 'F':
			b.WriteByte(upper[r.IntN(16)])
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

// synthWord builds a pronounceable lower-case word of exactly n letters. It
// is the unbounded fallback behind every finite word pool.
func synthWord(r *rand.Rand, n int) string {
	b := make([]byte, n)
	vowel := r.IntN(4) == 0
	for i := range b {
		if vowel {
			b[i] = vowels[r.IntN(len(vowels))]
		} else {
			b[i] = consonants[r.IntN(len(consonants))]
		}
		vowel = !vowel
	}
	return string(b)
}

// wantChoices is how many candidates a word length should offer. A length
// with fewer real words is topped up with pairs of shorter words joined
// together ("annmarie", "oakridge"), so that values of an unusual length
// still get readable, distinct replacements instead of made-up letters.
const wantChoices = 75

// minPart is the shortest word used as half of a joined pair.
const minPart = 3

// pairWord joins two pool words whose lengths add up to n. Every way of
// splitting n is weighted by the number of pairs it offers. It returns ""
// when no split has words on both sides.
func pairWord(r *rand.Rand, pool *data.Pool, n int) string {
	total := 0
	for k := minPart; k <= n-minPart; k++ {
		total += len(pool.ByLen[k]) * len(pool.ByLen[n-k])
	}
	if total == 0 {
		return ""
	}
	x := r.IntN(total)
	for k := minPart; k <= n-minPart; k++ {
		a, b := pool.ByLen[k], pool.ByLen[n-k]
		if c := len(a) * len(b); x < c {
			return a[x/len(b)] + b[x%len(b)]
		} else {
			x -= c
		}
	}
	return ""
}

// poolWord returns a pool word with exactly n letters. Early attempts draw
// from the pool; later ones synthesize, so the search always terminates with
// a fresh candidate even after the pool's choices for that length are used
// up. Where the pool has fewer than wantChoices words of the length, real
// words are drawn in proportion to how many there are and joined pairs make
// up the rest.
func poolWord(r *rand.Rand, pool *data.Pool, n, attempt int) string {
	bucket := pool.ByLen[n]
	if len(bucket) >= wantChoices {
		if attempt < 4 {
			return bucket[r.IntN(len(bucket))]
		}
		return synthWord(r, n)
	}
	if attempt < 20 {
		if len(bucket) > 0 && r.IntN(wantChoices) < len(bucket) {
			return bucket[r.IntN(len(bucket))]
		}
		if w := pairWord(r, pool, n); w != "" {
			return w
		}
		if len(bucket) > 0 {
			return bucket[r.IntN(len(bucket))]
		}
	}
	return synthWord(r, n)
}

// --- case style --------------------------------------------------------------

// styleLike re-cases alias to match src: UPPER, lower, Title, or, for mixed
// spellings such as "McDonald", the same per-position pattern.
func styleLike(src, alias string) string {
	var hasUpper, hasLower bool
	letters := 0
	firstUpper := false
	for _, c := range src {
		if !unicode.IsLetter(c) {
			continue
		}
		if letters == 0 {
			firstUpper = unicode.IsUpper(c)
		}
		letters++
		if unicode.IsUpper(c) {
			hasUpper = true
		} else if unicode.IsLower(c) {
			hasLower = true
		}
	}
	switch {
	case letters == 0:
		return alias
	case hasUpper && !hasLower:
		return strings.ToUpper(alias)
	case hasLower && !hasUpper:
		return strings.ToLower(alias)
	}
	upperCount := 0
	for _, c := range src {
		if unicode.IsUpper(c) {
			upperCount++
		}
	}
	if firstUpper && upperCount == 1 {
		return titleCase(alias)
	}
	// Mixed case: copy the pattern position by position.
	srcRunes := []rune(src)
	out := []rune(strings.ToLower(alias))
	for i := range out {
		if i < len(srcRunes) && unicode.IsUpper(srcRunes[i]) {
			out[i] = unicode.ToUpper(out[i])
		}
	}
	return string(out)
}

func titleCase(s string) string {
	s = strings.ToLower(s)
	r, size := utf8.DecodeRuneInString(s)
	if size == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[size:]
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// isLatin reports whether every letter is ASCII or accented Latin.
func isLatin(s string) bool {
	for _, c := range s {
		if c >= 0x250 && unicode.IsLetter(c) {
			return false
		}
	}
	return true
}

// carryAccents puts the accented letters of src into alias, so that a
// replacement exercises the same characters as the value it stands for.
// Each accented letter goes where the alias has its plain form (the í of
// "María" onto an i); failing that it takes the place of the nearest letter
// of the same kind, vowel for vowel and consonant for consonant. Either way
// the very same character appears in the result, in the alias's case.
func carryAccents(src, alias string) string {
	s, a := []rune(src), []rune(alias)
	used := make([]bool, len(a))
	nearest := func(i int, ok func(rune) bool) int {
		best := -1
		for j, c := range a {
			if used[j] || c >= 0x80 || !unicode.IsLetter(c) || !ok(unicode.ToLower(c)) {
				continue
			}
			if d, bd := abs(j-i), abs(best-i); best < 0 || d < bd {
				best = j
			}
		}
		return best
	}
	for i, c := range s {
		if c < 0x80 || !unicode.IsLetter(c) {
			continue
		}
		base, known := accentFold[unicode.ToLower(c)]
		j := -1
		if known {
			j = nearest(i, func(x rune) bool { return x == base })
			if j < 0 {
				v := strings.ContainsRune(vowels, base)
				j = nearest(i, func(x rune) bool { return strings.ContainsRune(vowels, x) == v })
			}
		}
		if j < 0 {
			j = nearest(i, func(rune) bool { return true })
		}
		if j < 0 {
			continue
		}
		if unicode.IsUpper(a[j]) {
			a[j] = unicode.ToUpper(c)
		} else {
			a[j] = unicode.ToLower(c)
		}
		used[j] = true
	}
	return string(a)
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// foldsToASCII reports whether s is Latin text whose accents all have a
// plain form, so that it can be replaced by a list word and re-accented.
func foldsToASCII(s string) bool { return isLatin(s) && isASCII(fold(s)) }

// styled re-cases alias like src and carries src's accented letters over.
// If that would rebuild src itself (the alias differed from it only where
// an accent landed) the accents are left off instead: a replacement must
// never be the value it replaces.
func styled(src, alias string) string {
	out := styleLike(src, alias)
	if isASCII(src) {
		return out
	}
	if acc := carryAccents(src, out); !strings.EqualFold(acc, src) {
		return acc
	}
	return out
}

// token is a run of letters, a run of digits, or a run of anything else.
type token struct {
	text string
	kind byte // 'L' letters, 'D' digits, 'S' separator
}

func tokenize(s string) []token {
	var out []token
	var cur []rune
	var kind byte
	flush := func() {
		if len(cur) > 0 {
			out = append(out, token{string(cur), kind})
			cur = cur[:0]
		}
	}
	for _, c := range s {
		k := byte('S')
		switch {
		case unicode.IsLetter(c):
			k = 'L'
		case c >= '0' && c <= '9':
			k = 'D'
		}
		if k != kind {
			flush()
			kind = k
		}
		cur = append(cur, c)
	}
	flush()
	return out
}

func lettersOnly(s string) string {
	var b strings.Builder
	for _, c := range s {
		if unicode.IsLetter(c) {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func digitsOnly(s string) string {
	var b strings.Builder
	for _, c := range s {
		if c >= '0' && c <= '9' {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// fillDigits writes the digits of repl over the digit positions of template,
// leaving every other character where it was.
func fillDigits(template, repl string) string {
	var b strings.Builder
	i := 0
	for _, c := range template {
		if c >= '0' && c <= '9' && i < len(repl) {
			b.WriteByte(repl[i])
			i++
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func randDigits(r *rand.Rand, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('0' + r.IntN(10))
	}
	return string(b)
}

var accentFold = func() map[rune]rune {
	m := map[rune]rune{}
	for base, variants := range map[rune]string{
		'a': "áàâäãåāăą", 'c': "çćĉċč", 'd': "ďđ", 'e': "éèêëēĕėęě", 'g': "ĝğġģ", 'h': "ĥħ",
		'i': "íìîïĩīĭįı", 'j': "ĵ", 'k': "ķ", 'l': "ĺļľŀł", 'n': "ñńņňŉ", 'o': "óòôöõøōŏő",
		'r': "ŕŗř", 's': "śŝşšß", 't': "ţťŧ", 'u': "úùûüũūŭůűų", 'w': "ŵ", 'y': "ýÿŷ", 'z': "źżž",
	} {
		for _, v := range variants {
			m[v] = base
		}
	}
	return m
}()

// fold lower-cases a word and strips its accents, so that "María", "MARIA"
// and "maria" are one name with one replacement.
func fold(s string) string {
	lc := strings.ToLower(s)
	if isASCII(lc) {
		return lc
	}
	var b strings.Builder
	for _, c := range lc {
		if base, ok := accentFold[c]; ok {
			b.WriteRune(base)
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}
