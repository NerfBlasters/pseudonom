// Package detect suggests a pattern for a column from its name and a sample
// of its values. Suggestions are a starting point for a human to review, not
// a guarantee that every sensitive column was found.
package detect

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/NerfBlasters/pseudonom/internal/data"
)

// Suggestion is the proposed pattern for one column.
type Suggestion struct {
	Pattern    string  `json:"pattern"`
	Confidence float64 `json:"confidence"` // 0..1
	Reason     string  `json:"reason"`
}

type nameRule struct {
	re      *regexp.Regexp
	pattern string
	weight  float64
}

// Column names are normalized to lower_snake before matching, so the rules
// see "first_name" for FirstName, firstName, FIRST-NAME and "First Name".
var nameRules = []nameRule{
	{regexp.MustCompile(`(^|_)(ip|ip_?addr(ess)?|remote_addr|client_ip|last_ip|source_ip)$`), "ip_address", 0.9},
	{regexp.MustCompile(`(^|_)mac(_addr(ess)?)?$`), "mac_address", 0.85},
	{regexp.MustCompile(`(^|_)(e_?mail|email_?addr(ess)?)(_|$)`), "email", 0.9},
	{regexp.MustCompile(`(^|_)(first|given|fore)_?name$|^fname$|^first$|(^|_)middle_?name$|(^|_)nick_?name$|(^|_)preferred_name$`), "given_name", 0.9},
	{regexp.MustCompile(`(^|_)(last|family|sur)_?name$|^lname$|^last$|(^|_)maiden_?name$`), "family_name", 0.9},
	{regexp.MustCompile(`(^|_)(full_?name|display_?name|contact_?name|customer_?name|cardholder(_name)?|name_on_card|recipient(_name)?|person_name|patient_name|employee_name|owner_name|account_holder)$|^name$`), "full_name", 0.8},
	{regexp.MustCompile(`(^|_)(ship|shipping|bill|billing|recipient|contact|customer|owner|holder|member|patient|employee|user|author|client|sender|buyer|seller|guest|student|agent|manager|attn|attention)(_to)?(_full)?_name$`), "full_name", 0.75},
	{regexp.MustCompile(`^(user_?name|login|login_?name|user_?login|screen_?name|handle|sam_?account_?name|upn|account_?name)$`), "username", 0.8},
	{regexp.MustCompile(`(^|_)(company|organi[sz]ation|employer|business|org)(_name)?$`), "company", 0.75},
	{regexp.MustCompile(`(^|_)(phone|mobile|cell|tel|telephone|fax)(_?(no|num|number))?(_|$)`), "phone", 0.9},
	{regexp.MustCompile(`(^|_)(street|addr(ess)?_?(line)?_?[12]|address1|address2|street_address|mailing_address|addr_?line)(_|$)`), "street_address", 0.85},
	{regexp.MustCompile(`(^|_)(address|addr)$`), "full_address", 0.7},
	{regexp.MustCompile(`(^|_)(city|town|locality|municipality)$`), "city", 0.9},
	{regexp.MustCompile(`(^|_)(state|province|region)(_code|_abbr)?$`), "state", 0.8},
	{regexp.MustCompile(`(^|_)(zip|zip_?code|postal|postal_?code|post_?code)$`), "postal_code", 0.9},
	{regexp.MustCompile(`(^|_)(ssn|social_security(_number|_no)?|sin|national_id|tax_id|tin|nin)$`), "ssn", 0.9},
	{regexp.MustCompile(`(^|_)(credit_?card|card_?(no|num|number)|cc_?(no|num|number)|pan)$`), "credit_card", 0.9},
	{regexp.MustCompile(`(^|_)(dob|date_of_birth|birth_?date|birthday|born(_on)?)$`), "date_of_birth", 0.9},
	{regexp.MustCompile(`(^|_)(host_?name|device_?name|computer_?name|machine(_name)?|fqdn|domain)$`), "hostname", 0.75},
	{regexp.MustCompile(`(^|_)(passport|licen[sc]e|driver_?licen[sc]e|dl_?(no|number)|iban|account_?(no|num|number)|routing_?(no|number)|member_?(no|number)|policy_?(no|number)|medical_record|mrn|vin|plate)(_|$)`), "scramble", 0.75},
	{regexp.MustCompile(`(^|_)(salary|wage|income|balance|net_worth|compensation)$`), "numeric_noise", 0.6},
	{regexp.MustCompile(`(^|_)(notes?|comments?|remarks?|description|message|body|memo|bio|feedback)$`), "free_text", 0.5},
	{regexp.MustCompile(`(^|_)(password|passwd|pwd|pass_?hash|password_hash|secret|api_?key|access_?token|refresh_?token|auth_?token|token|salt|private_key)$`), "null", 0.9},
}

// Normalize converts a column name or JSON path leaf to lower_snake.
func Normalize(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	name = strings.TrimSuffix(name, "[]")
	var b strings.Builder
	runes := []rune(name)
	for i, r := range runes {
		switch {
		case unicode.IsUpper(r):
			if i > 0 && (unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1]) ||
				(i+1 < len(runes) && unicode.IsLower(runes[i+1]) && unicode.IsUpper(runes[i-1]))) {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	for strings.Contains(out, "__") {
		out = strings.ReplaceAll(out, "__", "_")
	}
	return strings.Trim(out, "_")
}

// aboutNotOf matches columns that describe a piece of personal data rather
// than hold it: is_email_verified, phone_type, address_id, email_sent_at.
var aboutNotOf = regexp.MustCompile(`^(is|has|was|can|should|allow|num|count)_|_(verified|confirmed|valid|enabled|disabled|opt_?in|opt_?out|status|type|kind|count|flag|at|ts|length|len|format|source|pref|preference|bounced|sent)$`)

type valueRule struct {
	pattern string
	match   func(string) bool
	label   string
}

var (
	emailRe    = regexp.MustCompile(`^[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)
	ssnRe      = regexp.MustCompile(`^\d{3}-\d{2}-\d{4}$`)
	phoneRe    = regexp.MustCompile(`^\+?[\d\s().-]{7,20}(\s*(ext\.?|x)\s*\d+)?$`)
	ipv4Re     = regexp.MustCompile(`^(\d{1,3}\.){3}\d{1,3}(/\d{1,2})?$`)
	ipv6Re     = regexp.MustCompile(`^[0-9A-Fa-f:]*:[0-9A-Fa-f:]*:[0-9A-Fa-f:.]*$`)
	macRe      = regexp.MustCompile(`^([0-9A-Fa-f]{2}[:-]){5}[0-9A-Fa-f]{2}$`)
	uuidRe     = regexp.MustCompile(`^[0-9A-Fa-f]{8}-([0-9A-Fa-f]{4}-){3}[0-9A-Fa-f]{12}$`)
	urlRe      = regexp.MustCompile(`^https?://\S+$`)
	cardRe     = regexp.MustCompile(`^\d([ -]?\d){12,18}$`)
	oneLine    = regexp.MustCompile(`^.+,\s*[^,\d]+,\s*[A-Za-z]{2}\.?\s+\d{5}(-\d{4})?`)
	streetR    = regexp.MustCompile(`(?i)^\d+[A-Za-z]?\s+.*\b(st|street|ave|avenue|blvd|rd|road|dr|drive|ln|lane|ct|way|pl|hwy|pkwy|cir|ter)\b\.?`)
	embeddedRe = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+\.[A-Za-z]{2,}|\(\d{3}\)\s?\d{3}[-.]\d{4}|\b\d{3}[-.]\d{3}[-.]\d{4}\b|\b\d{3}-\d{2}-\d{4}\b`)
	wordsRe    = regexp.MustCompile(`^[\p{L}][\p{L}'’.-]*$`)
)

func luhn(s string) bool {
	sum, alt, n := 0, false, 0
	for i := len(s) - 1; i >= 0; i-- {
		c := s[i]
		if c < '0' || c > '9' {
			continue
		}
		d := int(c - '0')
		if alt {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		alt = !alt
		n++
	}
	return n >= 13 && sum%10 == 0
}

func phoneLike(s string) bool {
	if !phoneRe.MatchString(s) {
		return false
	}
	digits, punct := 0, 0
	for _, c := range s {
		if c >= '0' && c <= '9' {
			digits++
		} else {
			punct++
		}
	}
	// Bare digit strings are too ambiguous (IDs, ZIP+4, timestamps) unless
	// they are punctuated like a phone number.
	return digits >= 10 && digits <= 15 && punct > 0
}

// Rules are ordered from most to least specific; the first whose share of
// matching sample values is high enough wins.
var valueRules = []valueRule{
	{"email", emailRe.MatchString, "values look like email addresses"},
	{"ssn", ssnRe.MatchString, "values look like US Social Security numbers"},
	{"credit_card", func(s string) bool { return cardRe.MatchString(s) && luhn(s) }, "values are Luhn-valid card numbers"},
	{"uuid", uuidRe.MatchString, "values are UUIDs"},
	{"mac_address", macRe.MatchString, "values look like MAC addresses"},
	{"ip_address", func(s string) bool {
		return ipv4Re.MatchString(s) || (strings.Count(s, ":") >= 2 && ipv6Re.MatchString(s))
	}, "values look like IP addresses"},
	{"url", urlRe.MatchString, "values are URLs"},
	{"full_address", oneLine.MatchString, "values look like complete postal addresses"},
	{"street_address", streetR.MatchString, "values look like street addresses"},
	{"phone", phoneLike, "values look like phone numbers"},
}

func isFullName(s string) bool {
	parts := strings.Fields(strings.ReplaceAll(s, ",", " "))
	if len(parts) < 2 || len(parts) > 4 {
		return false
	}
	known := 0
	for _, p := range parts {
		if !wordsRe.MatchString(p) {
			return false
		}
		lc := strings.ToLower(strings.Trim(p, ".'"))
		if data.Given.Has(lc) || data.Family.Has(lc) {
			known++
		}
	}
	return known >= 2
}

// Column suggests a pattern for a column. An empty Pattern means nothing in
// the name or the sampled values suggested personal data.
func Column(name string, samples []string) Suggestion {
	var vals []string
	for _, s := range samples {
		if t := strings.TrimSpace(s); t != "" {
			vals = append(vals, t)
		}
	}
	share := func(f func(string) bool) float64 {
		if len(vals) == 0 {
			return 0
		}
		n := 0
		for _, v := range vals {
			if f(v) {
				n++
			}
		}
		return float64(n) / float64(len(vals))
	}

	best := Suggestion{}
	norm := Normalize(name)
	for _, r := range nameRules {
		if !aboutNotOf.MatchString(norm) && r.re.MatchString(norm) {
			best = Suggestion{r.pattern, r.weight, "column name \"" + name + "\""}
			break
		}
	}
	// A generic id column is never personal data on its name alone.
	if best.Pattern == "" && (norm == "id" || strings.HasSuffix(norm, "_id")) {
		return Suggestion{}
	}

	for _, r := range valueRules {
		s := share(r.match)
		if s < 0.6 {
			continue
		}
		conf := 0.5 + 0.45*s
		if best.Pattern == r.pattern {
			best.Confidence = 0.99
			best.Reason += "; " + r.label
			return best
		}
		// uuid values under an unremarkable column name are almost always
		// surrogate keys, which are not worth replacing by default.
		if r.pattern == "uuid" {
			break
		}
		if conf > best.Confidence {
			best = Suggestion{r.pattern, conf, r.label}
		}
		break
	}

	if best.Pattern == "" && len(vals) >= 3 {
		if s := share(isFullName); s >= 0.6 {
			return Suggestion{"full_name", 0.4 + 0.3*s, "values look like personal names"}
		}
	}
	// Prose that carries identifiers is worth selecting whatever the column
	// is called.
	if best.Pattern == "" || best.Pattern == "free_text" {
		if s := share(func(v string) bool { return len(v) > 20 && embeddedRe.MatchString(v) }); s > 0.02 {
			return Suggestion{"free_text", 0.7, "some values contain email addresses, phone numbers or SSNs"}
		}
	}
	// A name-based guess whose values plainly contradict it is downgraded.
	if best.Pattern == "state" && len(vals) > 0 {
		if share(func(v string) bool { _, ok := data.StateAbbr(v); return ok }) < 0.5 {
			best.Confidence = 0.4
			best.Reason += "; values are not US states, so city and postal codes will keep their format but not their geography"
		}
	}
	return best
}
