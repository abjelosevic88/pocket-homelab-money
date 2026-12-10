package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// Who set off an AI request. Pocket AI runs what the app does by itself
// (marked background) only on the person's Anthropic API key; what the person
// pressed runs on their Claude subscription as before. The automatic entry
// points mark their ctx with autoAI; receiptAI then hands out the background
// client. A function that serves both (sorting products, the receipt review)
// follows the ctx it was given.

// The automatic features, as the person reads them in the notice.
const (
	featItemGuess = "item guesses"
	featDayReview = "day review"
	featGrouping  = "product grouping"
	featSorting   = "product sorting"
	featReceipts  = "receipt filling"
)

type aiOriginKey struct{}

// autoAI marks ctx as work the app does by itself, named feature.
func autoAI(ctx context.Context, feature string) context.Context {
	return context.WithValue(ctx, aiOriginKey{}, feature)
}

// autoFeature is the automatic feature ctx works for, "" when a person
// pressed something.
func autoFeature(ctx context.Context) string {
	v, _ := ctx.Value(aiOriginKey{}).(string)
	return v
}

// asFeature renames automatic work for the notice (the daily check sorting
// products after grouping them); a person's click stays a click.
func asFeature(ctx context.Context, feature string) context.Context {
	if autoFeature(ctx) == "" {
		return ctx
	}
	return autoAI(ctx, feature)
}

// aiKeyNotice is what the person sees after Pocket AI refused automatic
// work for want of an API key. Stored per person until a later automatic
// request goes through (or Pocket AI says a key is there).
type aiKeyNotice struct {
	Message  string `json:"message"`
	SetupURL string `json:"setup_url"`
	Feature  string `json:"feature"`
	At       string `json:"at"`
}

func aiKeyNoticeKey(uid int64) string { return fmt.Sprintf("ai_key_notice:%d", uid) }

func (s *Server) aiKeyNoticeFor(ctx context.Context, uid int64) *aiKeyNotice {
	v, _, ok := s.store.CacheGet(ctx, aiKeyNoticeKey(uid))
	if !ok || v == "" {
		return nil
	}
	var n aiKeyNotice
	if json.Unmarshal([]byte(v), &n) != nil || n.Message == "" {
		return nil
	}
	return &n
}

func (s *Server) clearAIKeyNotice(ctx context.Context, uid int64) {
	if s.aiKeyNoticeFor(ctx, uid) != nil {
		_ = s.store.CachePut(ctx, aiKeyNoticeKey(uid), "") // CacheDelete matches by prefix (user 1 would clear user 12)
	}
}

// aiRefused says whether err is Pocket AI asking for an API key. For
// automatic work it records the notice, so the rest of the run and the next
// rounds stop asking until a key is there. Callers skip the rest of their
// batch and do not mark anything as failed.
func (s *Server) aiRefused(ctx context.Context, err error) bool {
	e, ok := core.IsAPIKeyRequired(err)
	if !ok {
		return false
	}
	feature := autoFeature(ctx)
	if feature == "" {
		return true
	}
	uid := actorID(ctx)
	n := aiKeyNotice{Message: e.Message, SetupURL: e.SetupURL, Feature: feature, At: time.Now().UTC().Format(time.RFC3339)}
	if b, err := json.Marshal(n); err == nil {
		_ = s.store.CachePut(ctx, aiKeyNoticeKey(uid), string(b))
	}
	s.setAIKeyState(uid, aiKeyState{uses: true, apiKey: false, setupURL: e.SetupURL, at: time.Now()})
	s.log.Info("AI: automatic work needs an API key in Pocket AI", "user", uid, "feature", feature)
	return true
}

// aiAnswered clears the notice once automatic work goes through again.
func (s *Server) aiAnswered(ctx context.Context) {
	if autoFeature(ctx) != "" {
		s.clearAIKeyNotice(ctx, actorID(ctx))
	}
}

// ---- does Pocket AI have the person's API key? ----

type aiKeyState struct {
	uses     bool // the person's AI is Pocket AI (not their own OpenAI key)
	apiKey   bool // Pocket AI has their Anthropic API key (or could not tell)
	setupURL string
	at       time.Time
}

const aiKeyStateTTL = 5 * time.Minute

func (s *Server) setAIKeyState(uid int64, st aiKeyState) {
	s.aiKeyMu.Lock()
	if s.aiKeys == nil {
		s.aiKeys = map[int64]aiKeyState{}
	}
	s.aiKeys[uid] = st
	s.aiKeyMu.Unlock()
}

// aiKeyStatus asks Pocket AI (models call, cached a few minutes) whether
// automatic features can run there. Not using Pocket AI, or Pocket AI not
// answering, counts as "nothing to tell".
func (s *Server) aiKeyStatus(ctx context.Context) aiKeyState {
	uid := actorID(ctx)
	s.aiKeyMu.Lock()
	st, ok := s.aiKeys[uid]
	s.aiKeyMu.Unlock()
	if ok && time.Since(st.at) < aiKeyStateTTL {
		return st
	}
	st = aiKeyState{apiKey: true, at: time.Now()}
	c := s.clients(ctx)
	pocket, status := s.inferenceFor(ctx, uid, c.st.AIProvider, c.st.AIKey != "")
	if pocket != nil && status.Ready {
		st.uses = true
		mctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		models, err := pocket.Models(mctx)
		cancel()
		if err == nil {
			st.apiKey, st.setupURL = models.APIKey, models.SetupURL
		}
	}
	s.setAIKeyState(uid, st)
	return st
}

// aiKeyOut is what the pages show next to the automatic switches and where
// their results would appear.
type aiKeyOut struct {
	Missing  bool         `json:"missing"` // uses Pocket AI and it has no API key: automatic features won't run
	SetupURL string       `json:"setup_url,omitempty"`
	Notice   *aiKeyNotice `json:"notice,omitempty"`
	Auto     []string     `json:"auto"` // the automatic features the person has on
}

func (s *Server) aiKeyInfo(ctx context.Context) aiKeyOut {
	uid := actorID(ctx)
	st := s.aiKeyStatus(ctx)
	out := aiKeyOut{Missing: st.uses && !st.apiKey, SetupURL: st.setupURL, Auto: []string{}}
	rs := s.store.GetReceiptSettings(ctx, uid)
	for _, f := range []struct {
		on   bool
		name string
	}{{rs.GuessItems, featItemGuess}, {s.store.GetDayReviewSettings(ctx, uid).Mode != "off", featDayReview},
		{rs.GroupJob == "ai", featGrouping}, {rs.AIItems, featSorting}, {rs.AIReview, featReceipts}} {
		if f.on {
			out.Auto = append(out.Auto, f.name)
		}
	}
	if n := s.aiKeyNoticeFor(ctx, uid); n != nil {
		if st.uses && st.apiKey {
			s.clearAIKeyNotice(ctx, uid) // a key was added since
		} else if st.uses {
			out.Notice = n
			if out.SetupURL == "" {
				out.SetupURL = n.SetupURL
			}
		}
	}
	return out
}

func (s *Server) handleAIKey(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.aiKeyInfo(r.Context()))
}
