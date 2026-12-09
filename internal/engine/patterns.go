package engine

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/NerfBlasters/pseudonom/internal/data"
)

// Roles let patterns in one row find each other: an email is rebuilt from the
// row's name columns, a ZIP code from its city and state columns.
const (
	RoleGiven  = "given"
	RoleFamily = "family"
	RoleFull   = "full"
	RoleCity   = "city"
	RoleState  = "state"
	RoleZip    = "zip"
)

// Record gives a pattern access to the other values of the record it is
// working on. Values are the originals, never already-replaced ones.
type Record interface {
	// Role returns the value of the column bound to role within group.
	Role(group, role string) (string, bool)
}

// Ctx is the per-value context a pattern runs in.
type Ctx struct {
	Rec     Record
	Group   string            // which entity of the row this column belongs to
	Options map[string]string // per-column options from the config
	Anchor  string            // stable per-row key shared by the row's date columns
}

func (c *Ctx) role(role string) (string, bool) {
	if c == nil || c.Rec == nil {
		return "", false
	}
	v, ok := c.Rec.Role(c.Group, role)
	if !ok || strings.TrimSpace(v) == "" {
		return "", false
	}
	return v, true
}

func (c *Ctx) opt(name, def string) string {
	if c != nil {
		if v, ok := c.Options[name]; ok && v != "" {
			return v
		}
	}
	return def
}

func (c *Ctx) optBool(name string, def bool) bool {
	b, err := strconv.ParseBool(c.opt(name, ""))
	if err != nil {
		return def
	}
	return b
}

func (c *Ctx) optInt(name string, def int) int {
	n, err := strconv.Atoi(c.opt(name, ""))
	if err != nil {
		return def
	}
	return n
}

// child is the context for a value embedded in another one; it keeps the
// record and group but none of the outer column's options.
func (c *Ctx) child() *Ctx {
	if c == nil {
		return &Ctx{}
	}
	return &Ctx{Rec: c.Rec, Group: c.Group, Anchor: c.Anchor}
}

// Option describes a per-column setting a pattern understands.
type Option struct {
	Name        string `json:"name"`
	Default     string `json:"default"`
	Description string `json:"description"`
}

// Pattern is one way of replacing a value.
type Pattern struct {
	Name        string   `json:"name"`
	Label       string   `json:"label"`
	Category    string   `json:"category"`
	Description string   `json:"description"`
	Role        string   `json:"role,omitempty"`
	Options     []Option `json:"options,omitempty"`
	// Example is a value this pattern is typically used on.
	Example string `json:"example,omitempty"`
	// Lists names the word lists the pattern draws replacements from.
	Lists []string `json:"lists,omitempty"`
	// Row says which other columns of the row the pattern looks at, if any.
	Row string `json:"row,omitempty"`
	// ValueOnly is true when the same value gets the same replacement in
	// every column, which is what a key and its foreign keys need.
	ValueOnly bool `json:"value_only"`

	apply func(e *Engine, c *Ctx, v string) string
}

// Special pattern names handled by the row transformer rather than a function.
const (
	Keep = "keep"
	Null = "null"
)

var patterns = []Pattern{
	{Name: Keep, Label: "Keep unchanged", Category: "Basic",
		Description: "Copy the value through untouched. Use for columns that hold no personal data."},

	{Name: "given_name", Label: "First name", Category: "People", Role: RoleGiven,
		Description: "Replace with another first name of the same length and case. The same name always maps to the same replacement, in every table.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.givenName(v) }},
	{Name: "family_name", Label: "Last name", Category: "People", Role: RoleFamily,
		Description: "Replace with another surname of the same length and case. People who share a surname still share one afterwards. Hyphens, apostrophes and particles (van, de) are kept.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.familyName(v) }},
	{Name: "full_name", Label: "Full name", Category: "People", Role: RoleFull,
		Description: "Split into first and last names (\"First Last\" or \"Last, First\") and replace each part consistently with the first-name and last-name patterns. Titles and suffixes are kept.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.fullName(v) }},
	{Name: "email", Label: "Email address", Category: "People",
		Description: "Rebuild the address from the row's replacement name, keeping its pattern (jsmith, john.smith, smithj84). The company domain is replaced; public mail providers are kept.",
		Options:     []Option{{"preserve_public_domains", "true", "Keep gmail.com, outlook.com and other shared providers."}},
		apply:       func(e *Engine, c *Ctx, v string) string { return e.email(c, v) }},
	{Name: "username", Label: "Username / login", Category: "People",
		Description: "Rebuild the login from the row's replacement name when it is derived from it, otherwise replace it word by word. Always unique per original.",
		apply:       func(e *Engine, c *Ctx, v string) string { return e.username(c, v) }},
	{Name: "company", Label: "Company name", Category: "People",
		Description: "Replace the distinctive words and keep legal suffixes (Inc, LLC, Ltd) and punctuation.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.company(v) }},
	{Name: "date_of_birth", Label: "Date of birth", Category: "People",
		Description: "Keep the year, so ages stay correct, and move to another day of that year. The original format is kept.",
		Options:     []Option{{"day_first", "false", "Read 03/04/2020 as 3 April rather than March 4."}},
		apply:       func(e *Engine, c *Ctx, v string) string { return e.dateOfBirth(c, v) }},

	{Name: "phone", Label: "Phone number", Category: "Contact",
		Description: "Keep the formatting, country code and area code; replace the subscriber digits.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.phone(v) }},
	{Name: "street_address", Label: "Street address", Category: "Address",
		Description: "Replace house and unit numbers and the street name; keep directionals, street type (St, Ave), unit designators and punctuation. Same length as the original.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.street(v) }},
	{Name: "city", Label: "City", Category: "Address", Role: RoleCity,
		Description: "Replace with another real city in the same state, of similar length. Uses the row's state and postal code columns.",
		apply:       func(e *Engine, c *Ctx, v string) string { return e.city(c, v) }},
	{Name: "state", Label: "State (anchor, kept)", Category: "Address", Role: RoleState,
		Description: "Kept as-is. Marking the column tells the city and postal code patterns which state the row is in, so the replacement city and ZIP are real ones from that state.",
		apply:       func(_ *Engine, _ *Ctx, v string) string { return v }},
	{Name: "postal_code", Label: "ZIP / postal code", Category: "Address", Role: RoleZip,
		Description: "Replace with a real ZIP code belonging to the row's replacement city. Non-US codes keep their format (letters stay letters, digits stay digits).",
		apply:       func(e *Engine, c *Ctx, v string) string { return e.postalCode(c, v) }},
	{Name: "full_address", Label: "Address in one field", Category: "Address",
		Description: "For \"123 Main St, Springfield, IL 62704\" in a single column: the street, city and ZIP are each replaced and still agree with the state.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.fullAddress(v) }},

	{Name: "ssn", Label: "US Social Security number", Category: "Identifiers",
		Description: "Replace with another structurally valid SSN in the same punctuation.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.ssn(v) }},
	{Name: "credit_card", Label: "Payment card number", Category: "Identifiers",
		Description: "Keep the issuer prefix, length and separators; replace the account digits. Luhn-valid numbers stay valid.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.creditCard(v) }},
	{Name: "uuid", Label: "UUID / hex identifier", Category: "Identifiers",
		Description: "Remap hex digits, keeping dashes, case and the UUID version. Consistent across tables, so keys still join.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.uuid(v) }},
	{Name: "scramble", Label: "Scramble (keep format)", Category: "Identifiers",
		Description: "Generic format-preserving replacement: letters become letters of the same case, digits become digits, everything else stays. Good for account numbers, licence plates, policy IDs.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.scramble("scramble", v) }},
	{Name: "token", Label: "Opaque token", Category: "Identifiers",
		Description: "Replace with a keyed hex digest. The value stays joinable but keeps nothing of its original form.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.token(v) }},

	{Name: "ip_address", Label: "IP address", Category: "Network",
		Description: "Replace IPv4 and IPv6 addresses. Private ranges stay private, public stay public, CIDR suffixes are kept.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.ip(v) }},
	{Name: "mac_address", Label: "MAC address", Category: "Network",
		Description: "Keep the vendor prefix and separators; replace the device part.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.mac(v) }},
	{Name: "hostname", Label: "Hostname / domain", Category: "Network",
		Description: "Replace the organization's domain and machine names; keep the public suffix (.com, .co.uk) and generic labels (www, mail).",
		apply:       func(e *Engine, c *Ctx, v string) string { return e.hostname(c, v) }},
	{Name: "url", Label: "URL", Category: "Network",
		Description: "Replace the host and scramble credentials and query values. The path is kept.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.url(v) }},

	{Name: "date", Label: "Date / timestamp", Category: "Values",
		Description: "Shift by a few days. All date columns in a row move together, so intervals and ordering are preserved. Time of day and format are kept.",
		Options: []Option{
			{"max_days", "30", "Largest shift, in days, in either direction."},
			{"consistency", "row", "\"row\": one shift per row. \"value\": the same date always shifts the same way."},
			{"day_first", "false", "Read 03/04/2020 as 3 April rather than March 4."},
		},
		apply: func(e *Engine, c *Ctx, v string) string { return e.date(c, v) }},
	{Name: "numeric_noise", Label: "Number (add noise)", Category: "Values",
		Description: "Move the number by a small random percentage, keeping sign, decimal places and any currency symbol. For salaries, balances, amounts.",
		Options:     []Option{{"percent", "10", "Largest change, as a percentage."}},
		apply:       func(e *Engine, c *Ctx, v string) string { return e.numericNoise(c, v) }},
	{Name: "free_text", Label: "Free text", Category: "Values",
		Description: "Best effort for notes, comments and documents: replaces emails, URLs, IPs, SSNs, card and US-style phone numbers found in the text, the names from the row's own name columns, and every string listed in the row's entities column. Other names, places and organizations are not detected.",
		Options: []Option{
			{"dates", "false", "Also shift dates written in the text (2024-03-17, 03/17/2024, March 17, 2024, 17th of March 2024) with the row's other dates."},
			{"international_phones", "false", "Also replace phone numbers written with a + country code or a (0…) trunk prefix."},
			{"ids", "false", "Also scramble ID-like tokens: 6 or more characters with at least 4 digits (passport, account, record numbers). May also catch amounts and codes."},
			{"day_first", "false", "With dates: read 03/04/2020 as 3 April rather than March 4."},
		},
		apply: func(e *Engine, c *Ctx, v string) string { return e.freeText(c, v) }},
	{Name: "entities", Label: "Entity list (for free text)", Category: "Values", Role: RoleEntities,
		Description: "A per-row list of the sensitive strings in that row's text, such as an annotation column: JSON object keys, a JSON array of strings, or one entry per line or semicolon. free_text replaces each listed string wherever it occurs in the row: names, places and organizations become realistic names, emails, dates, phone numbers and addresses use their own patterns, identifiers get new digits. Other entries (a condition, a role) are kept so the text keeps its meaning. This column gets the same replacements (JSON stays valid; character offsets in it do not).",
		Options:     []Option{{"scramble_unrecognized", "false", "Also scramble listed entries that are not names, contact details, dates, addresses or identifiers, and the letters of identifiers. Removes more, but the text loses its meaning."}},
		apply:       func(e *Engine, c *Ctx, v string) string { return e.entities(c, v) }},
	{Name: "mask", Label: "Mask with asterisks", Category: "Basic",
		Description: "Replace every letter and digit with *. Keeps length and basic punctuation only.",
		apply:       func(e *Engine, _ *Ctx, v string) string { return e.mask(v) }},
	{Name: "fixed", Label: "Fixed value", Category: "Basic",
		Description: "Replace every value with the same constant.",
		Options:     []Option{{"value", "", "The constant to write."}},
		apply:       func(_ *Engine, c *Ctx, _ string) string { return c.opt("value", "") }},
	{Name: Null, Label: "Set to NULL", Category: "Basic",
		Description: "Discard the value entirely (NULL in databases, null in JSON, empty in CSV)."},
}

// extras holds the reference details of each pattern: an example value, the
// word lists it draws on and the row columns it reads.
var extras = map[string]struct {
	example string
	lists   []string
	row     string
}{
	Keep:             {example: "Gold tier"},
	"given_name":     {example: "Maria", lists: []string{data.ListGiven}},
	"family_name":    {example: "Hernandez-O'Neil", lists: []string{data.ListFamily}},
	"full_name":      {example: "Dr. Maria Hernandez", lists: []string{data.ListGiven, data.ListFamily}},
	"email":          {example: "maria.hernandez@acme-widgets.com", lists: []string{data.ListGiven, data.ListFamily, data.ListAdjectives, data.ListNouns}, row: "the row's first, last or full name columns"},
	"username":       {example: "mhernandez84", lists: []string{data.ListGiven, data.ListFamily}, row: "the row's first, last or full name columns"},
	"company":        {example: "Acme Widgets, LLC", lists: []string{data.ListAdjectives, data.ListNouns}},
	"date_of_birth":  {example: "1984-03-17"},
	"phone":          {example: "+1 (217) 555-0142"},
	"street_address": {example: "1420 N Oak Street, Apt 4B", lists: []string{data.ListStreets}},
	"city":           {example: "Springfield", lists: []string{data.ListPlaces}, row: "the row's state and postal code columns"},
	"state":          {example: "IL"},
	"postal_code":    {example: "62704", lists: []string{data.ListPlaces}, row: "the row's city and state columns"},
	"full_address":   {example: "1420 N Oak Street, Springfield, IL 62704", lists: []string{data.ListStreets, data.ListPlaces}},
	"ssn":            {example: "078-05-1120"},
	"credit_card":    {example: "4111 1111 1111 1111"},
	"uuid":           {example: "3f2b8c1e-9a4d-4e7b-8f21-6c5d0a9b7e34"},
	"scramble":       {example: "AB-4471-KQ"},
	"token":          {example: "cust_8841"},
	"ip_address":     {example: "203.0.113.42"},
	"mac_address":    {example: "00:1A:2B:3C:4D:5E"},
	"hostname":       {example: "mail.acme-widgets.com", lists: []string{data.ListAdjectives, data.ListNouns}, row: "the row's name columns, for machine names such as maria-laptop"},
	"url":            {example: "https://portal.acme-widgets.com/account?id=8841", lists: []string{data.ListAdjectives, data.ListNouns}},
	"date":           {example: "2024-03-17 14:05:00", row: "the row's other replaced columns, which decide how far the row's dates move"},
	"numeric_noise":  {example: "$84,250.00"},
	"free_text":      {example: "Call Maria on (217) 555-0142 or write to maria.hernandez@acme-widgets.com", lists: []string{data.ListGiven, data.ListFamily, data.ListAdjectives, data.ListNouns}, row: "the row's name columns and entities column, whose values are found in the text"},
	"entities":       {example: `{"Maria Hernandez": [], "Springfield": []}`, lists: []string{data.ListGiven, data.ListFamily}, row: "none; the row's free_text columns read it"},
	"mask":           {example: "AB-4471-KQ"},
	"fixed":          {example: "anything"},
	Null:             {example: "anything"},
}

func init() {
	for i := range patterns {
		p := &patterns[i]
		x := extras[p.Name]
		p.Example, p.Lists, p.Row = x.example, x.lists, x.row
		p.ValueOnly = ValueOnly(p.Name, nil)
	}
}

// exampleRow is the row the reference examples are worked in, so that an
// email can be shown following its name and a ZIP code its city.
type exampleRow struct{}

func (exampleRow) Role(_, role string) (string, bool) {
	switch role {
	case RoleGiven:
		return "Maria", true
	case RoleFamily:
		return "Hernandez", true
	case RoleCity:
		return "Springfield", true
	case RoleState:
		return "IL", true
	case RoleZip:
		return "62704", true
	}
	return "", false
}

// Try applies a pattern to one value outside any table, for the pattern
// reference. With inRow the value is treated as part of the example row
// (Maria Hernandez of Springfield, IL 62704).
func (e *Engine) Try(name string, options map[string]string, v string, inRow bool) (string, error) {
	if _, ok := byName[name]; !ok {
		return "", fmt.Errorf("unknown pattern %q", name)
	}
	switch name {
	case Keep:
		return v, nil
	case Null:
		return "", nil
	}
	c := &Ctx{Options: options, Anchor: "example"}
	if inRow {
		c.Rec = exampleRow{}
	}
	return e.Apply(name, c, v), nil
}

var byName = func() map[string]*Pattern {
	m := map[string]*Pattern{}
	for i := range patterns {
		m[patterns[i].Name] = &patterns[i]
	}
	return m
}()

// Patterns lists every pattern in display order.
func Patterns() []Pattern { return append([]Pattern(nil), patterns...) }

// Lookup returns the named pattern.
func Lookup(name string) (*Pattern, bool) {
	p, ok := byName[name]
	return p, ok
}

// Names returns the pattern names, sorted.
func Names() []string {
	out := make([]string, 0, len(patterns))
	for _, p := range patterns {
		out = append(out, p.Name)
	}
	sort.Strings(out)
	return out
}

// LearnsFromRow reports whether the pattern's result depends on the name
// columns of its row, so that tables with names must be read first.
func LearnsFromRow(name string) bool {
	return name == "email" || name == "username" || name == "hostname"
}

// ValueOnly reports whether a pattern's result depends on nothing but the
// value (and the key), so that the same value gets the same replacement in
// any column of any table. Only such patterns can be used on a key and on
// the foreign keys that point at it. email, username and hostname qualify
// because row-derived results are learned up front and then reused.
func ValueOnly(name string, options map[string]string) bool {
	switch name {
	case "given_name", "family_name", "full_name", "email", "username", "company", "phone",
		"street_address", "full_address", "ssn", "credit_card", "uuid", "scramble", "token",
		"ip_address", "mac_address", "hostname", "url", "date_of_birth":
		return true
	case "date":
		return options["consistency"] == "value"
	}
	return false
}

// ValueOnlyPatterns lists the patterns for which ValueOnly holds whatever
// their options.
func ValueOnlyPatterns() []string {
	var out []string
	for _, p := range patterns {
		if ValueOnly(p.Name, nil) {
			out = append(out, p.Name)
		}
	}
	return out
}

// IsDate reports whether the pattern moves dates.
func IsDate(name string) bool { return name == "date" || name == "date_of_birth" }

// Apply runs the named pattern on one non-empty string value. Keep and Null
// are the caller's responsibility.
func (e *Engine) Apply(name string, c *Ctx, v string) string {
	p, ok := byName[name]
	if !ok || p.apply == nil {
		return v
	}
	if strings.TrimSpace(v) == "" {
		return v
	}
	if c == nil {
		c = &Ctx{}
	}
	if ns := c.opt("namespace", ""); ns != "" {
		// A namespace separates this column's mapping from other columns
		// using the same pattern.
		return p.apply(e.sub(ns), c, v)
	}
	return p.apply(e, c, v)
}

// sub returns the engine for a namespace: an independent key and claim
// table, created once so its mappings stay injective for the whole run.
func (e *Engine) sub(ns string) *Engine {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.subs == nil {
		e.subs = map[string]*Engine{}
	}
	if e.subs[ns] == nil {
		s := e.seed("namespace", ns, 0)
		e.subs[ns] = NewWithLists(s[:], e.lists)
	}
	return e.subs[ns]
}
