package server

import (
	"context"
	"testing"

	"github.com/abjelosevic88/pocket-homelab-money/internal/store"
)

// TestCoreLinkCrossSource: two apps that may both book transactions for the
// same person (Garage, and Places which may also read everything) can never
// change, delete, claim or replay a row the other one booked. A compromised
// app with transactions:write reaches its own rows only.
func TestCoreLinkCrossSource(t *testing.T) {
	fc := &fakeCore{}
	s, base, me := newLinkServer(t, fc.handler(t), nil)
	garage := &peer{t: t, base: base, token: "pcx_full"}
	places := &peer{t: t, base: base, token: "pcx_places"}

	var acct store.Account
	me.call("POST", "/api/v1/accounts", map[string]any{"name": "UniCredit", "currency": "BAM", "opening_balance": 100000}, &acct)
	var fuel, lunch store.Transaction
	if code, raw := garage.call("POST", "/api/v1/transactions", map[string]any{"kind": "expense", "account_id": acct.ID, "amount": 8000,
		"description": "Fuel", "external_id": "fuel:1"}, &fuel); code != 201 || fuel.Source != "garage" {
		t.Fatalf("garage create %d %s", code, raw)
	}
	if code, raw := places.call("POST", "/api/v1/transactions", map[string]any{"kind": "expense", "account_id": acct.ID, "amount": 1500,
		"description": "Lunch", "external_id": "visit:9"}, &lunch); code != 201 || lunch.Source != "places" {
		t.Fatalf("places create %d %s", code, raw)
	}

	// Writes to the other app's row: 404, whichever way round, and even when
	// the acting app may read every transaction (places has transactions:read).
	for _, c := range []struct {
		who *peer
		id  int64
	}{{places, fuel.ID}, {garage, lunch.ID}} {
		for _, m := range []string{"PUT", "DELETE"} {
			if code := c.who.status(m, "/api/v1/transactions/"+itoa(c.id), map[string]any{"amount": 1, "description": "changed"}); code != 404 {
				t.Fatalf("%s another app's transaction %d: %d, want 404", m, c.id, code)
			}
		}
	}
	// Without transactions:read, the other app's row can't even be read.
	if code := garage.status("GET", "/api/v1/transactions/"+itoa(lunch.ID), nil); code != 404 {
		t.Fatalf("garage read places' row: %d, want 404", code)
	}

	// Claiming: a create naming the other app as source, or carrying its
	// external id, books a new row under the caller's own name; it never
	// returns, replays or overwrites the other app's row.
	var claim store.Transaction
	if code, raw := places.call("POST", "/api/v1/transactions", map[string]any{"kind": "expense", "account_id": acct.ID, "amount": 8000,
		"description": "Fuel", "source": "garage", "external_id": "garage:fuel:1"}, &claim); code != 201 {
		t.Fatalf("claim create %d %s", code, raw)
	}
	if claim.ID == fuel.ID || claim.Source != "places" || claim.ExternalID != "places:garage:fuel:1" {
		t.Fatalf("a create took over garage's row: %+v", claim)
	}
	// An update can't hand a row to another app either (the source stays).
	var upd store.Transaction
	if code, raw := places.call("PUT", "/api/v1/transactions/"+itoa(lunch.ID), map[string]any{"source": "garage", "amount": 1600}, &upd); code != 200 || upd.Source != "places" {
		t.Fatalf("update changed the source: %d %s", code, raw)
	}

	// Garage's row is exactly as it booked it.
	got, err := s.store.GetTransaction(context.Background(), fuel.ID)
	if err != nil || got.Amount != 8000 || got.Description != "Fuel" || got.Source != "garage" {
		t.Fatalf("garage's row changed: %+v %v", got, err)
	}
	// Each app still manages its own.
	if code := garage.status("DELETE", "/api/v1/transactions/"+itoa(fuel.ID), nil); code != 204 {
		t.Fatalf("garage delete own %d", code)
	}
	if code := places.status("DELETE", "/api/v1/transactions/"+itoa(lunch.ID), nil); code != 204 {
		t.Fatalf("places delete own %d", code)
	}
}
