package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	mssql "github.com/microsoft/go-mssqldb"
	pq "github.com/parquet-go/parquet-go"
)

func TestPortableDecimal(t *testing.T) {
	l := portableLeaf{kind: pvDecimal, scale: 2, prec: 4}
	for _, c := range []struct {
		in   any
		want string
	}{
		{int64(-1234), "-12.34"}, {int64(5), "0.05"}, {[]byte{0xff, 0xff, 0xfb, 0x2e}, "-12.34"}, {[]byte{0, 0, 0, 0, 9}, "0.09"},
	} {
		got, err := l.value(c.in)
		if err != nil || got != c.want {
			t.Errorf("%v: got %v, %v; want %s", c.in, got, err, c.want)
		}
	}
	// Out of the declared precision, empty, or wider than any valid value.
	for _, in := range []any{int64(10000), []byte{0x01, 0x00, 0x00}, []byte{}, bytes.Repeat([]byte{0x7f}, 40)} {
		if _, err := l.value(in); err == nil {
			t.Errorf("%v: accepted", in)
		}
	}
	// A 40-byte buffer of sign extension around a small value is fine.
	wide := append(make([]byte, 39), 7)
	if got, err := l.value(wide); err != nil || got != "0.07" {
		t.Errorf("sign-extended: %v %v", got, err)
	}
	if decimalText(big.NewInt(-1), 3) != "-0.001" {
		t.Errorf("decimalText")
	}
}

func TestPortableUnsigned(t *testing.T) {
	l := portableLeaf{kind: pvUnsigned}
	if v, _ := l.value("9223372036854775808"); v != json.Number("9223372036854775808") {
		t.Errorf("2^63: %#v", v)
	}
	if v, _ := l.value("7"); v != int64(7) {
		t.Errorf("small: %#v", v)
	}
}

func TestPortableSampleBounded(t *testing.T) {
	type R struct {
		S string `parquet:"s"`
	}
	path := filepath.Join(t.TempDir(), "big.parquet")
	rows := make([]R, 8)
	for i := range rows {
		rows[i].S = strings.Repeat("x", 1000)
	}
	if err := pq.WriteFile(path, rows); err != nil {
		t.Fatal(err)
	}
	s, err := OpenParquet(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p, err := s.Portable()
	if err != nil {
		t.Fatal(err)
	}
	old := sampleLimit
	sampleLimit = 2500
	defer func() { sampleLimit = old }()
	got, err := p.Sample(context.Background(), "big", 8)
	if err != nil || len(got) != 2 {
		t.Errorf("sample kept %d rows (%v); the byte limit allows 2", len(got), err)
	}
}

func TestRefusedWithholdsValues(t *testing.T) {
	canary := "synthetic-canary"
	for _, c := range []struct {
		err  error
		want string
	}{
		{&pgconn.PgError{Code: "22P02", Message: `invalid input syntax for type uuid: "` + canary + `"`}, "SQLSTATE 22P02"},
		{&pgconn.PgError{Code: "23505", Message: "duplicate key", Detail: "Key (email)=(" + canary + ")", ConstraintName: "people_email_key", TableName: "people"}, "constraint people_email_key, table people"},
		{&mysql.MySQLError{Number: 1366, Message: "Incorrect integer value: '" + canary + "' for column 'n'"}, "MySQL error 1366"},
		{mssql.Error{Number: 2627, Message: "The duplicate key value is (" + canary + ")."}, "SQL Server error 2627"},
		{errors.New("trigger said " + canary), "refused the rows"},
	} {
		got := refused("people", c.err).Error()
		if strings.Contains(got, canary) || !strings.Contains(got, c.want) {
			t.Errorf("got %q, want it to mention %q and no value", got, c.want)
		}
	}
	if refused("t", nil) != nil || !errors.Is(refused("t", context.Canceled), context.Canceled) {
		t.Error("nil or cancellation")
	}
}
