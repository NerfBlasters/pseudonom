package data

import (
	"strings"
	"testing"
)

func TestParseWords(t *testing.T) {
	got, err := ParseWords("\ufeff# names\nAsha\n\n  bo  chidi\nasha\r\n")
	if err != nil || strings.Join(got, ",") != "asha,bo,chidi" {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, bad := range []string{"", "# only a comment\n", "o'brien\n", "ok\nr2d2\n", "zoë\n", strings.Repeat("a", MaxWordLen+1)} {
		if _, err := ParseWords(bad); err == nil {
			t.Errorf("ParseWords(%q) should fail", bad)
		}
	}
	if _, err := ParseWords("fine\nnot-fine\n"); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("the error should name the line: %v", err)
	}
}

func TestNewLists(t *testing.T) {
	if l, err := NewLists(nil); err != nil || l != DefaultLists() {
		t.Fatalf("no custom lists should be the defaults: %v", err)
	}
	l, err := NewLists(map[string][]string{ListGiven: {"asha", "bo"}, ListNouns: {"kite"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Given.All) != 2 || len(l.Given.ByLen[4]) != 1 {
		t.Errorf("given pool: %v", l.Given.All)
	}
	// Built-in names are still recognized, but never offered.
	if !l.Given.Has("james") || !l.Given.Has("asha") {
		t.Error("a custom list should still recognize built-in names")
	}
	if l.Family != Family || l.Streets != Streets {
		t.Error("lists that were not replaced should be the built-in ones")
	}
	if !l.Compounds.Has("kite") || l.Compounds.Has("fox") || len(l.Compounds.All) != len(lines(adjectivesRaw))+1 {
		t.Errorf("compounds should be every adjective joined to the one noun, got %d", len(l.Compounds.All))
	}
	if len(Given.All) < 1000 {
		t.Error("the built-in list was modified")
	}
	for _, bad := range []map[string][]string{{ListPlaces: {"x"}}, {"nope": {"x"}}, {ListGiven: {}}} {
		if _, err := NewLists(bad); err == nil {
			t.Errorf("NewLists(%v) should fail", bad)
		}
	}
	for _, info := range ListInfos {
		if text, ok := BuiltinText(info.Name); !ok || len(text) < 100 {
			t.Errorf("no text for %s", info.Name)
		}
	}
}
