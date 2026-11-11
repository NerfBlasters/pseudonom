package engine

import (
	"fmt"
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/NerfBlasters/pseudonom/internal/data"
)

type rec map[string]string

func (m rec) Role(_, role string) (string, bool) { v, ok := m[role]; return v, ok }

func eng() *Engine { return New([]byte("unit-test-key-0123456789")) }

func TestDeterministicPerKey(t *testing.T) {
	inputs := [][2]string{
		{"given_name", "Alice"}, {"family_name", "Johnson"}, {"email", "alice@corp.example"},
		{"phone", "(312) 555-0142"}, {"ssn", "078-05-1120"}, {"scramble", "AB-1234"},
		{"street_address", "12 Maple Ave"}, {"ip_address", "203.0.113.7"}, {"uuid", "3fa85f64-5717-4562-b3fc-2c963f66afa6"},
	}
	a, b, other := eng(), eng(), New([]byte("a-different-key-9876543210"))
	differs := 0
	for _, in := range inputs {
		x, y, z := a.Apply(in[0], nil, in[1]), b.Apply(in[0], nil, in[1]), other.Apply(in[0], nil, in[1])
		if x != y {
			t.Errorf("%s(%q): same key gave %q and %q", in[0], in[1], x, y)
		}
		if x == in[1] {
			t.Errorf("%s(%q) was left unchanged", in[0], in[1])
		}
		if x != z {
			differs++
		}
	}
	if differs < len(inputs)-1 {
		t.Errorf("a different key changed only %d of %d outputs", differs, len(inputs))
	}
}

// Shape must survive: same length, same character class at every position
// for the punctuation, and the same case style.
func TestShapePreserved(t *testing.T) {
	e := eng()
	c := &Ctx{Rec: rec{RoleGiven: "John", RoleFamily: "O'Brien-Smith"}}
	cases := [][2]string{
		{"given_name", "John"}, {"given_name", "JOHN"}, {"given_name", "john"}, {"given_name", "Mary-Ann"},
		{"family_name", "O'Brien-Smith"}, {"family_name", "van der Berg"}, {"family_name", "McDonald"},
		{"full_name", "Dr. John Q. O'Brien-Smith Jr."}, {"full_name", "SMITH, JOHN"},
		{"email", "john.obriensmith84@acme-corp.co.uk"}, {"email", "JOHN+news@Mail.Acme.com"},
		{"username", "jobriensmith"}, {"company", "Acme Widgets & Sons, Inc."},
		{"phone", "+1 (312) 555-0199 ext. 42"}, {"phone", "+44 20 7946 0958"},
		{"street_address", "1234 N. Main St., Apt #5B"}, {"postal_code", "SW1A 1AA"},
		{"ssn", "123-45-6789"}, {"credit_card", "4111 1111 1111 1111"}, {"scramble", "AB-1234/x9"},
		{"ip_address", "fe80::1ff:fe23:4567:890a"}, {"mac_address", "00:1A:2b:3c:4d:5e"},
		{"hostname", "LAPTOP-JOBRIEN01"}, {"uuid", "3fa85f64-5717-4562-b3fc-2c963f66afa6"},
		{"date", "2024-02-28T13:45:10.120Z"}, {"date_of_birth", "1984-07-12"},
	}
	class := func(r rune) rune {
		switch {
		case r >= '0' && r <= '9':
			return '9'
		case r >= 'a' && r <= 'z':
			return 'a'
		case r >= 'A' && r <= 'Z':
			return 'A'
		}
		return r
	}
	for _, tc := range cases {
		out := e.Apply(tc[0], c, tc[1])
		if out == tc[1] {
			t.Errorf("%s(%q) unchanged", tc[0], tc[1])
		}
		if utf8.RuneCountInString(out) != utf8.RuneCountInString(tc[1]) {
			t.Errorf("%s(%q) = %q: length changed", tc[0], tc[1], out)
			continue
		}
		if tc[0] == "uuid" || tc[0] == "mac_address" || tc[0] == "ip_address" {
			continue // hex digits may swap between letters and digits
		}
		in, o := []rune(tc[1]), []rune(out)
		for i := range in {
			if class(in[i]) != class(o[i]) {
				t.Errorf("%s(%q) = %q: character %d changed class", tc[0], tc[1], out, i)
				break
			}
		}
	}
}

func TestSharedNamesStayShared(t *testing.T) {
	e := eng()
	smith := e.Apply("family_name", nil, "Smith")
	if got := e.Apply("family_name", nil, "SMITH"); got != strings.ToUpper(smith) {
		t.Errorf("SMITH -> %q, want %q", got, strings.ToUpper(smith))
	}
	full := e.Apply("full_name", nil, "Jane Smith")
	if !strings.HasSuffix(full, " "+smith) {
		t.Errorf("full name %q does not end in the shared surname %q", full, smith)
	}
	jane := e.Apply("given_name", nil, "Jane")
	if full != jane+" "+smith {
		t.Errorf("full name %q is not composed of %q and %q", full, jane, smith)
	}
	if e.Apply("full_name", nil, "Smith, Jane") != smith+", "+jane {
		t.Errorf("\"Last, First\" order was not honoured")
	}
	if e.Apply("family_name", nil, "Smith") == e.Apply("family_name", nil, "Smyth") {
		t.Errorf("two different surnames share a replacement")
	}
}

func TestEmailFollowsTheRowsName(t *testing.T) {
	e := eng()
	c := &Ctx{Rec: rec{RoleGiven: "Alice", RoleFamily: "Johnson"}}
	g := strings.ToLower(e.Apply("given_name", nil, "Alice"))
	f := strings.ToLower(e.Apply("family_name", nil, "Johnson"))
	dom := strings.SplitN(e.Apply("email", nil, "x@northwind.example"), "@", 2)[1]
	for in, want := range map[string]string{
		"alice.johnson@northwind.example": g + "." + f + "@" + dom,
		"ajohnson@northwind.example":      g[:1] + f + "@" + dom,
		"johnson_alice@northwind.example": f + "_" + g + "@" + dom,
		"alicej@northwind.example":        g + f[:1] + "@" + dom,
		"Alice.Johnson@gmail.com":         titleCase(g) + "." + titleCase(f) + "@gmail.com",
	} {
		if got := e.Apply("email", c, in); got != want {
			t.Errorf("email(%q) = %q, want %q", in, got, want)
		}
	}
	// The same address seen later with no name beside it must not change.
	if got := e.Apply("email", nil, "ajohnson@northwind.example"); got != g[:1]+f+"@"+dom {
		t.Errorf("address was remapped to %q when seen without its name", got)
	}
	if got := e.Apply("email", nil, "support@northwind.example"); got != "support@"+dom {
		t.Errorf("role mailbox became %q", got)
	}
}

func TestInjective(t *testing.T) {
	e := eng()
	for _, tc := range []struct {
		pattern string
		gen     func(i int) string
	}{
		{"email", func(i int) string { return fmt.Sprintf("user%d@corp.example", i) }},
		{"username", func(i int) string { return fmt.Sprintf("jsmith%d", i) }},
		{"phone", func(i int) string { return fmt.Sprintf("312-555-%04d", i) }},
		{"ssn", func(i int) string { return fmt.Sprintf("123-45-%04d", i+1) }},
		{"scramble", func(i int) string { return fmt.Sprintf("ACCT-%06d", i) }},
		{"credit_card", func(i int) string { return fmt.Sprintf("411111%010d", i) }},
		{"ip_address", func(i int) string { return fmt.Sprintf("10.1.%d.%d", i/250, i%250+1) }},
	} {
		seen := map[string]string{}
		for i := 0; i < 5000; i++ {
			in := tc.gen(i)
			out := e.Apply(tc.pattern, nil, in)
			if prev, dup := seen[out]; dup {
				t.Errorf("%s: %q and %q both became %q", tc.pattern, prev, in, out)
				break
			}
			seen[out] = in
		}
	}
	// Dense spaces: every value of a shape in use at once.
	for _, tc := range []struct {
		pattern, format string
		n               int
	}{{"scramble", "%03d", 1000}, {"scramble", "A%02d", 100}, {"username", "user%02d", 100}, {"street_address", "%d Main St", 9999}} {
		seen := map[string]bool{}
		for i := 0; i < tc.n; i++ {
			seen[e.Apply(tc.pattern, nil, fmt.Sprintf(tc.format, i))] = true
		}
		if len(seen) != tc.n {
			t.Errorf("%s over %q: %d inputs gave %d outputs", tc.pattern, tc.format, tc.n, len(seen))
		}
	}
	if e.Collisions != 0 {
		t.Errorf("%d collisions", e.Collisions)
	}
	// Every surname in the pool gets its own replacement, of the same length.
	seen := map[string]bool{}
	for _, name := range data.Family.All {
		if nameParticles[name] {
			continue
		}
		out := e.Apply("family_name", nil, name)
		if seen[out] {
			t.Fatalf("surname replacement %q used twice", out)
		}
		if len(out) != len(name) {
			t.Fatalf("%q -> %q changed length", name, out)
		}
		seen[out] = true
	}
}

// The replacement city is a real city of the same state and the replacement
// ZIP is one of that city's real ZIP codes.
func TestAddressStaysCoherent(t *testing.T) {
	e := eng()
	geo := data.USGeo()
	checked := 0
	for _, st := range []string{"IL", "CA", "NY", "TX", "MA", "WY", "HI", "FL"} {
		for i, c := range geo.ByState[st] {
			if i%37 != 0 {
				continue
			}
			zip := c.Zips[0]
			ctx := &Ctx{Rec: rec{RoleCity: c.Name, RoleState: st, RoleZip: zip}}
			newCity := e.Apply("city", ctx, c.Name)
			newZip := e.Apply("postal_code", ctx, zip)
			got := geo.ByZip[newZip]
			if newCity == c.Name {
				t.Errorf("%s, %s unchanged", c.Name, st)
			}
			if geo.Lookup(st, newCity) == nil {
				t.Errorf("%s, %s -> %q is not a city in %s", c.Name, st, newCity, st)
			}
			found := false
			for _, z := range geo.Lookup(st, newCity).Zips {
				found = found || z == newZip
			}
			if got == nil || !found {
				t.Errorf("%s %s %s -> %s %s: ZIP does not belong to the city", c.Name, st, zip, newCity, newZip)
			}
			if e.Apply("state", ctx, st) != st {
				t.Errorf("state changed")
			}
			checked++
		}
	}
	if checked < 50 {
		t.Fatalf("only %d addresses checked", checked)
	}
	one := e.Apply("full_address", nil, "1420 W Maple Ave, Springfield, IL 62704")
	m := regexp.MustCompile(`^\d{4} W \w+ Ave, (.+), IL (\d{5})$`).FindStringSubmatch(one)
	if m == nil {
		t.Fatalf("one-line address lost its shape: %q", one)
	}
	if c := geo.ByZip[m[2]]; c == nil || c.Name != m[1] || c.State != "IL" {
		t.Errorf("one-line address %q is not coherent", one)
	}
	// A ZIP+4 keeps its suffix shape; a non-US code keeps its format.
	if out := e.Apply("postal_code", &Ctx{Rec: rec{RoleState: "IL", RoleCity: "Springfield"}}, "62704-1234"); !regexp.MustCompile(`^\d{5}-\d{4}$`).MatchString(out) {
		t.Errorf("ZIP+4 became %q", out)
	}
	if out := e.Apply("postal_code", nil, "SW1A 1AA"); !regexp.MustCompile(`^[A-Z]{2}\d[A-Z] \d[A-Z]{2}$`).MatchString(out) {
		t.Errorf("UK postcode became %q", out)
	}
}

func TestIdentifiersStayValid(t *testing.T) {
	e := eng()
	for i := 0; i < 300; i++ {
		card := e.Apply("credit_card", nil, fmt.Sprintf("4111 1111 1111 %04d", i))
		d := digitsOnly(card)
		orig := digitsOnly(fmt.Sprintf("4111 1111 1111 %04d", i))
		if luhnValid(d) != luhnValid(orig) {
			t.Fatalf("card %q -> %q changed Luhn validity", orig, card)
		}
		if !strings.HasPrefix(d, "411111") {
			t.Fatalf("issuer prefix lost: %q", card)
		}
		ssn := e.Apply("ssn", nil, fmt.Sprintf("219-09-%04d", i+1))
		if !regexp.MustCompile(`^(?:00[1-9]|0[1-9]\d|[1-8]\d\d)-(?:0[1-9]|[1-9]\d)-\d{4}$`).MatchString(ssn) || strings.HasPrefix(ssn, "666") || strings.HasSuffix(ssn, "-0000") {
			t.Fatalf("invalid SSN %q", ssn)
		}
	}
	if got := e.Apply("ip_address", nil, "192.168.1.10"); !strings.HasPrefix(got, "192.168.") {
		t.Errorf("private address left its range: %q", got)
	}
	if got := e.Apply("ip_address", nil, "127.0.0.1"); got != "127.0.0.1" {
		t.Errorf("loopback changed: %q", got)
	}
	if got := e.Apply("ip_address", nil, "8.8.8.8/24"); strings.HasPrefix(got, "10.") || strings.HasPrefix(got, "192.168.") || !strings.HasSuffix(got, "/24") {
		t.Errorf("public address became %q", got)
	}
	if a, b := e.Apply("phone", nil, "(312) 555-0142"), e.Apply("phone", nil, "312.555.0142"); digitsOnly(a) != digitsOnly(b) {
		t.Errorf("one number in two formats became two numbers: %q, %q", a, b)
	}
}

func TestDates(t *testing.T) {
	e := eng()
	c := &Ctx{Anchor: "row-1"}
	shapes := map[string]string{
		"2024-02-28":               `^\d{4}-\d{2}-\d{2}$`,
		"2024-02-28T13:45:10.120Z": `^\d{4}-\d{2}-\d{2}T13:45:10\.120Z$`,
		"2024-02-28 13:45:10":      `^\d{4}-\d{2}-\d{2} 13:45:10$`,
		"3/4/2021":                 `^\d{1,2}/\d{1,2}/2021$`,
		"03/04/21":                 `^\d{2}/\d{2}/21$`,
		"March 4, 2021":            `^[A-Z][a-z]+ \d{1,2}, 2021$`,
		"04-Mar-2021 10:00":        `^\d{2}-[A-Z][a-z]{2}-2021 10:00$`,
		"20240228":                 `^\d{8}$`,
		"1700000000":               `^\d{10}$`,
	}
	for in, shape := range shapes {
		out := e.Apply("date", c, in)
		if out == in || !regexp.MustCompile(shape).MatchString(out) {
			t.Errorf("date(%q) = %q, want shape %s", in, out, shape)
		}
	}
	// Dates in one row move together.
	a, b := e.Apply("date", c, "2024-01-10"), e.Apply("date", c, "2024-01-13")
	var d1, d2 int
	fmt.Sscanf(a[8:], "%d", &d1)
	fmt.Sscanf(b[8:], "%d", &d2)
	if a[:7] == b[:7] && d2-d1 != 3 {
		t.Errorf("interval not preserved: %s, %s", a, b)
	}
	dob := e.Apply("date_of_birth", nil, "1984-07-12")
	if !strings.HasPrefix(dob, "1984-") || dob == "1984-07-12" {
		t.Errorf("date_of_birth = %q", dob)
	}
}

func TestFreeText(t *testing.T) {
	e := eng()
	c := &Ctx{Rec: rec{RoleGiven: "Alice", RoleFamily: "Johnson"}}
	in := "Call Alice Johnson at (312) 555-0142 or alice.johnson@corp.example; SSN 078-05-1120, card 4111 1111 1111 1111, from 203.0.113.7."
	out := e.Apply("free_text", c, in)
	for _, leak := range []string{"Alice", "Johnson", "555-0142", "alice.johnson", "corp.example", "078-05-1120", "4111 1111 1111 1111", "203.0.113.7"} {
		if strings.Contains(out, leak) {
			t.Errorf("free text still contains %q: %s", leak, out)
		}
	}
	if !strings.Contains(out, e.Apply("email", c, "alice.johnson@corp.example")) {
		t.Errorf("embedded email differs from the email pattern: %s", out)
	}
	if !strings.HasPrefix(out, "Call ") || !strings.Contains(out, "; SSN ") {
		t.Errorf("surrounding prose was damaged: %s", out)
	}
}

func TestNamespaceSeparatesColumns(t *testing.T) {
	e := eng()
	a := e.Apply("scramble", nil, "ACCT-000123")
	b := e.Apply("scramble", &Ctx{Options: map[string]string{"namespace": "other"}}, "ACCT-000123")
	if a == b {
		t.Errorf("a namespace should give an independent mapping")
	}
}

func TestEmptyAndUnknown(t *testing.T) {
	e := eng()
	if e.Apply("email", nil, "") != "" || e.Apply("email", nil, "   ") != "   " {
		t.Errorf("blank values must stay blank")
	}
	if out := e.Apply("email", nil, "not an email"); out == "not an email" {
		t.Errorf("a malformed email was passed through unchanged")
	}
	if out := e.Apply("date", nil, "sometime in May"); out == "sometime in May" {
		t.Errorf("an unparseable date was passed through unchanged")
	}
}

func TestAccentedLettersAreCarriedOver(t *testing.T) {
	for _, c := range []struct{ src, alias, want string }{
		{"María", "Emika", "Emíka"},             // the same letter is in the alias: it gets the accent
		{"María", "Elroy", "Elríy"},             // otherwise the nearest vowel becomes that character
		{"Gonçalves", "Wentworth", "Wençworth"}, // and a consonant replaces a consonant
		{"Núñez", "Nunes", "Núñes"},
		{"ÉMILE", "ELROY", "ÉLROY"},
		{"Zoë", "Guy", "Gëy"},
	} {
		if got := carryAccents(c.src, c.alias); got != c.want {
			t.Errorf("carryAccents(%q, %q) = %q, want %q", c.src, c.alias, got, c.want)
		}
	}
	e := eng()
	for _, name := range []string{"María", "José", "Renée", "Jürgen", "Björn", "François", "Łukasz", "Siân", "Åsa", "Žofia", "Ñandú"} {
		for _, out := range []string{e.givenName(name), e.familyName(name), e.fullName(name + " " + name)} {
			if utf8.RuneCountInString(out) != utf8.RuneCountInString(name) && !strings.Contains(out, " ") {
				t.Errorf("%q -> %q changed length", name, out)
			}
			for _, r := range name {
				if r >= 0x80 && !strings.ContainsRune(strings.ToLower(out), unicode.ToLower(r)) {
					t.Errorf("%q -> %q lost %q", name, out, r)
				}
			}
		}
	}
	// With and without the accent is the same name, so it gets the same
	// replacement apart from the accent.
	a, b := []rune(e.givenName("María")), []rune(e.givenName("Maria"))
	for i := range a {
		if len(a) != len(b) || (a[i] != b[i] && a[i] != 'í') {
			t.Fatalf("María -> %q but Maria -> %q", string(a), string(b))
		}
	}
	// Accented words in companies, streets and foreign place names are
	// replaced by list words too, rather than letter by letter.
	for in, out := range map[string]string{"Café Société": e.company("Café Société"), "12 Rue Élysée": e.street("12 Rue Élysée"), "São Paulo": e.city(&Ctx{}, "São Paulo")} {
		for _, r := range in {
			if r >= 0x80 && !strings.ContainsRune(strings.ToLower(out), unicode.ToLower(r)) {
				t.Errorf("%q -> %q lost %q", in, out, r)
			}
		}
		if n := strings.Count(out, "é") + strings.Count(out, "É") + strings.Count(out, "ã"); n != strings.Count(in, "é")+strings.Count(in, "É")+strings.Count(in, "ã") {
			t.Errorf("%q -> %q has a different number of accented letters", in, out)
		}
	}
}

func TestShortBucketsAreToppedUpWithJoinedWords(t *testing.T) {
	e := eng()
	pool := e.lists.Given
	if len(pool.ByLen[12]) >= wantChoices || len(pool.ByLen[6]) < wantChoices {
		t.Skip("the built-in list no longer has the shape this test assumes")
	}
	isWord := func(w string) bool {
		for _, b := range pool.ByLen[len(w)] {
			if b == w {
				return true
			}
		}
		return false
	}
	isPair := func(w string) bool {
		for k := minPart; k <= len(w)-minPart; k++ {
			if isWord(w[:k]) && isWord(w[k:]) {
				return true
			}
		}
		return false
	}
	// 300 different twelve-letter names: each gets its own replacement, of
	// twelve letters, made of list words rather than random letters.
	seen := map[string]bool{}
	for i := 0; i < 300; i++ {
		in := "Maximilian" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		out := e.givenName(in)
		if len(out) != 12 || seen[out] {
			t.Fatalf("%q -> %q: wrong length or repeated", in, out)
		}
		seen[out] = true
		if lc := strings.ToLower(out); !isWord(lc) && !isPair(lc) {
			t.Errorf("%q -> %q is not a list word or two joined", in, out)
		}
	}
	if e.Collisions != 0 {
		t.Errorf("%d collisions", e.Collisions)
	}
	// A length with plenty of words is never joined.
	for i := 0; i < 200; i++ {
		if out := strings.ToLower(e.givenName("Qqqqq" + string(rune('a'+i%26)))); len(out) == 6 && !isWord(out) && i < 26 {
			t.Errorf("six-letter name became %q, which is not in the list", out)
		}
	}
	// Too short to split: falls back to made-up words once the real ones run out.
	if w := pairWord(rand.New(rand.NewPCG(1, 2)), pool, 5); w != "" {
		t.Errorf("a five-letter word was joined from parts: %q", w)
	}
}

// Phone, SSN and card numbers are permuted rather than looked up, so they
// must stay distinct and valid without the engine remembering anything.
func TestDigitPatternsAreStatelessPermutations(t *testing.T) {
	e := eng()
	seen := map[string]string{}
	distinct := func(kind, in, out string) {
		t.Helper()
		if prev, dup := seen[kind+out]; dup && prev != in {
			t.Fatalf("%s: %q and %q both became %q", kind, prev, in, out)
		}
		seen[kind+out] = in
	}
	same := 0
	for i := 0; i < 20000; i++ {
		ssn := fmt.Sprintf("%03d-%02d-%04d", 1+i%899, 1+i%99, 1+i%9999)
		out := e.ssn(ssn)
		distinct("ssn", ssn, out)
		ok := !strings.HasPrefix(out, "000") && !strings.HasPrefix(out, "666") && out[0] != '9' && out[4:6] != "00" && out[7:] != "0000"
		if in := !strings.HasPrefix(ssn, "666"); in != ok || len(out) != 11 {
			t.Fatalf("ssn %q -> %q: an allowed number must stay allowed and an impossible one impossible", ssn, out)
		}
		phone := fmt.Sprintf("(312) %03d-%04d", 200+i%800, i%10000)
		po := e.phone(phone)
		distinct("phone", phone, po)
		if !strings.HasPrefix(po, "(312) ") || po[6] < '2' || len(po) != len(phone) {
			t.Fatalf("phone %q -> %q", phone, po)
		}
		body := fmt.Sprintf("411111%09d", i*7919)
		card := body + string(luhnCheckDigit(body))
		co := e.creditCard(card)
		distinct("card", card, co)
		if !luhnValid(co) || !strings.HasPrefix(co, "411111") {
			t.Fatalf("card %q -> %q is not a valid card of the same issuer", card, co)
		}
		if out == ssn || po == phone || co == card {
			same++
		}
	}
	if same > 2 {
		t.Errorf("%d values came out unchanged", same)
	}
	// Impossible and invalid numbers keep that property.
	for _, bad := range []string{"000-12-3456", "666-12-3456", "912-12-3456", "123-00-4567", "123-45-0000"} {
		out := e.ssn(bad)
		if out == bad || !(strings.HasPrefix(out, "000") || strings.HasPrefix(out, "666") || out[0] == '9' || out[4:6] == "00" || out[7:] == "0000") {
			t.Errorf("impossible SSN %q became %q", bad, out)
		}
	}
	if out := e.creditCard("4111 1111 1111 1112"); luhnValid(digitsOnly(out)) || out == "4111 1111 1111 1112" {
		t.Errorf("an invalid card number became %q", out)
	}
	if out := e.phone("312-155-0142"); out[4] > '1' { // an exchange starting with 1 is not a real one, and stays so
		t.Errorf("odd phone became %q", out)
	}
	// A second engine with the same key agrees whatever order it sees values in.
	a, b := eng(), eng()
	b.ssn("123-45-6789")
	b.phone("(312) 555-0199")
	if a.ssn("078-05-1120") != b.ssn("078-05-1120") || a.phone("(312) 555-0142") != b.phone("(312) 555-0142") {
		t.Error("results depend on what was seen before")
	}
	for _, ns := range []string{"ssn", "phone", "card"} {
		if len(e.owners[ns]) != 0 {
			t.Errorf("%s still keeps %d entries of state", ns, len(e.owners[ns]))
		}
	}
}

func TestMemoTableAndHash(t *testing.T) {
	m := &memoTable{at: map[uint64]uint64{}}
	long := strings.Repeat("x", 300)
	for i := 0; i < 50000; i++ {
		v := fmt.Sprintf("value-%d@example.test", i)
		if i == 7 {
			v = long
		}
		m.put(uint64(i)*2654435761, uint64(i), v)
	}
	if len(m.blocks) < 2 {
		t.Fatal("expected the strings to spill into a second block")
	}
	for _, i := range []int{0, 7, 1234, 49999} {
		want := fmt.Sprintf("value-%d@example.test", i)
		if i == 7 {
			want = long
		}
		if got, ok := m.get(uint64(i)*2654435761, uint64(i)); !ok || got != want {
			t.Errorf("entry %d: %q, %v", i, got, ok)
		}
	}
	// The first answer stands, and a different value under the same hash is
	// told apart by the check bits rather than answered wrongly.
	m.put(0, 0, "other")
	if got, _ := m.get(0, 0); got != "value-0@example.test" {
		t.Errorf("overwritten: %q", got)
	}
	if _, ok := m.get(0, 99); ok {
		t.Error("a value with other check bits was answered")
	}
	if _, ok := m.get(123456789, 0); ok {
		t.Error("an absent value was answered")
	}

	// SipHash-2-4 reference vector: key 00..0f, message 00..0e.
	msg := make([]byte, 15)
	for i := range msg {
		msg[i] = byte(i)
	}
	if got := siphash(0x0706050403020100, 0x0f0e0d0c0b0a0908, string(msg)); got != 0xa129ca6149be45e5 {
		t.Fatalf("siphash reference vector: %#x", got)
	}
	seen := map[uint64]string{}
	for i := 0; i < 200000; i++ {
		s := fmt.Sprintf("user%d@corp.example", i)
		h := siphash(1, 2, s)
		if prev, dup := seen[h]; dup {
			t.Fatalf("%q and %q hash alike", prev, s)
		}
		seen[h] = s
	}
	if siphash(1, 2, "abc") == siphash(3, 2, "abc") || siphash(1, 2, "abc") == siphash(1, 2, "abd") || siphash(1, 2, "") == siphash(1, 2, "\x00") {
		t.Error("siphash ignores its key or input")
	}
	// A pair that collided under every seed of the hash this replaced.
	e := eng()
	if e.digest("dimeeaa") == e.digest("jvcqa9xg") || e.check("dimeeaa") == e.check("jvcqa9xg") {
		t.Error("the known colliding pair still collides")
	}
	e.username(&Ctx{Rec: oneName("dimeeaa")}, "dimeeaa")
	if a, b := e.username(nil, "jvcqa9xg"), eng().username(nil, "jvcqa9xg"); a != b {
		t.Errorf("an unrelated username was answered from another's memo: %q, want %q", a, b)
	}
	// The same key gives the same hashes, so runs agree with each other.
	if eng().digest("a@b.example") != eng().digest("a@b.example") {
		t.Error("claims differ between engines with one key")
	}
}

type oneName string

func (n oneName) Role(_, role string) (string, bool) {
	if role == RoleGiven {
		return string(n), true
	}
	return "", false
}

// A permutation may have fixed points; the one used here must not, or about
// one value in every space would be written out unchanged.
func TestPermutationMovesEveryValue(t *testing.T) {
	e := eng()
	for _, radices := range [][]int{{10, 10, 10}, {2, 10, 10}, {7, 3}, {1, 10, 10}, {10, 1}, {26, 10, 16}, {898, 3}} {
		size := 1
		for _, r := range radices {
			size *= r
		}
		seen := map[string]bool{}
		vals := make([]int, len(radices))
		for n := 0; n < size; n++ {
			x := n
			for i := len(radices) - 1; i >= 0; i-- {
				vals[i] = x % radices[i]
				x /= radices[i]
			}
			out := e.permute("t", radices, vals)
			key := fmt.Sprint(out)
			if seen[key] {
				t.Fatalf("radices %v: %v reached twice", radices, out)
			}
			seen[key] = true
			if key == fmt.Sprint(vals) {
				t.Fatalf("radices %v: %v maps to itself", radices, vals)
			}
			for i, v := range out {
				if v < 0 || v >= radices[i] {
					t.Fatalf("radices %v: %v is out of range", radices, out)
				}
			}
		}
		if len(seen) != size {
			t.Fatalf("radices %v: %d outputs for %d inputs", radices, len(seen), size)
		}
	}
	// A card number that came out unchanged before this was fixed.
	if out := e.creditCard("4111114718621"); out == "4111114718621" || !luhnValid(out) {
		t.Errorf("card became %q", out)
	}
	for i := 0; i < 3000; i++ {
		for _, v := range []string{fmt.Sprintf("%07d", i), fmt.Sprintf("AB-%04d", i), fmt.Sprintf("(312) 555-%04d", i)} {
			if e.scramble("scramble", v) == v || (v[0] == '(' && e.phone(v) == v) {
				t.Fatalf("%q came out unchanged", v)
			}
		}
	}
}

// Putting the accents back must never rebuild the original name.
func TestAccentsCannotRestoreTheOriginal(t *testing.T) {
	lists, err := data.NewLists(map[string][]string{data.ListGiven: {"ina"}})
	if err != nil {
		t.Fatal(err)
	}
	e := NewWithLists([]byte("unit-test-key-0123456789"), lists)
	for _, in := range []string{"Úna", "úna", "ÚNA", "áá", "Éé", "Íñá"} {
		out := e.givenName(in)
		if strings.EqualFold(out, in) {
			t.Errorf("%q came back as %q", in, out)
		}
		if utf8.RuneCountInString(out) != utf8.RuneCountInString(in) {
			t.Errorf("%q -> %q changed length", in, out)
		}
	}
	if e.Collisions > 3 {
		t.Errorf("%d collisions", e.Collisions)
	}
	// Different names stay different once accents are back on, even when
	// their plain replacements differ only where the accent lands.
	e = eng()
	seen := map[string]string{}
	for i := 0; i < 4000; i++ {
		in := "Mar" + string(rune('a'+i%26)) + "í" + string(rune('a'+(i/26)%26)) + string(rune('a'+(i/676)%26))
		out := e.givenName(in)
		if prev, dup := seen[out]; dup {
			t.Fatalf("%q and %q both became %q", prev, in, out)
		}
		seen[out] = in
		if !strings.ContainsRune(strings.ToLower(out), 'í') || out == in {
			t.Fatalf("%q -> %q", in, out)
		}
	}
	for _, v := range []string{"Café", "Société"} {
		if out := e.company(v); strings.EqualFold(out, v) {
			t.Errorf("company word %q unchanged", v)
		}
	}
	if styled("Úna", "ina") != "Ina" {
		t.Errorf("styled should drop the accent rather than rebuild the original, got %q", styled("Úna", "ina"))
	}
}
