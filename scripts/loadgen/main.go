// Command loadgen writes fabricated customers.csv and orders.csv files for
// load testing. Every value is made up: names are drawn at random from the
// built-in lists, and numbers are random digits.
//
//	go run ./scripts/loadgen -customers 1000000 -dir /tmp/load
//
// Two orders are written per customer. Each order repeats its customer's
// email and name, so that a run has to keep them consistent across tables.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"

	"github.com/NerfBlasters/pseudonom/internal/data"
)

func title(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

func main() {
	n := flag.Int("customers", 100000, "number of customers; twice as many orders are written")
	dir := flag.String("dir", ".", "directory to write customers.csv and orders.csv into")
	flag.Parse()
	r := rand.New(rand.NewPCG(1, 2))
	geo := data.USGeo()
	var states []string
	for st := range data.States {
		if len(geo.ByState[st]) > 0 {
			states = append(states, st)
		}
	}
	// Map iteration order is random; sort so the same flags give the same files.
	for i := 1; i < len(states); i++ {
		for j := i; j > 0 && states[j] < states[j-1]; j-- {
			states[j], states[j-1] = states[j-1], states[j]
		}
	}
	domains := []string{"gmail.com", "outlook.com", "yahoo.com"}
	for i := 0; i < 400; i++ {
		domains = append(domains, data.Compounds.All[r.IntN(len(data.Compounds.All))]+".example")
	}
	types := []string{"St", "Ave", "Rd", "Blvd", "Ln", "Dr", "Ct"}
	digits := func(k int) string {
		b := make([]byte, k)
		for i := range b {
			b[i] = byte('0' + r.IntN(10))
		}
		return string(b)
	}
	create := func(name string) (*bufio.Writer, func()) {
		f, err := os.Create(filepath.Join(*dir, name))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		w := bufio.NewWriterSize(f, 1<<20)
		return w, func() { w.Flush(); f.Close() }
	}
	cw, closeC := create("customers.csv")
	ow, closeO := create("orders.csv")
	fmt.Fprintln(cw, "id,first_name,last_name,email,phone,street,city,state,zip,dob,ssn,card_number,balance,notes")
	fmt.Fprintln(ow, "id,customer_id,contact_email,ship_name,amount,created_at")
	order := 0
	for id := 1; id <= *n; id++ {
		first := data.Given.All[r.IntN(len(data.Given.All))]
		last := data.Family.All[r.IntN(len(data.Family.All))]
		var local string
		switch r.IntN(3) {
		case 0:
			local = first + "." + last
		case 1:
			local = first[:1] + last
		default:
			local = last + first[:1]
		}
		// The number keeps every address unique, as a real table would have it.
		email := fmt.Sprintf("%s%d@%s", local, id, domains[r.IntN(len(domains))])
		st := states[r.IntN(len(states))]
		city := geo.ByState[st][r.IntN(len(geo.ByState[st]))]
		phone := fmt.Sprintf("(%s) %s-%s", "2"+digits(2), "5"+digits(2), digits(4))
		street := fmt.Sprintf("%d %s %s", 1+r.IntN(9999), title(data.Streets.All[r.IntN(len(data.Streets.All))]), types[r.IntN(len(types))])
		notes := ""
		if r.IntN(10) == 0 {
			notes = "Asked to be called on " + phone + " or written to at " + email
		}
		fmt.Fprintf(cw, "%d,%s,%s,%s,%s,%s,%s,%s,%s,%04d-%02d-%02d,%s-%s-%s,4%s,%d.%02d,%s\n",
			id, title(first), title(last), email, phone, street, city.Name, st, city.Zips[r.IntN(len(city.Zips))],
			1940+r.IntN(65), 1+r.IntN(12), 1+r.IntN(28), digits(3), digits(2), digits(4), digits(15), r.IntN(100000), r.IntN(100), notes)
		for k := 0; k < 2; k++ {
			order++
			fmt.Fprintf(ow, "%d,%d,%s,%s %s,%d.%02d,20%02d-%02d-%02d %02d:%02d:%02d\n", order, id, email, title(first), title(last),
				1+r.IntN(900), r.IntN(100), 15+r.IntN(10), 1+r.IntN(12), 1+r.IntN(28), r.IntN(24), r.IntN(60), r.IntN(60))
		}
	}
	closeC()
	closeO()
}
