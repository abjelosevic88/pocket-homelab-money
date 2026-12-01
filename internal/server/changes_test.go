package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"

	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
	"github.com/abjelosevic88/pocket-homelab-money/internal/store"
)

// The change feed (GET /api/v1/pocket/changes) is the export, only what
// changed: its records must be the export's elements, its scope the
// export's, and it opens to move:export links only.

// feedCore is Pocket Move's fake Core plus a transactions:read link for Alice.
func feedCore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/introspect" {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), `"pcx_read_alice"`) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "kind": "delegated", "scope": "transactions:read", "audience": "money",
					"user": map[string]any{"id": 1, "email": "alice@example.com", "name": "alice"},
					"app":  map[string]any{"id": 7, "slug": "insights", "name": "Pocket Insights"}})
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		next.ServeHTTP(w, r)
	})
}

type feedAnswer struct {
	Format  string         `json:"format"`
	Cursor  string         `json:"cursor"`
	Reset   bool           `json:"reset"`
	Full    bool           `json:"full"`
	More    bool           `json:"more"`
	Meta    map[string]any `json:"meta"`
	Changes []struct {
		Kind   string          `json:"kind"`
		ID     string          `json:"id"`
		Op     string          `json:"op"`
		Record json.RawMessage `json:"record"`
	} `json:"changes"`
}

func readChanges(t *testing.T, p *peer, query string) feedAnswer {
	t.Helper()
	var out feedAnswer
	if code, raw := p.call("GET", core.ChangesPath+query, nil, &out); code != 200 || out.Format != core.ChangesFormat || out.More {
		t.Fatalf("changes%s: %d %s", query, code, raw)
	}
	return out
}

// exportElements is the export's top level and, per kind, its elements in order.
type exportElem struct {
	id  string
	raw json.RawMessage
}

func readExport(t *testing.T, p *peer) (map[string]json.RawMessage, map[string][]exportElem) {
	t.Helper()
	code, raw := p.get("/api/v1/export/money.json")
	if code != 200 {
		t.Fatalf("export %d %s", code, raw)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	out := map[string][]exportElem{}
	for kind, key := range map[string]string{"category": "categories", "transaction": "transactions"} {
		var list []json.RawMessage
		if err := json.Unmarshal(top[key], &list); err != nil {
			t.Fatal(err)
		}
		for _, el := range list {
			var x struct {
				ID json.Number `json:"id"`
			}
			_ = json.Unmarshal(el, &x)
			out[kind] = append(out[kind], exportElem{id: x.ID.String(), raw: el})
		}
	}
	return top, out
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

type feedFixture struct {
	s                   *Server
	alice, bob          *peer // API tokens: they book
	aliceOut, bobOut    *peer // move:export links: they read
	aliceIn, aliceRead  *peer
	bam, eur, bobAcct   store.Account
	bobShared           store.Account
	food, bakery, wages store.Category
	tx                  map[string]int64 // description → id
	aliceID             int64
}

// newFeedFixture: Alice has two accounts (BAM, EUR), categories with a
// parent, expenses in both currencies, a transfer, a split and a tagged
// expense; Bob has his own account and categories, and shares one more
// account with Alice.
func newFeedFixture(t *testing.T) *feedFixture {
	t.Helper()
	s, base, _ := newMoveServerWith(t, feedCore)
	ctx := context.Background()
	f := &feedFixture{s: s, tx: map[string]int64{}}
	ua, err := s.firstOrSystemUser(ctx, "alice@example.com", "alice") // the names their links carry
	if err != nil {
		t.Fatal(err)
	}
	ub, err := s.firstOrSystemUser(ctx, "bob@example.com", "bob")
	if err != nil {
		t.Fatal(err)
	}
	f.aliceID = ua.ID
	ta, _, _ := s.store.CreateAPIToken(ctx, ua.ID, "test")
	tb, _, _ := s.store.CreateAPIToken(ctx, ub.ID, "test")
	f.alice, f.bob = &peer{t: t, base: base, token: ta}, &peer{t: t, base: base, token: tb}
	f.aliceOut, f.bobOut = &peer{t: t, base: base, token: "pcx_out_alice"}, &peer{t: t, base: base, token: "pcx_out_bob"}
	f.aliceIn, f.aliceRead = &peer{t: t, base: base, token: "pcx_in_alice"}, &peer{t: t, base: base, token: "pcx_read_alice"}

	must := func(p *peer, method, path string, body, out any) {
		t.Helper()
		if code, raw := p.call(method, path, body, out); code >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
	}
	must(f.alice, "POST", "/api/v1/accounts", map[string]any{"name": "UniCredit", "currency": "BAM", "opening_balance": 100000}, &f.bam)
	must(f.alice, "POST", "/api/v1/accounts", map[string]any{"name": "Devizni", "currency": "EUR", "kind": "savings"}, &f.eur)
	must(f.alice, "POST", "/api/v1/categories", map[string]any{"name": "Hrana"}, &f.food)
	must(f.alice, "POST", "/api/v1/categories", map[string]any{"name": "Pekara", "parent_id": f.food.ID}, &f.bakery)
	must(f.alice, "POST", "/api/v1/categories", map[string]any{"name": "Plata", "kind": "income"}, &f.wages)
	must(f.bob, "POST", "/api/v1/accounts", map[string]any{"name": "Bob's", "currency": "BAM"}, &f.bobAcct)
	must(f.bob, "POST", "/api/v1/accounts", map[string]any{"name": "Household", "currency": "BAM"}, &f.bobShared)
	must(f.bob, "POST", "/api/v1/categories", map[string]any{"name": "Bob food"}, nil)
	must(f.bob, "PUT", "/api/v1/accounts/"+itoa(f.bobShared.ID)+"/members", map[string]any{"members": []map[string]any{{"user_id": ua.ID, "role": "viewer"}}}, nil)

	book := func(p *peer, tx map[string]any) {
		t.Helper()
		var out store.Transaction
		must(p, "POST", "/api/v1/transactions", tx, &out)
		f.tx[out.Description] = out.ID
	}
	book(f.alice, map[string]any{"kind": "expense", "account_id": f.bam.ID, "amount": 900, "description": "Kafa", "category_id": f.bakery.ID, "date": "2026-11-01", "tags": []string{"posao"}})
	book(f.alice, map[string]any{"kind": "income", "account_id": f.bam.ID, "amount": 250000, "description": "Plata", "category_id": f.wages.ID, "date": "2026-11-02"})
	book(f.alice, map[string]any{"kind": "transfer", "account_id": f.bam.ID, "to_account_id": f.eur.ID, "amount": 19558, "description": "Štednja", "date": "2026-11-03"})
	book(f.alice, map[string]any{"kind": "expense", "account_id": f.eur.ID, "amount": 1250, "description": "Muzej", "date": "2026-11-04"})
	book(f.alice, map[string]any{"kind": "expense", "account_id": f.bam.ID, "amount": 5000, "description": "Ručak", "date": "2026-11-05",
		"splits": []map[string]any{{"category_id": f.food.ID, "amount": 3000}, {"category_id": f.bakery.ID, "amount": 2000}}})
	book(f.bob, map[string]any{"kind": "expense", "account_id": f.bobAcct.ID, "amount": 700, "description": "Bob private", "date": "2026-11-02"})
	book(f.bob, map[string]any{"kind": "expense", "account_id": f.bobShared.ID, "amount": 4200, "description": "Struja", "date": "2026-11-03"})
	s.receiptWork.Wait()
	// a link's first call settles its person (name, email): a change of
	// created_by_name, which is not what the tests look at
	f.aliceOut.get(core.PortablePath)
	f.bobOut.get(core.PortablePath)
	return f
}

// The full listing is the export, element by element.
func TestChangeFeedFullEqualsExport(t *testing.T) {
	f := newFeedFixture(t)
	for _, who := range []struct {
		name string
		p    *peer
	}{{"alice", f.aliceOut}, {"bob", f.bobOut}} {
		full := readChanges(t, who.p, "?full=1")
		top, elems := readExport(t, who.p)
		if !full.Full || full.Reset || full.Cursor == "" {
			t.Fatalf("%s: full=%v reset=%v cursor=%q", who.name, full.Full, full.Reset, full.Cursor)
		}
		// meta: the export's top-level facts (it has no schema_version)
		for _, k := range []string{"app", "version", "home_currency"} {
			if b, _ := json.Marshal(full.Meta[k]); !sameJSON(b, top[k]) {
				t.Fatalf("%s: meta %s = %s, export %s", who.name, k, b, top[k])
			}
		}
		if full.Meta["app"] != "pocket-money" || full.Meta["exported_at"] == "" || full.Meta["exported_at"] == nil || len(full.Meta) != 4 {
			t.Fatalf("%s: meta %v", who.name, full.Meta)
		}
		got := map[string][]exportElem{}
		for _, ch := range full.Changes {
			if ch.Op != "upsert" {
				t.Fatalf("%s: full listing has %s", who.name, ch.Op)
			}
			got[ch.Kind] = append(got[ch.Kind], exportElem{id: ch.ID, raw: ch.Record})
		}
		for _, kind := range []string{"category", "transaction"} {
			if len(got[kind]) != len(elems[kind]) || len(got[kind]) == 0 {
				t.Fatalf("%s: %d %s in the feed, %d in the export", who.name, len(got[kind]), kind, len(elems[kind]))
			}
			for i := range elems[kind] {
				if got[kind][i].id != elems[kind][i].id || !sameJSON(got[kind][i].raw, elems[kind][i].raw) {
					t.Fatalf("%s: %s #%d\nfeed   %s %s\nexport %s %s", who.name, kind, i, got[kind][i].id, got[kind][i].raw, elems[kind][i].id, elems[kind][i].raw)
				}
			}
		}
		if len(full.Changes) != len(got["category"])+len(got["transaction"]) {
			t.Fatalf("%s: unknown kinds in %+v", who.name, full.Changes)
		}
	}

	// the scope: Alice has her own and the shared account's, never Bob's own
	_, alice := readExport(t, f.aliceOut)
	has := map[string]bool{}
	currencies := map[string]bool{}
	parents := 0
	for _, e := range alice["transaction"] {
		var x store.Transaction
		_ = json.Unmarshal(e.raw, &x)
		has[x.Description], currencies[x.Currency] = true, true
	}
	for _, e := range alice["category"] {
		var c store.Category
		_ = json.Unmarshal(e.raw, &c)
		if c.ParentID != nil {
			parents++
		}
		if c.Name == "Bob food" {
			t.Fatal("Bob's category in Alice's listing")
		}
	}
	if !has["Kafa"] || !has["Struja"] || has["Bob private"] || len(alice["transaction"]) != 6 || !currencies["BAM"] || !currencies["EUR"] || parents != 1 {
		t.Fatalf("alice's listing: %v %v (%d tx), %d children", has, currencies, len(alice["transaction"]), parents)
	}
}

// From a cursor: only what changed, as the export now has it, deletions
// included, and nothing of what changed for somebody else.
func TestChangeFeedSinceCursor(t *testing.T) {
	f := newFeedFixture(t)
	first := readChanges(t, f.aliceOut, "")
	if !first.Reset || first.Cursor == "" || len(first.Changes) != 0 {
		t.Fatalf("no cursor: %+v", first)
	}
	bobFirst := readChanges(t, f.bobOut, "")
	if again := readChanges(t, f.aliceOut, "?since="+first.Cursor); again.Reset || len(again.Changes) != 0 {
		t.Fatalf("nothing changed: %+v", again)
	}

	must := func(p *peer, method, path string, body any) {
		t.Helper()
		if code, raw := p.call(method, path, body, nil); code >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
	}
	id := func(d string) string { return itoa(f.tx[d]) }
	// an update, an insert, a delete
	must(f.alice, "PUT", "/api/v1/transactions/"+id("Kafa"), map[string]any{"description": "Kafa Ministry"})
	var made store.Transaction
	if code, raw := f.alice.call("POST", "/api/v1/transactions", map[string]any{"kind": "expense", "account_id": f.bam.ID, "amount": 300, "description": "Kifla", "date": "2026-11-06"}, &made); code != 201 {
		t.Fatalf("new tx %d %s", code, raw)
	}
	must(f.alice, "DELETE", "/api/v1/transactions/"+id("Ručak"), nil)
	// a table a computed field comes from: the EUR account's currency is the
	// "currency" of its expense and the "to_currency" of the transfer into it
	if _, err := f.s.store.DB.Exec(`UPDATE accounts SET currency = 'USD' WHERE id = ?`, f.eur.ID); err != nil {
		t.Fatal(err)
	}
	// Bob: his own account (not Alice's), and the shared one (Alice's too)
	must(f.bob, "PUT", "/api/v1/transactions/"+id("Bob private"), map[string]any{"description": "Bob private 2"})
	var shared store.Transaction
	if code, raw := f.bob.call("POST", "/api/v1/transactions", map[string]any{"kind": "expense", "account_id": f.bobShared.ID, "amount": 6100, "description": "Voda", "date": "2026-11-06"}, &shared); code != 201 {
		t.Fatalf("shared tx %d %s", code, raw)
	}
	f.s.receiptWork.Wait()

	got := readChanges(t, f.aliceOut, "?since="+first.Cursor)
	if got.Reset || got.Full || got.Cursor == first.Cursor {
		t.Fatalf("since: %+v", got)
	}
	want := map[string]string{
		"transaction:" + id("Kafa"):      "upsert",
		"transaction:" + itoa(made.ID):   "upsert",
		"transaction:" + id("Ručak"):     "delete",
		"transaction:" + id("Muzej"):     "upsert",
		"transaction:" + id("Štednja"):   "upsert",
		"transaction:" + itoa(shared.ID): "upsert",
		"category:" + itoa(f.food.ID):    "upsert", // tx_count: Ručak was booked in it
		"category:" + itoa(f.bakery.ID):  "upsert", // Kafa's update writes its category_id (same count: listed all the same)
	}
	checkFeed(t, "alice", f.aliceOut, got, want)
	for _, ch := range got.Changes {
		var x store.Transaction
		if ch.Kind != "transaction" || json.Unmarshal(ch.Record, &x) != nil {
			continue
		}
		if x.ID == f.tx["Muzej"] && x.Currency != "USD" || x.ID == f.tx["Štednja"] && x.ToCurrency != "USD" || x.ID == f.tx["Kafa"] && x.Description != "Kafa Ministry" {
			t.Fatalf("stale record %s", ch.Record)
		}
	}
	bob := readChanges(t, f.bobOut, "?since="+bobFirst.Cursor)
	checkFeed(t, "bob", f.bobOut, bob, map[string]string{
		"transaction:" + id("Bob private"): "upsert",
		"transaction:" + itoa(shared.ID):   "upsert",
	})

	// renaming a parent category: it and its child (full_name); no
	// transaction shows the parent's name any more (Ručak is gone)
	cur := got.Cursor
	must(f.alice, "PUT", "/api/v1/categories/"+itoa(f.food.ID), map[string]any{"name": "Namirnice"})
	renamed := readChanges(t, f.aliceOut, "?since="+cur)
	checkFeed(t, "alice parent renamed", f.aliceOut, renamed, map[string]string{
		"category:" + itoa(f.food.ID):   "upsert",
		"category:" + itoa(f.bakery.ID): "upsert",
	})
	// renaming the child: it and the transaction booked in it (category_name)
	must(f.alice, "PUT", "/api/v1/categories/"+itoa(f.bakery.ID), map[string]any{"name": "Pekare", "parent_id": f.food.ID})
	renamed = readChanges(t, f.aliceOut, "?since="+renamed.Cursor)
	checkFeed(t, "alice child renamed", f.aliceOut, renamed, map[string]string{
		"category:" + itoa(f.bakery.ID): "upsert",
		"transaction:" + id("Kafa"):     "upsert",
	})

	// Bob stops sharing: the shared account's transactions are gone for Alice
	cur = renamed.Cursor
	must(f.bob, "PUT", "/api/v1/accounts/"+itoa(f.bobShared.ID)+"/members", map[string]any{"members": []map[string]any{}})
	unshared := readChanges(t, f.aliceOut, "?since="+cur)
	checkFeed(t, "alice unshared", f.aliceOut, unshared, map[string]string{
		"transaction:" + id("Struja"):    "delete",
		"transaction:" + itoa(shared.ID): "delete",
	})
	// deleting an account cascades to its transactions and the transfer into
	// it: deletions, named before the rows went
	must(f.alice, "DELETE", "/api/v1/accounts/"+itoa(f.eur.ID), nil)
	dropped := readChanges(t, f.aliceOut, "?since="+unshared.Cursor)
	checkFeed(t, "alice account deleted", f.aliceOut, dropped, map[string]string{
		"transaction:" + id("Muzej"):   "delete",
		"transaction:" + id("Štednja"): "delete",
	})
	// a link's own calls change nothing (its person is written only when
	// their name or email changed)
	if after := readChanges(t, f.aliceOut, "?since="+dropped.Cursor); len(after.Changes) != 0 {
		t.Fatalf("after the last cursor: %+v", after.Changes)
	}
}

// checkFeed: the answer lists exactly want (kind:id → op); each upsert is
// the export's element now, each deletion is not in the export.
func checkFeed(t *testing.T, who string, p *peer, got feedAnswer, want map[string]string) {
	t.Helper()
	_, elems := readExport(t, p)
	now := map[string]json.RawMessage{}
	for kind, list := range elems {
		for _, e := range list {
			now[kind+":"+e.id] = e.raw
		}
	}
	var listed []string
	for _, ch := range got.Changes {
		k := ch.Kind + ":" + ch.ID
		listed = append(listed, k+"="+ch.Op)
		switch ch.Op {
		case "upsert":
			if !sameJSON(ch.Record, now[k]) {
				t.Fatalf("%s: %s\nfeed   %s\nexport %s", who, k, ch.Record, now[k])
			}
		case "delete":
			if now[k] != nil {
				t.Fatalf("%s: %s deleted but in the export", who, k)
			}
		}
	}
	var expect []string
	for k, op := range want {
		expect = append(expect, k+"="+op)
	}
	sort.Strings(listed)
	sort.Strings(expect)
	if strings.Join(listed, " ") != strings.Join(expect, " ") {
		t.Fatalf("%s:\nlisted %v\nwant   %v", who, listed, expect)
	}
}

// Only a move:export link reaches the feed, and only with GET.
func TestChangeFeedLinkScope(t *testing.T) {
	f := newFeedFixture(t)
	if code, raw := f.aliceOut.get(core.ChangesPath + "?full=1"); code != 200 {
		t.Fatalf("move:export: %d %s", code, raw)
	}
	if code := f.aliceOut.status("POST", core.ChangesPath, nil); code != 403 && code != 405 {
		t.Fatalf("move:export POST = %d", code)
	}
	for name, p := range map[string]*peer{"move:import": f.aliceIn, "transactions:read": f.aliceRead} {
		if code := p.status("GET", core.ChangesPath+"?full=1", nil); code != 403 {
			t.Fatalf("%s = %d, want 403", name, code)
		}
	}
	// the transactions:read link itself works where it is meant to
	if code := f.aliceRead.status("GET", "/api/v1/transactions", nil); code != 200 {
		t.Fatalf("transactions:read on its own route = %d", code)
	}
	// the person's own session (an API token) reads it as well
	if code := f.alice.status("GET", core.ChangesPath+"?full=1", nil); code != 200 {
		t.Fatalf("own token = %d", code)
	}
}
