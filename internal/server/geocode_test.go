package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/abjelosevic88/pocket-homelab-money/internal/store"
)

func TestNormalizeAddress(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"Srpska br.111", "Srpska 111"},
		{"Ul.Milana Rakića Br.1", "Milana Rakića 1"},
		{"ulica Majke Jugovića broj 23", "Majke Jugovića 23"},
		{"Ulica  srpska broj 99", "srpska 99"},
		{"Ulica srpska broj 109", "srpska 109"},
		{"Ulica Vase Glušca broj 7", "Vase Glušca 7"},
		{"Ulica Marije Dimić 7 A", "Marije Dimić 7A"},
		{"Aleja Svetog Save br. 18", "Aleja Svetog Save 18"},
		{"Aleja svetog Save 69, TC \"M", "Aleja svetog Save 69"},
		{"Ulica Ivana Gorana Kovačića bb", "Ivana Gorana Kovačića"},
		{"Ul. Patre bb", "Patre"},
		{"Mladena Stojanovića bb", "Mladena Stojanovića"},
		{"Бошка Тошића 19", "Boška Tošića 19"},
		{"Јована Дучића 23а-25", "Jovana Dučića 23a-25"},
		{"Ulica Milana Kranovića broj 4", "Milana Kranovića 4"},
	}
	for _, tc := range cases {
		if got := normalizeAddress(tc.in); got != tc.want {
			t.Errorf("normalizeAddress(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIsCoarseGeo(t *testing.T) {
	if !isCoarseGeo("boundary", "administrative", "city") {
		t.Error("boundary/administrative/city must be coarse")
	}
	if !isCoarseGeo("place", "city", "city") {
		t.Error("place/city must be coarse")
	}
	if !isCoarseGeo("place", "suburb", "suburb") {
		t.Error("place/suburb must be coarse")
	}
	for _, ok := range [][3]string{
		{"shop", "bakery", "shop"},
		{"place", "house", "place"},
		{"highway", "residential", "residential"},
		{"amenity", "fuel", "amenity"},
		{"", "", ""},
	} {
		if isCoarseGeo(ok[0], ok[1], ok[2]) {
			t.Errorf("isCoarseGeo(%q, %q, %q) = true, want false", ok[0], ok[1], ok[2])
		}
	}
}

type geoRoundTripper struct {
	fn func(r *http.Request) (*http.Response, error)
}

func (g geoRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return g.fn(r) }

func TestGeocodePlaceEdgeCases(t *testing.T) {
	var transientFail atomic.Bool
	receiptTransport = geoRoundTripper{fn: func(r *http.Request) (*http.Response, error) {
		if transientFail.Load() {
			return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
		}
		q := r.URL.Query().Get("q")
		body := `[]`
		switch q {
		case "Srpska 111, Banja Luka":
			body = `[{"lat":"44.7698772","lon":"17.1984912","class":"shop","type":"bakery","addresstype":"shop","display_name":"Manja, 111, Srpska, Banja Luka"}]`
		case "Nepostojeca 99, Banja Luka", "Nepostojeca, Banja Luka":
			// Nominatim only returns the city center fallback: must be rejected.
			body = `[{"lat":"44.7720845","lon":"17.1917651","class":"boundary","type":"administrative","addresstype":"city","display_name":"Banja Luka, Bosna i Hercegovina"}]`
		case "Super-petrol, Banja Luka":
			body = `[
				{"lat":"44.7952765","lon":"17.1999203","class":"amenity","type":"fuel","addresstype":"amenity","display_name":"Super Petrol, 165a, Marka Lipovca, Banja Luka"},
				{"lat":"44.7708080","lon":"17.2100240","class":"amenity","type":"fuel","addresstype":"amenity","display_name":"Super Petrol, 4, Milana Karanovića, Banja Luka"},
				{"lat":"44.7813610","lon":"17.1892020","class":"amenity","type":"fuel","addresstype":"amenity","display_name":"Super Petrol, 183, Krajiških brigada, Banja Luka"}
			]`
		case "Chain Shop, Banja Luka":
			body = `[
				{"lat":"44.795","lon":"17.199","class":"shop","type":"supermarket","addresstype":"shop","display_name":"Chain Shop, 10, Prva ulica, Banja Luka"},
				{"lat":"44.760","lon":"17.180","class":"shop","type":"supermarket","addresstype":"shop","display_name":"Chain Shop, 20, Druga ulica, Banja Luka"}
			]`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
	}}
	defer func() { receiptTransport = nil }()

	c := newTestServer(t)
	ctx := context.Background()

	// 1. "Srpska br.111" normalizes to "Srpska 111" and hits Manja.
	la, ln, tr := c.srv.geocodePlace(ctx, "BA-SRP", "Srpska br.111", "Banja Luka", "Krajina Klas")
	if tr || la == nil || ln == nil || *la != 44.7698772 || *ln != 17.1984912 {
		t.Fatalf("Srpska br.111: got (%v, %v, transient=%v)", la, ln, tr)
	}

	// 2. City-center boundary fallback is rejected instead of pinning Banja Luka center.
	la, ln, tr = c.srv.geocodePlace(ctx, "BA-SRP", "Nepostojeca 99", "Banja Luka", "")
	if tr || la != nil || ln != nil {
		t.Fatalf("city fallback should be nil, got (%v, %v, transient=%v)", la, ln, tr)
	}

	// 3. Street typo ("Milana Kranovića" vs "Milana Karanovića") disambiguates multi-branch chain.
	la, ln, tr = c.srv.geocodePlace(ctx, "BA-SRP", "Ulica Milana Kranovića broj 4", "Banja Luka", "Super-petrol")
	if tr || la == nil || ln == nil || *la != 44.7708080 || *ln != 17.2100240 {
		t.Fatalf("typo branch match: got (%v, %v, transient=%v)", la, ln, tr)
	}

	// 4. Multi-branch chain with completely unmatched street does NOT guess a random branch.
	la, ln, tr = c.srv.geocodePlace(ctx, "BA-SRP", "Nepostojeca 99", "Banja Luka", "Chain Shop")
	if tr || la != nil || ln != nil {
		t.Fatalf("ambiguous chain should not guess, got (%v, %v, transient=%v)", la, ln, tr)
	}

	// 5. Transient 503 reports transientErr=true so caller retries later.
	transientFail.Store(true)
	la, ln, tr = c.srv.geocodePlace(ctx, "BA-SRP", "Srpska br.111", "Banja Luka", "Krajina Klas")
	if !tr || la != nil || ln != nil {
		t.Fatalf("503 should be transient, got (%v, %v, transient=%v)", la, ln, tr)
	}
}

func TestMultiBranchReceiptPins(t *testing.T) {
	sufBranch := func(counter uint32, loc, addr string) string {
		return fmt.Sprintf(`{"invoiceRequest":{"taxId":"4402700780002","businessName":"\"TROPIC MALOPRODAJA\" d.o.o. Banja Luka","locationName":%q,"address":%q,"city":"Banja Luka","cashier":"1","requestedBy":"TEST0001","invoiceType":0,"transactionType":0,
"payments":[{"paymentType":2,"amount":5.00}],"items":[{"name":"VODA","quantity":1,"unitPrice":5.00,"totalPrice":5.00,"gtin":"1"}]},
"invoiceResult":{"totalAmount":5.00,"invoiceNumber":"TEST0001-TEST0001-%d","signedBy":"TEST0001","sdcTime":%q},"journal":"","isValid":true}`,
			loc, addr, counter, receiptAt.Format("2006-01-02T15:04:05Z07:00"))
	}
	suf := &fakeSUF{receipts: map[uint32]string{
		31: sufBranch(31, `PJ "MOJ MARKET 19" Banja Luka`, "Ul. Jevrejska br. 58"),
		32: sufBranch(32, `P.J. "MOJ MARKET 27" Banja Luka`, "ulica Majke Jugovića broj 23"),
		33: sufBranch(33, `PJ "MOJ MARKET 19" Banja Luka`, "Ul. Jevrejska br. 58"),
	}}
	var geoCalls atomic.Int32
	receiptTransport = geoRoundTripper{fn: func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "nominatim.openstreetmap.org" {
			geoCalls.Add(1)
			q := r.URL.Query().Get("q")
			body := `[]`
			switch q {
			case "Jevrejska 58, Banja Luka":
				body = `[{"lat":"44.768572","lon":"17.196920","class":"shop","type":"supermarket","addresstype":"shop","display_name":"Moj Market, 58, Jevrejska, Banja Luka"}]`
			case "Majke Jugovića 23, Banja Luka":
				body = `[{"lat":"44.763052","lon":"17.201079","class":"shop","type":"supermarket","addresstype":"shop","display_name":"Moj Market, 23, Majke Jugovića, Banja Luka"}]`
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
		}
		return suf.RoundTrip(r)
	}}
	defer func() { receiptTransport = nil }()

	c := newTestServer(t)
	var bank store.Account
	c.do("POST", "/api/v1/accounts", map[string]any{"name": "UniCredit", "currency": "BAM"}, &bank)

	scan := func(counter uint32) (store.Receipt, store.Transaction) {
		var out scanOut
		if code := c.do("POST", "/api/v1/receipts/scan", map[string]any{"url": sufTestLink(counter, 5.00)}, &out); code != 201 {
			t.Fatalf("scan %d: status %d", counter, code)
		}
		c.settle()
		var r store.Receipt
		var tx store.Transaction
		c.do("GET", fmt.Sprintf("/api/v1/receipts/%d", out.Receipt.ID), nil, &r)
		c.do("GET", fmt.Sprintf("/api/v1/transactions/%d", out.Transaction.ID), nil, &tx)
		return r, tx
	}

	r1, tx1 := scan(31)
	r2, tx2 := scan(32)
	r3, tx3 := scan(33)

	if r1.Address != "Ul. Jevrejska br. 58" || tx1.Lat == nil || *tx1.Lat != 44.768572 {
		t.Fatalf("branch 1: addr=%q lat=%v", r1.Address, tx1.Lat)
	}
	if r2.Address != "ulica Majke Jugovića broj 23" || tx2.Lat == nil || *tx2.Lat != 44.763052 {
		t.Fatalf("branch 2: addr=%q lat=%v", r2.Address, tx2.Lat)
	}
	if r3.Address != "Ul. Jevrejska br. 58" || tx3.Lat == nil || *tx3.Lat != 44.768572 {
		t.Fatalf("branch 1 repeat: addr=%q lat=%v", r3.Address, tx3.Lat)
	}
	if geoCalls.Load() != 2 {
		t.Fatalf("expected 2 Nominatim lookups (1 per distinct branch, repeat cached), got %d", geoCalls.Load())
	}
}
