package engine

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"math/big"
	"strings"
	"sync"
)

// Format-preserving permutation.
//
// Identifiers such as account numbers are often dense: a table may hold every
// value from 000000 to 999999. Replacing each with random digits would then
// run out of unused outputs. Instead the value is treated as a number in a
// mixed radix (10 per digit, 26 per letter) and passed through a keyed
// Feistel network, which is a bijection for any round function. Distinct
// inputs of one shape therefore always get distinct outputs of that shape,
// with nothing to remember between rows.

const feistelRounds = 8

// fpeKeys are what the round function is keyed with: two AES-256 keys
// derived from the engine key, and a cache of per-namespace tweaks.
type fpeKeys struct {
	once   sync.Once
	mac    cipher.Block // chains the input
	expand cipher.Block // stretches the result to the length needed
	mu     sync.Mutex
	tweaks map[string][16]byte
}

func (e *Engine) fpeInit() {
	e.fpe.once.Do(func() {
		k1, k2 := e.seed("fpe-mac", "", 0), e.seed("fpe-expand", "", 0)
		e.fpe.mac, _ = aes.NewCipher(k1[:])
		e.fpe.expand, _ = aes.NewCipher(k2[:])
		e.fpe.tweaks = map[string][16]byte{}
	})
}

// tweak is a 128-bit value standing for the namespace, so that the same
// digits are permuted differently in different namespaces.
func (e *Engine) tweak(ns string) [16]byte {
	e.fpeInit()
	e.fpe.mu.Lock()
	t, ok := e.fpe.tweaks[ns]
	e.fpe.mu.Unlock()
	if ok {
		return t
	}
	full := e.seed("fpe-tweak", ns, 0)
	copy(t[:], full[:16])
	e.fpe.mu.Lock()
	if len(e.fpe.tweaks) >= 65536 {
		e.fpe.tweaks = map[string][16]byte{}
	}
	e.fpe.tweaks[ns] = t
	e.fpe.mu.Unlock()
	return t
}

// roundValue is the Feistel round function: a keyed pseudo-random value in
// [0, mod) that depends on the namespace, the round and the other half.
//
// It is AES-CBC-MAC over the half, with the round number and the half's
// length in the first block (which makes the encoding prefix-free, as
// CBC-MAC needs), started from the namespace's tweak. The result is then
// stretched with a second key to eight bytes more than the modulus, so that
// reducing it leaves no noticeable bias. HMAC-SHA-256 would do the same job
// at many times the cost, and this runs eight times for every value.
func (e *Engine) roundValue(t [16]byte, round int, half *big.Int, mod *big.Int) *big.Int {
	in := half.Bytes()
	x := t
	x[0] ^= byte(round)
	x[1] ^= byte(len(in))
	x[2] ^= byte(len(in) >> 8)
	x[3] ^= byte(len(in) >> 16)
	e.fpe.mac.Encrypt(x[:], x[:])
	for len(in) > 0 {
		n := min(16, len(in))
		for i := 0; i < n; i++ {
			x[i] ^= in[i]
		}
		e.fpe.mac.Encrypt(x[:], x[:])
		in = in[n:]
	}
	need := len(mod.Bytes()) + 8
	stream := make([]byte, 0, need+16)
	for block := uint64(0); len(stream) < need; block++ {
		y := x
		binary.LittleEndian.PutUint64(y[8:], binary.LittleEndian.Uint64(y[8:])^block)
		e.fpe.expand.Encrypt(y[:], y[:])
		stream = append(stream, y[:]...)
	}
	v := new(big.Int).SetBytes(stream[:need])
	return v.Mod(v, mod)
}

// permute maps vals, where vals[i] is in [0, radices[i]), to another vector
// in the same space. For a fixed ns and radices it is a bijection.
func (e *Engine) permute(ns string, radices, vals []int) []int {
	out := make([]int, len(vals))
	if len(vals) == 0 {
		return out
	}
	var shape strings.Builder
	shape.WriteString(ns)
	for _, r := range radices {
		shape.WriteByte(byte(r))
	}
	tweak := e.tweak(shape.String())
	if len(vals) == 1 {
		// One position: a keyed shift that never maps a value to itself.
		r := radices[0]
		if r < 2 {
			return append(out[:0], vals...)
		}
		shift := 1 + int(e.roundValue(tweak, 0, big.NewInt(0), big.NewInt(int64(r-1))).Int64())
		out[0] = (vals[0] + shift) % r
		return out
	}
	mid := len(vals) / 2
	pack := func(lo, hi int) (*big.Int, *big.Int) {
		v, mod := new(big.Int), big.NewInt(1)
		for i := lo; i < hi; i++ {
			r := big.NewInt(int64(radices[i]))
			v.Mul(v, r).Add(v, big.NewInt(int64(vals[i])))
			mod.Mul(mod, r)
		}
		return v, mod
	}
	left, modL := pack(0, mid)
	right, modR := pack(mid, len(vals))
	one := big.NewInt(1)
	if modL.Cmp(one) == 0 && modR.Cmp(one) == 0 {
		return append(out[:0], vals...) // a space of one value
	}
	// A Feistel network is a permutation, and a permutation may map a value
	// to itself: about one value in every space would come out unchanged.
	// So the network is not used directly. The value is encrypted, moved on
	// by one (wrapping round the whole space), and decrypted again. That is
	// still a permutation, and since every value moves to its successor in
	// the encrypted order, none can stay where it is.
	for round := 0; round < feistelRounds; round++ {
		if round%2 == 0 {
			left.Add(left, e.roundValue(tweak, round, right, modL)).Mod(left, modL)
		} else {
			right.Add(right, e.roundValue(tweak, round, left, modR)).Mod(right, modR)
		}
	}
	if right.Add(right, one).Cmp(modR) == 0 {
		right.SetInt64(0)
		if left.Add(left, one).Cmp(modL) == 0 {
			left.SetInt64(0)
		}
	}
	for round := feistelRounds - 1; round >= 0; round-- {
		if round%2 == 0 {
			left.Sub(left, e.roundValue(tweak, round, right, modL)).Mod(left, modL)
		} else {
			right.Sub(right, e.roundValue(tweak, round, left, modR)).Mod(right, modR)
		}
	}
	unpack := func(v *big.Int, lo, hi int) {
		rem := new(big.Int)
		for i := hi - 1; i >= lo; i-- {
			v.QuoRem(v, big.NewInt(int64(radices[i])), rem)
			out[i] = int(rem.Int64())
		}
	}
	unpack(left, 0, mid)
	unpack(right, mid, len(vals))
	return out
}

// permuteText applies permute to the ASCII letters and digits of s; every
// other character stays in place. keepLead keeps "starts with a non-zero
// digit" true, so a number never gains or loses a leading zero. hex treats
// a-f and A-F as base-16 digits. fixed lists byte offsets to leave alone.
// ok is false when s contains letters outside ASCII, which have no radix.
func (e *Engine) permuteText(ns, s string, hex, keepLead bool, fixed ...int) (string, bool) {
	skip := map[int]bool{}
	for _, f := range fixed {
		skip[f] = true
	}
	var pos, radices, vals []int
	upperHex := strings.ToUpper(s) == s
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			return "", false
		}
		if skip[i] {
			continue
		}
		switch {
		case hex && (c >= '0' && c <= '9'):
			pos, radices, vals = append(pos, i), append(radices, 16), append(vals, int(c-'0'))
		case hex && (c >= 'a' && c <= 'f'):
			pos, radices, vals = append(pos, i), append(radices, 16), append(vals, int(c-'a')+10)
		case hex && (c >= 'A' && c <= 'F'):
			pos, radices, vals = append(pos, i), append(radices, 16), append(vals, int(c-'A')+10)
		case hex:
		case c >= '0' && c <= '9':
			pos, radices, vals = append(pos, i), append(radices, 10), append(vals, int(c-'0'))
		case c >= 'a' && c <= 'z':
			pos, radices, vals = append(pos, i), append(radices, 26), append(vals, int(c-'a'))
		case c >= 'A' && c <= 'Z':
			pos, radices, vals = append(pos, i), append(radices, 27), append(vals, int(c-'A'))
		}
	}
	// Upper-case letters use radix 27 only as a tag to tell them from
	// lower-case ones when rendering; their real radix is 26.
	upper := make([]bool, len(radices))
	for i, r := range radices {
		if r == 27 {
			upper[i], radices[i] = true, 26
		}
	}
	if len(vals) == 0 {
		return s, true
	}
	leadDigit := keepLead && radices[0] == 10 && len(vals) > 1
	wantNonZero := vals[0] != 0
	out := e.permute(ns, radices, vals)
	// Cycle walking: re-apply the permutation until the result is back in
	// the subset the input came from. This keeps the mapping a bijection
	// on that subset.
	for i := 0; leadDigit && (out[0] != 0) != wantNonZero && i < 1000; i++ {
		out = e.permute(ns, radices, out)
	}
	b := []byte(s)
	for i, p := range pos {
		v := out[i]
		switch {
		case radices[i] == 16 && v < 10, radices[i] == 10:
			b[p] = byte('0' + v)
		case radices[i] == 16 && upperHex:
			b[p] = byte('A' + v - 10)
		case radices[i] == 16:
			b[p] = byte('a' + v - 10)
		case upper[i]:
			b[p] = byte('A' + v)
		default:
			b[p] = byte('a' + v)
		}
	}
	return string(b), true
}
