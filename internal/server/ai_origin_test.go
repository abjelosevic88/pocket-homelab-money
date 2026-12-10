package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/abjelosevic88/pocket-homelab-core/sdk"

	"github.com/abjelosevic88/pocket-homelab-money/internal/ai"
	"github.com/abjelosevic88/pocket-homelab-money/internal/store"
)

const testSetupURL = "https://ai.test/settings/app-defaults#api-key"

// fakePocketAI answers like Pocket AI 0.155: background requests need the
// person's API key (403 api_key_required without one); clicks always run.
type fakePocketAI struct {
	hasKey     atomic.Bool
	mu         sync.Mutex
	background []bool // one per generation request, in order
}

func (f *fakePocketAI) requests() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.background...)
}

func (f *fakePocketAI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/api/v1/inference/models" {
		_ = json.NewEncoder(w).Encode(core.InferenceModels{DefaultModel: "sonnet", APIKey: f.hasKey.Load(), SetupURL: testSetupURL})
		return
	}
	var in core.InferenceRequest
	_ = json.NewDecoder(r.Body).Decode(&in)
	f.mu.Lock()
	f.background = append(f.background, in.Background)
	f.mu.Unlock()
	if in.Background && !f.hasKey.Load() {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, `{"error":"Pocket Money does this by itself, so it needs your Anthropic API key.","code":"api_key_required","setup_url":%q}`, testSetupURL)
		return
	}
	var parts []string
	for _, line := range strings.Split(in.Prompt, "\n") {
		var id int64
		if _, err := fmt.Sscanf(line, "#%d", &id); err == nil {
			parts = append(parts, fmt.Sprintf(`{"id":%d,"items":[{"name":"Krofna","quantity":1,"unit_price":2}]}`, id))
		}
	}
	text, _ := json.Marshal(`{"expenses":[` + strings.Join(parts, ",") + `],"findings":[]}`)
	fmt.Fprintf(w, `{"text":%s,"model":"pocket-ai/sonnet"}`, text)
}

// newPocketAIServer is Money linked to Pocket AI through a fake Core.
func newPocketAIServer(t *testing.T) (*Server, *fakePocketAI, context.Context, store.Account) {
	t.Helper()
	fake := &fakePocketAI{}
	aiSrv := httptest.NewServer(fake)
	t.Cleanup(aiSrv.Close)
	s, _, _ := newMoveServerWith(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/links/status":
				_ = json.NewEncoder(w).Encode([]core.LinkState{{App: "ai", Scope: core.InferenceScope, On: true, State: "on"}})
			case "/api/v1/links/token":
				_ = json.NewEncoder(w).Encode(core.LinkToken{AccessToken: "pcx_alice", URL: aiSrv.URL})
			default:
				next.ServeHTTP(w, r)
			}
		})
	})
	u := &store.User{Email: "alice@example.com", Name: "Alice", Role: "admin", PasswordHash: "x"}
	if err := s.store.CreateUser(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), userKey, u)
	acct := store.Account{OwnerID: u.ID, Name: "Cash", Kind: "cash", Currency: "BAM"}
	if err := s.store.CreateAccount(ctx, &acct); err != nil {
		t.Fatal(err)
	}
	rs := s.store.GetReceiptSettings(ctx, u.ID)
	rs.GuessItems, rs.AIReview, rs.AIItems, rs.GroupOnScan = true, false, false, false
	if err := s.store.SaveReceiptSettings(ctx, u.ID, rs); err != nil {
		t.Fatal(err)
	}
	return s, fake, ctx, acct
}

func addExpense(t *testing.T, s *Server, ctx context.Context, acct store.Account, desc string) *store.Transaction {
	t.Helper()
	uid := actorID(ctx)
	tx := &store.Transaction{Kind: "expense", Date: time.Now().Format("2006-01-02"), Time: "12:00", AccountID: acct.ID, Amount: 200, Description: desc, Source: "web", CreatedBy: &uid}
	if err := s.store.CreateTransaction(ctx, tx); err != nil {
		t.Fatal(err)
	}
	got, err := s.store.GetTransaction(ctx, tx.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestAIOriginMarksOnlyAutomaticWork(t *testing.T) {
	s, fake, ctx, acct := newPocketAIServer(t)
	fake.hasKey.Store(true)

	// a click ("Guess items" on one expense) is not background
	a := addExpense(t, s, ctx, acct, "krofna")
	if _, res, err := s.guessItems(ctx, []int64{a.ID}, "manual"); err != nil || res[a.ID].Status != "items" {
		t.Fatalf("manual guess: %v %+v", err, res)
	}
	// a saved expense is guessed by itself: background
	b := addExpense(t, s, ctx, acct, "krofna")
	s.guessOnEntry(ctx, b)
	s.receiptWork.Wait()
	// the day review: nightly is background, "Review this day" is not
	if _, err := s.runDayReview(autoAI(ctx, featDayReview), time.Now().Format("2006-01-02"), "daily"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.runDayReview(ctx, time.Now().Format("2006-01-02"), "manual"); err != nil {
		t.Fatal(err)
	}
	if got := fake.requests(); fmt.Sprint(got) != "[false true true false]" {
		t.Fatalf("background flags %v", got)
	}

	// a function serving both follows the ctx it is given; the daily check
	// relabels it for the notice
	if f := autoFeature(asFeature(ctx, featSorting)); f != "" {
		t.Fatalf("a click became automatic: %q", f)
	}
	if f := autoFeature(asFeature(autoAI(ctx, featGrouping), featSorting)); f != featSorting {
		t.Fatalf("relabel: %q", f)
	}

	// the direct OpenAI path stays as it was
	if c := (&ai.Client{Key: "sk"}).Background(); c.Pocket != nil || c.Key != "sk" {
		t.Fatal("OpenAI client changed")
	}
	if (*ai.Client)(nil).Background() != nil {
		t.Fatal("nil client")
	}
}

func TestAutomaticWorkWithoutAPIKey(t *testing.T) {
	s, fake, ctx, acct := newPocketAIServer(t)
	uid := actorID(ctx)

	// the hourly retry is refused: a notice, no failed guesses to retry
	a := addExpense(t, s, ctx, acct, "krofna")
	b := addExpense(t, s, ctx, acct, "pica")
	s.retryItemGuesses(ctx)
	if n := len(fake.requests()); n != 1 {
		t.Fatalf("one refused request for the whole run, got %d", n)
	}
	for _, id := range []int64{a.ID, b.ID} {
		if g, err := s.store.GetItemGuess(ctx, id); err == nil {
			t.Fatalf("refusal saved as a guess: %+v", g)
		}
	}
	n := s.aiKeyNoticeFor(ctx, uid)
	if n == nil || n.Feature != featItemGuess || n.SetupURL != testSetupURL || !strings.Contains(n.Message, "API key") {
		t.Fatalf("notice %+v", n)
	}
	info := s.aiKeyInfo(ctx)
	if !info.Missing || info.Notice == nil || info.SetupURL != testSetupURL || len(info.Auto) == 0 || info.Auto[0] != featItemGuess {
		t.Fatalf("info %+v", info)
	}

	// while there is no key, automatic work does not ask again
	c := addExpense(t, s, ctx, acct, "kafa")
	s.guessOnEntry(ctx, c)
	s.receiptWork.Wait()
	s.maybeDayReview(ctx)
	if n := len(fake.requests()); n != 1 {
		t.Fatalf("asked again without a key: %d requests", n)
	}
	// a click still runs (on the person's subscription)
	if _, res, err := s.guessItems(ctx, []int64{c.ID}, "manual"); err != nil || res[c.ID].Status != "items" {
		t.Fatalf("manual guess: %v %+v", err, res)
	}

	// the gate holds the nightly review back too
	if _, err := s.runDayReview(autoAI(ctx, featDayReview), time.Now().Format("2006-01-02"), "daily"); err == nil || len(fake.requests()) != 2 {
		t.Fatalf("review asked without a key: %v", err)
	}
	// with no notice yet it asks and is refused: noted under its name, no empty run
	s.clearAIKeyNotice(ctx, uid)
	if _, err := s.runDayReview(autoAI(ctx, featDayReview), time.Now().Format("2006-01-02"), "daily"); err == nil {
		t.Fatal("refused review passed")
	} else if _, ok := core.IsAPIKeyRequired(err); !ok {
		t.Fatalf("not the API key error: %v", err)
	}
	if runs, _ := s.store.DayReviews(ctx, uid, 10); len(runs) != 0 {
		t.Fatalf("refused review left a run: %+v", runs)
	}
	if n := s.aiKeyNoticeFor(ctx, uid); n == nil || n.Feature != featDayReview {
		t.Fatalf("notice %+v", n)
	}

	// a key is added: the next automatic round runs and the notice goes
	fake.hasKey.Store(true)
	s.aiKeyMu.Lock()
	s.aiKeys = nil // the few-minute cache ran out
	s.aiKeyMu.Unlock()
	d := addExpense(t, s, ctx, acct, "sok")
	s.guessOnEntry(ctx, d)
	s.receiptWork.Wait()
	if g, err := s.store.GetItemGuess(ctx, d.ID); err != nil || g.Status != "items" {
		t.Fatalf("after the key: %+v %v", g, err)
	}
	if n := s.aiKeyNoticeFor(ctx, uid); n != nil {
		t.Fatalf("notice stayed: %+v", n)
	}
	if info := s.aiKeyInfo(ctx); info.Missing || info.Notice != nil {
		t.Fatalf("info %+v", info)
	}
}
