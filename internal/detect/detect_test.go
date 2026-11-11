package detect

import "testing"

func TestColumnNames(t *testing.T) {
	for name, want := range map[string]string{
		"first_name": "given_name", "FirstName": "given_name", "LAST_NAME": "family_name", "surname": "family_name",
		"Email": "email", "customer_email": "email", "emailAddress": "email", "phone_number": "phone", "MobilePhone": "phone",
		"zip": "postal_code", "PostalCode": "postal_code", "billing_city": "city", "State": "state",
		"dob": "date_of_birth", "DateOfBirth": "date_of_birth", "ssn": "ssn", "card_number": "credit_card",
		"ip_address": "ip_address", "username": "username", "ship_name": "full_name", "full_name": "full_name",
		"address_line_1": "street_address", "password_hash": "null", "user.contact.firstName": "given_name",
		"company_name": "company", "national_id": "ssn", "birth_date": "date_of_birth", "born_on": "date_of_birth",
		// Columns that merely contain a trigger word must not match.
		"id": "", "customer_id": "", "last_login": "", "created_at": "", "price": "", "status": "",
		"product_name": "", "file_name": "", "statement": "", "is_email_verified": "", "email_sent_at": "", "phone_type": "", "address_count": "",
	} {
		if got := Column(name, nil).Pattern; got != want {
			t.Errorf("Column(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestValues(t *testing.T) {
	for want, vals := range map[string][]string{
		"email":          {"a@x.example", "b.c@y.example", "d@z.example"},
		"ssn":            {"078-05-1120", "219-09-9999", "457-55-5462"},
		"credit_card":    {"4111 1111 1111 1111", "5500-0000-0000-0004", "340000000000009"},
		"ip_address":     {"10.0.0.1", "203.0.113.7", "fe80::1"},
		"phone":          {"(312) 555-0142", "312-555-0143", "+1 415 555 0199"},
		"street_address": {"12 Maple Ave", "77 Oak St", "9 Elm Court Dr"},
		"full_address":   {"12 Maple Ave, Springfield, IL 62704", "77 Oak St, Boston, MA 02108"},
		"full_name":      {"Alice Johnson", "Robert Smith", "Maria Garcia"},
		"free_text":      {"please call me back on 312-555-0142 after five", "nothing to see here at all, move along", "ok"},
		"":               {"1042", "88", "31337"},
	} {
		if got := Column("col_7", vals).Pattern; got != want {
			t.Errorf("values %q: got %q, want %q", vals, got, want)
		}
	}
	// Opaque keys are not personal data by default.
	if got := Column("id", []string{"3fa85f64-5717-4562-b3fc-2c963f66afa6"}); got.Pattern != "" {
		t.Errorf("a UUID key column was suggested as %q", got.Pattern)
	}
}

// The pattern reference shows these names to users, so each must really be
// suggested as the pattern it is listed under.
func TestHintsAreTrue(t *testing.T) {
	for pattern, h := range Hints {
		for _, name := range h.Names {
			if got := Column(name, nil).Pattern; got != pattern {
				t.Errorf("hint %q is listed under %s but is suggested as %q", name, pattern, got)
			}
		}
	}
}
