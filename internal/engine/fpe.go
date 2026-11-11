package engine

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"math/big"
	"strings"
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

func (e *Engine) roundValue(ns string, round int, half *big.Int, mod *big.Int) *big.Int {
	need := len(mod.Bytes()) + 8
	var stream []byte
	for block := 0; len(stream) < need; block++ {
		m := hmac.New(sha256.New, e.key)
		var n [8]byte
		binary.BigEndian.PutUint32(n[:4], uint32(round))
		binary.BigEndian.PutUint32(n[4:], uint32(block))
		m.Write([]byte("fpe\x00" + ns + "\x00"))
		m.Write(n[:])
		m.Write(half.Bytes())
		stream = m.Sum(stream)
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
	tweak := shape.String()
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
	for round := 0; round < feistelRounds; round++ {
		if round%2 == 0 {
			left.Add(left, e.roundValue(tweak, round, right, modL)).Mod(left, modL)
		} else {
			right.Add(right, e.roundValue(tweak, round, left, modR)).Mod(right, modR)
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
