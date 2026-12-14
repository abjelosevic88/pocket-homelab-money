// Package server wires the HTTP API, auth, background jobs and the embedded SPA.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"golang.org/x/crypto/bcrypt"

	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
	"github.com/abjelosevic88/pocket-homelab-money/internal/ai"
	"github.com/abjelosevic88/pocket-homelab-money/internal/config"
	"github.com/abjelosevic88/pocket-homelab-money/internal/firefly"
	"github.com/abjelosevic88/pocket-homelab-money/internal/fx"
	"github.com/abjelosevic88/pocket-homelab-money/internal/notify"
	"github.com/abjelosevic88/pocket-homelab-money/internal/store"
)

// Version is injected at build time.
var Version = "dev"

// Server holds dependencies.
type Server struct {
	cfg      *config.Config
	store    *store.Store
	log      *slog.Logger
	webFS    fs.FS
	started  time.Time
	requests atomic.Int64
	errors   atomic.Int64
	fx       *fx.Client

	jobMu         sync.Mutex     // one background pass (or import) at a time
	receiptWork   sync.WaitGroup // the slow part of receipts, after their booking was answered (refineLater)
	importing     atomic.Bool
	importingUser atomic.Int64
	lastImportMu  sync.Mutex
	lastImport    map[int64]*ImportResult

	oidcMu sync.Mutex
	oidc   *oidcProvider

	core     *core.Client
	coreMu   sync.Mutex
	coreOK   bool
	coreErr  string
	resolved map[string]resolvedURL

	modesKick chan struct{} // a connection-mode report is due (modes.go)

	jobsMu      sync.Mutex
	rounds      []jobRun             // the latest background rounds (jobs.go)
	jobsRunning map[string]time.Time // "<user>:<job>" started by hand, still running

	aiKeyMu      sync.Mutex
	aiKeys       map[int64]aiKeyState // does Pocket AI have the person's API key (ai_origin.go)
	backfillOnce sync.Once
}

type resolvedURL struct {
	url string
	at  time.Time
}

// New creates a server.
func New(cfg *config.Config, st *store.Store, log *slog.Logger, webFS fs.FS) *Server {
	return &Server{cfg: cfg, store: st, log: log, webFS: webFS, started: time.Now(), fx: fx.New(cfg.FXProvider, cfg.UserAgent, 8*time.Second), oidc: &oidcProvider{issuerURL: cfg.OIDCIssuer},
		core:       core.New(cfg.CoreURL, core.Options{DB: st.DB, TokenFile: cfg.DataDir + "/core.token", UserAgent: cfg.UserAgent}),
		lastImport: map[int64]*ImportResult{}, resolved: map[string]resolvedURL{}, modesKick: make(chan struct{}, 1)}
}

// Bootstrap seeds the first admin (if configured), integration defaults,
// demo data and the first Firefly import.
func (s *Server) Bootstrap(ctx context.Context) error {
	if err := s.core.Start(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(s.cfg.FilesDir, 0o755); err != nil {
		return fmt.Errorf("files dir: %w", err)
	}
	n, err := s.store.CountUsers(ctx)
	if err != nil {
		return err
	}
	if n == 0 && s.cfg.AuthMode == "local" && s.cfg.AdminEmail != "" && s.cfg.AdminPassword != "" {
		if len(s.cfg.AdminPassword) < 8 {
			return errors.New("ADMIN_PASSWORD must be at least 8 characters")
		}
		h, _ := bcrypt.GenerateFromPassword([]byte(s.cfg.AdminPassword), bcrypt.DefaultCost)
		u := &store.User{Email: s.cfg.AdminEmail, Name: s.cfg.AdminName, PasswordHash: string(h), Role: "admin"}
		if err := s.store.CreateUser(ctx, u); err != nil {
			return err
		}
		st, _ := s.store.GetSettings(ctx, u.ID)
		st.SetupComplete = true
		if err := s.store.SaveSettings(ctx, u.ID, st, true); err != nil {
			return err
		}
		s.log.Info("admin user created from environment", "email", u.Email)
	}
	// The integrations configured in the environment (Firefly, Pico, notify,
	// OpenAI, Travel) are the owner's: they go into the owner's own settings,
	// or stay unowned until the first admin signs up and adopts them.
	ownerID := s.store.OwnerID(ctx)
	if ownerID > 0 {
		if err := s.store.AdoptSettings(ctx, ownerID); err != nil {
			return err
		}
	}
	st, err := s.seedOwnerSettings(ctx, ownerID)
	if err != nil {
		return err
	}
	if s.cfg.DemoData {
		if err := s.seedDemo(ctx); err != nil {
			return err
		}
	}
	// First start next to a Firefly III: bring everything over once, in the
	// background so the UI is up immediately.
	if st.FireflyURL != "" && st.FireflyToken != "" && s.cfg.FireflyImport {
		if counts := s.store.Counts(ctx); counts["accounts"] == 0 && counts["transactions"] == 0 {
			if owner, err := s.importOwner(ctx); err == nil {
				if s.cfg.FireflyMirror && !st.FireflyMirror {
					st.FireflyMirror = true
					_ = s.store.SaveSettings(ctx, owner.ID, st, false)
				}
				go func() {
					res := s.importFirefly(withAuditJob(context.Background(), "Firefly import", "import"), owner.ID, importOptions{All: true})
					s.log.Info("firefly import on first start", "summary", res.Summary(), "error", res.Error)
				}()
			} else {
				s.log.Warn("firefly import skipped: no user to own the accounts yet", "err", err)
			}
		}
	}
	s.maintenance(ctx)
	_ = s.store.PurgeSessions(ctx)
	go s.janitor(ctx)
	if s.core.Configured() {
		go s.coreLoop(ctx)
		go s.modesLoop(ctx)
	}
	return nil
}

// seedOwnerSettings fills the owner's empty integration settings from the
// environment (FIREFLY_*, NOTIFY_URL, OPENAI_*, TRAVEL_*). Each value is
// copied once: clearing it in Settings (to move Pocket Travel over to
// Pocket Core, say) must not bring it back at the next start. A value
// already there counts as copied.
func (s *Server) seedOwnerSettings(ctx context.Context, ownerID int64) (store.Settings, error) {
	st, err := s.store.GetSettings(ctx, ownerID)
	if err != nil {
		return st, err
	}
	changed := false
	var marks []string
	set := func(name string, dst *string, v string) {
		key := "seeded:" + name
		if _, _, done := s.store.CacheGet(ctx, key); done {
			return
		}
		if *dst == "" && v != "" {
			*dst = v
			changed = true
		}
		if *dst != "" {
			marks = append(marks, key)
		}
	}
	set("FireflyURL", &st.FireflyURL, s.cfg.FireflyURL)
	set("FireflyToken", &st.FireflyToken, s.cfg.FireflyToken)
	set("PicoURL", &st.PicoURL, s.cfg.PicoURL)
	set("NotifyURL", &st.NotifyURL, s.cfg.NotifyURL)
	set("AIKey", &st.AIKey, s.cfg.OpenAIKey)
	set("AIModel", &st.AIModel, s.cfg.OpenAIModel)
	set("AIURL", &st.AIURL, s.cfg.OpenAIBaseURL)
	set("TravelURL", &st.TravelURL, s.cfg.TravelURL)
	set("TravelToken", &st.TravelToken, s.cfg.TravelToken)
	set("TravelPublicURL", &st.TravelPublicURL, s.cfg.TravelPublicURL)
	if s.cfg.NotifyFormat != "" && st.NotifyURL == s.cfg.NotifyURL && st.NotifyFormat != s.cfg.NotifyFormat {
		st.NotifyFormat = s.cfg.NotifyFormat
		changed = true
	}
	if s.cfg.NotifyHour != 9 && st.NotifyHour == 9 {
		st.NotifyHour = s.cfg.NotifyHour
		changed = true
	}
	if st.HomeCurrency == "EUR" && s.cfg.DefaultCurrency != "EUR" {
		st.HomeCurrency = s.cfg.DefaultCurrency
		changed = true
	}
	if changed {
		if err := s.store.SaveSettings(ctx, ownerID, st, true); err != nil {
			return st, err
		}
	}
	// marked only once saved (unowned values are adopted by the first admin
	// with the rest of the unowned settings)
	for _, k := range marks {
		_ = s.store.CachePut(ctx, k, "1")
	}
	return st, nil
}

// importOwner picks the account that owns the environment's Firefly import:
// the first admin.
func (s *Server) importOwner(ctx context.Context) (*store.User, error) {
	users, err := s.store.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	for i := range users {
		if users[i].Role == "admin" {
			return &users[i], nil
		}
	}
	if len(users) > 0 {
		return &users[0], nil
	}
	if s.cfg.AuthMode != "local" {
		return s.firstOrSystemUser(ctx, "admin@localhost", "Admin")
	}
	return nil, errors.New("no users")
}

// janitor runs the background work every 10 minutes: book due subscriptions,
// mirror Firefly when asked to, and once a day send reminders.
func (s *Server) janitor(ctx context.Context) {
	first := time.NewTimer(15 * time.Second)
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	tick := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-first.C:
		case <-t.C:
		}
		tick++
		s.runRound(ctx, tick%3 == 1)
	}
}

// runJobs does the background work person by person: each one's Firefly
// mirror (their own Firefly settings into their own ledger), due
// subscriptions, interest and reminders.
func (s *Server) runJobs(ctx context.Context, mirror bool) {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	users, err := s.store.ListUsers(ctx)
	if err != nil {
		s.log.Warn("jobs: list users", "err", err)
		return
	}
	mirrored := map[int64]bool{}
	for i := range users {
		u := &users[i]
		st, _ := s.store.GetSettings(ctx, u.ID)
		mirrored[u.ID] = st.FireflyMirror && st.FireflyURL != "" && st.FireflyToken != ""
		if mirror && mirrored[u.ID] && !s.importing.Load() {
			res := s.importFirefly(withAuditJob(ctx, "Firefly mirror", "mirror"), u.ID, importOptions{Transactions: true, Since: time.Now().AddDate(0, 0, -45).Format("2006-01-02"), Quiet: true})
			if res.Error != "" {
				s.log.Warn("firefly mirror", "user", u.ID, "err", res.Error)
			} else if res.Created+res.Updated > 0 {
				s.log.Info("firefly mirror", "user", u.ID, "summary", res.Summary())
			}
		}
	}
	// while someone's Firefly is still the source, its own recurrences book theirs
	s.bookDueSubscriptions(ctx, mirrored)
	s.bookDueInterest(ctx)
	s.retryReceiptScans(ctx)
	for i := range users {
		uctx := context.WithValue(ctx, userKey, &users[i])
		s.maybeNotify(uctx)
		s.maybeProductCheck(uctx)
		s.retryItemGuesses(uctx)
		s.maybeDayReview(uctx)
		s.locateReceipts(uctx)
	}
}

// ---- integration clients, built from the current settings ----

type clients struct {
	st      store.Settings
	firefly *firefly.Client
	notify  *notify.Client
	ai      *ai.Client
}

// clients are built from the settings of the person in ctx (every
// integration credential is personal). Pocket Travel is reached through
// travelFor, which follows the person's connection mode.
func (s *Server) clients(ctx context.Context) clients {
	st, _ := s.store.GetSettings(ctx, actorID(ctx))
	return clients{st: st,
		firefly: firefly.New(st.FireflyURL, st.FireflyToken, 60*time.Second),
		notify:  notify.New(st.NotifyURL, st.NotifyFormat),
		ai:      ai.New(st.AIURL, st.AIKey, st.AIModel, st.AITranscribe),
	}
}

// rate returns how many units of `to` one unit of `from` is worth on a date.
// Falls back to 1 (and says so) when nothing is available so an amount is never lost.
func (s *Server) rate(ctx context.Context, from, to, date string) (float64, string) {
	from, to = strings.ToUpper(from), strings.ToUpper(to)
	if from == to || from == "" || to == "" {
		return 1, "same"
	}
	if date == "" || date > store.Today() {
		date = store.Today()
	}
	if r, src, ok := s.store.GetFXRate(ctx, from, to, date); ok {
		return r, src
	}
	st, _ := s.store.GetSettings(ctx, actorID(ctx))
	if !st.FXAuto {
		if r, ok := fx.Pegged(from, to); ok {
			return r, "fixed peg"
		}
		return 1, "disabled"
	}
	r, src, err := s.fx.Rate(ctx, from, to, date)
	if err != nil {
		// an older cached rate beats none at all
		if r, src, ok := s.store.LatestFXRate(ctx, from, to, date); ok {
			return r, src + " (older)"
		}
		s.log.Warn("fx lookup failed", "from", from, "to", to, "date", date, "err", err)
		return 1, "unavailable"
	}
	_ = s.store.PutFXRate(ctx, from, to, date, r, src)
	return r, src
}

// Router builds the chi router.
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	if s.cfg.TrustProxy {
		r.Use(middleware.RealIP)
	}
	r.Use(middleware.RequestID)
	r.Use(s.logging)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Compress(5))
	r.Use(middleware.Timeout(180 * time.Second))

	r.Get("/pocket-ask.js", s.core.AskWidget("money"))
	r.Get("/healthz", s.handleHealth)
	r.Get("/readyz", s.handleReady)
	r.Get("/api/health", s.handleHealth)
	if s.cfg.MetricsEnabled {
		r.Get("/metrics", s.handleMetrics)
	}

	r.Route("/api/v1", func(r chi.Router) {
		r.Post("/auth/login", s.handleLogin)
		r.Post("/auth/setup", s.handleSetup)
		r.Get("/auth/status", s.handleAuthStatus)
		r.Get("/auth/oidc/start", s.handleOIDCStart)
		r.Get("/auth/oidc/callback", s.handleOIDCCallback)

		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)
			r.Post("/auth/logout", s.handleLogout)
			r.Get("/auth/me", s.handleMe)
			r.Put("/auth/me", s.handleUpdateMe)

			r.Get("/dashboard", s.handleDashboard)
			r.Get("/home", s.handleHome)
			r.Get("/currencies", s.handleCurrencies)
			r.Get("/fx", s.handleFX)
			r.Get("/meta", s.handleMeta)
			r.Get("/activity", s.handleActivity)

			r.Get("/accounts", s.handleListAccounts)
			r.Post("/accounts", s.handleCreateAccount)
			r.Put("/accounts/reorder", s.handleReorderAccounts)
			r.Get("/accounts/{id}", s.handleGetAccount)
			r.Put("/accounts/{id}", s.handleUpdateAccount)
			r.Delete("/accounts/{id}", s.handleDeleteAccount)
			r.Get("/accounts/{id}/history", s.handleAccountHistory)
			r.Get("/accounts/{id}/categories", s.handleAccountCategories)
			r.Get("/accounts/{id}/audit", s.handleAccountAudit)
			r.Get("/audit", s.handleAudit)
			r.Put("/accounts/{id}/members", s.handleAccountMembers)
			r.Post("/accounts/{id}/reconcile", s.handleReconcile)
			r.Get("/accounts/{id}/payoff", s.handlePayoff)
			r.Post("/accounts/{id}/interest", s.handleBookInterest)

			r.Get("/transactions", s.handleListTransactions)
			r.Post("/transactions", s.handleCreateTransaction)
			r.Post("/transactions/bulk", s.handleBulkTransactions)
			r.Get("/transactions/{id}", s.handleGetTransaction)
			r.Put("/transactions/{id}", s.handleUpdateTransaction)
			r.Delete("/transactions/{id}", s.handleDeleteTransaction)
			r.Post("/transactions/{id}/duplicate", s.handleDuplicateTransaction)
			r.Post("/transactions/{id}/attachments", s.handleUploadAttachment)
			r.Get("/attachments/{id}", s.handleGetAttachment)
			r.Delete("/attachments/{id}", s.handleDeleteAttachment)
			r.Get("/transactions/{id}/receipt", s.handleTransactionReceipt)
			r.Post("/transactions/{id}/items/guess", s.handleGuessTxItems)
			r.Post("/receipts/guess-items", s.handleRunItemGuess)
			r.Get("/receipts/guess-items", s.handleItemGuessStatus)
			r.Get("/places", s.handlePlaces)

			r.Get("/receipts/providers", s.handleReceiptProviders)
			r.Post("/receipts/scan", s.handleScanReceipt)
			r.Post("/receipts/peek", s.handlePeekReceipt)
			r.Get("/receipts/scans", s.handleListScans)
			r.Post("/receipts/scans/{id}/retry", s.handleRetryScan)
			r.Post("/receipts/scans/{id}/book", s.handleBookWaitingScan)
			r.Post("/receipts/scans/{id}/reject", s.handleRejectScan)
			r.Get("/receipts/scans/{id}/raw", s.handleScanRaw)
			r.Get("/receipts/settings", s.handleGetReceiptSettings)
			r.Put("/receipts/settings", s.handlePutReceiptSettings)
			r.Get("/receipts", s.handleListReceipts)
			r.Get("/receipts/{id}", s.handleGetReceipt)
			r.Delete("/receipts/{id}", s.handleDeleteReceipt)
			r.Post("/receipts/{id}/book", s.handleBookReceipt)
			r.Post("/receipts/{id}/split", s.handleSplitReceipt)
			r.Post("/receipts/{id}/apply", s.handleApplyGuess)
			r.Put("/receipts/{id}/shop", s.handleSetReceiptShop)
			r.Get("/scheduled-jobs", s.handleJobs)
			r.Post("/scheduled-jobs/{id}/run", s.handleRunJob)
			r.Get("/day-review", s.handleGetDayReview)
			r.Get("/day-review/open", s.handleDayReviewOpen)
			r.Put("/day-review/settings", s.handlePutDayReviewSettings)
			r.Post("/day-review/run", s.handleRunDayReview)
			r.Post("/day-review/findings/{id}/{action}", s.handleDayFinding)
			r.Post("/products/sort", s.handleSortProducts)
			r.Get("/products/check", s.handleProductCheckRuns)
			r.Post("/products/check", s.handleRunProductCheck)
			r.Post("/products/check/suggestion", s.handleCreateSuggestedGroup)
			r.Get("/merchants", s.handleListMerchants)
			r.Put("/merchants/{id}", s.handleUpdateMerchant)
			r.Get("/products/groups", s.handleProductGroups)
			r.Post("/products/groups", s.handleCreateProductGroup)
			r.Post("/products/groups/starter", s.handleStarterGroups)
			r.Put("/products/groups/{id}", s.handleUpdateProductGroup)
			r.Delete("/products/groups/{id}", s.handleDeleteProductGroup)
			r.Get("/products/summary", s.handleProductSummary)
			r.Get("/products/purchases", s.handlePurchases)
			r.Get("/products", s.handleProducts)
			r.Put("/products/{id}", s.handleUpdateProduct)

			r.Get("/suggest", s.handleSuggest)
			r.Get("/payees", s.handlePayees)

			r.Post("/quick/parse", s.handleQuickParse)
			r.Post("/quick/suggest", s.handleQuickSuggest)
			r.Post("/quick", s.handleQuickAdd)

			r.Get("/categories", s.handleListCategories)
			r.Post("/categories", s.handleCreateCategory)
			r.Put("/categories/{id}", s.handleUpdateCategory)
			r.Delete("/categories/{id}", s.handleDeleteCategory)
			r.Get("/tags", s.handleListTags)
			r.Post("/tags", s.handleCreateTag)
			r.Put("/tags/{id}", s.handleUpdateTag)
			r.Delete("/tags/{id}", s.handleDeleteTag)
			r.Post("/tags/{id}/merge", s.handleMergeTag)

			r.Get("/templates", s.handleListTemplates)
			r.Post("/templates", s.handleCreateTemplate)
			r.Put("/templates/{id}", s.handleUpdateTemplate)
			r.Delete("/templates/{id}", s.handleDeleteTemplate)
			r.Post("/templates/{id}/use", s.handleUseTemplate)

			r.Get("/subscriptions", s.handleListSubscriptions)
			r.Post("/subscriptions", s.handleCreateSubscription)
			r.Get("/subscriptions/detect", s.handleDetectSubscriptions)
			r.Get("/subscriptions/{id}", s.handleGetSubscription)
			r.Put("/subscriptions/{id}", s.handleUpdateSubscription)
			r.Delete("/subscriptions/{id}", s.handleDeleteSubscription)
			r.Post("/subscriptions/{id}/pay", s.handlePaySubscription)
			r.Post("/subscriptions/{id}/skip", s.handleSkipSubscription)
			r.Post("/subscriptions/{id}/link", s.handleLinkSubscription)

			r.Get("/budgets", s.handleListBudgets)
			r.Post("/budgets", s.handleCreateBudget)
			r.Get("/budgets/{id}", s.handleGetBudget)
			r.Put("/budgets/{id}", s.handleUpdateBudget)
			r.Delete("/budgets/{id}", s.handleDeleteBudget)
			r.Get("/budgets/suggest", s.handleSuggestBudgets)

			r.Get("/goals", s.handleListGoals)
			r.Post("/goals", s.handleCreateGoal)
			r.Get("/goals/{id}", s.handleGetGoal)
			r.Put("/goals/{id}", s.handleUpdateGoal)
			r.Delete("/goals/{id}", s.handleDeleteGoal)
			r.Post("/goals/{id}/entries", s.handleAddGoalEntry)
			r.Delete("/goals/{id}/entries/{entryID}", s.handleDeleteGoalEntry)

			r.Get("/rules", s.handleListRules)
			r.Post("/rules", s.handleCreateRule)
			r.Put("/rules/reorder", s.handleReorderRules)
			r.Put("/rules/{id}", s.handleUpdateRule)
			r.Delete("/rules/{id}", s.handleDeleteRule)
			r.Post("/rules/test", s.handleTestRule)
			r.Post("/rules/{id}/apply", s.handleApplyRule)

			r.Get("/reports/overview", s.handleReportOverview)
			r.Get("/reports/flow", s.handleReportFlow)
			r.Get("/reports/categories", s.handleReportCategories)
			r.Get("/reports/tags", s.handleReportTags)
			r.Get("/reports/networth", s.handleReportNetWorth)
			r.Get("/reports/calendar", s.handleReportCalendar)
			r.Get("/reports/forecast", s.handleForecast)
			r.Get("/reports/insights", s.handleInsights)

			r.Post("/ai/parse", s.handleAIParse)
			r.Post("/ai/transcribe", s.handleAITranscribe)
			r.Post("/ai/ask", s.handleAIAsk)
			r.Get("/ai/usage", s.handleAIUsage)

			r.Post("/import/firefly", s.handleImportFirefly)
			r.Get("/import/firefly/status", s.handleImportStatus)
			r.Post("/import/csv/preview", s.handleCSVPreview)
			r.Post("/import/csv", s.handleCSVImport)
			r.Get("/export/transactions.csv", s.handleExportCSV)
			r.Get("/export/money.json", s.handleExportJSON)
			r.Post("/import/money.json", s.handleImportMoneyJSON)
			r.Post("/import/bank.csv", s.handleImportBankCSV)
			r.Get(strings.TrimPrefix(core.PortablePath, "/api/v1"), portable.Handler())
			r.Get(strings.TrimPrefix(core.ChangesPath, "/api/v1"), changeFeed.Handler(s.store.DB, s.changeReader()))

			// what Pocket Search, Pocket Day and Pocket Hub ask (capabilities.go)
			r.Get("/pocket/search", core.SearchHandler(s.pocketSearch))
			r.Get("/pocket/day/{date}", core.DayHandler(s.pocketDay))
			r.Get("/pocket/widget", core.WidgetHandler(s.pocketWidget))
			r.Post("/pocket/capture", capabilities.Capture.CaptureHandler(s.pocketCapture))

			r.Get("/webhooks", s.handleListWebhooks)
			r.Post("/webhooks", s.handleCreateWebhook)
			r.Put("/webhooks/{id}", s.handleUpdateWebhook)
			r.Delete("/webhooks/{id}", s.handleDeleteWebhook)
			r.Post("/webhooks/{id}/test", s.handleTestWebhook)
			r.Get("/webhooks/{id}/deliveries", s.handleWebhookDeliveries)

			r.Post("/integrations/test", s.handleIntegrationTest)
			r.Get("/ai/models", s.handleInferenceModels)
			r.Get("/ai/key", s.handleAIKey)
			r.Post("/notify/test", s.handleNotifyTest)
			r.Post("/notify/run", s.handleNotifyRun)
			r.Get("/travel/trips", s.handleTravelTrips)

			r.Get("/users", s.handleListUsers)
			r.Post("/users", s.handleCreateUser)
			r.Put("/users/{id}", s.handleUpdateUser)
			r.Delete("/users/{id}", s.handleDeleteUser)

			r.Get("/settings", s.handleGetSettings)
			r.Put("/settings", s.handlePutSettings)
			r.Get("/settings/system", s.handleSystemInfo)

			r.Get("/tokens", s.handleListTokens)
			r.Post("/tokens", s.handleCreateToken)
			r.Delete("/tokens/{id}", s.handleDeleteToken)

			r.Get("/backup", s.handleBackup)
		})
	})

	// Firefly III-compatible API (and Firefly Pico's template endpoint) so
	// Raycast, the phone app, scripts and the other Pocket apps keep working
	// with only their Firefly URL changed to <base>/firefly.
	s.compatRoutes(r)

	// Calendar subscription of upcoming payments: token in the query.
	r.Get("/cal/subscriptions.ics", s.handleCalendarFeed)

	r.NotFound(s.handleSPA)
	return r
}

// ---------- helpers ----------

func (s *Server) logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		s.requests.Add(1)
		if ww.Status() >= 500 {
			s.errors.Add(1)
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			return
		}
		s.log.Debug("http", "method", r.Method, "path", r.URL.Path, "status", ww.Status(), "dur", time.Since(start).String(), "ip", r.RemoteAddr)
	})
}

type apiError struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, apiError{Error: msg})
}

func (s *Server) fail(w http.ResponseWriter, err error, context string) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not found")
		return
	case errors.Is(err, store.ErrConflict):
		writeErr(w, http.StatusConflict, "already exists")
		return
	}
	s.log.Error(context, "err", err)
	writeErr(w, http.StatusInternalServerError, context+": "+err.Error())
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 32<<20))
	return dec.Decode(v)
}

// decodeKeys decodes JSON into v and also reports which top-level keys were
// present, so PUT handlers can tell "not sent" from "sent empty".
func decodeKeys(r *http.Request, v any) (map[string]bool, error) {
	b, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	keys := make(map[string]bool, len(raw))
	for k := range raw {
		keys[k] = true
	}
	return keys, json.Unmarshal(b, v)
}

func idParam(r *http.Request, name string) int64 {
	n, _ := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	return n
}

func queryInt(r *http.Request, name string) int {
	n, _ := strconv.Atoi(r.URL.Query().Get(name))
	return n
}

func queryBool(r *http.Request, name string) bool {
	v := strings.ToLower(r.URL.Query().Get(name))
	return v == "1" || v == "true" || v == "yes"
}

func validDate(s string) bool {
	if s == "" {
		return true
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

// ---------- health / metrics ----------

// ---- Pocket Core ----

// coreLoop registers with Core on start (retrying until it answers) and
// re-registers every 30 minutes so version and last-seen stay fresh.
func (s *Server) coreLoop(ctx context.Context) {
	wait := 5 * time.Second
	for {
		err := s.registerWithCore(ctx)
		s.coreMu.Lock()
		was := s.coreOK
		s.coreOK, s.coreErr = err == nil, ""
		if err != nil {
			s.coreErr = err.Error()
		}
		s.coreMu.Unlock()
		if err == nil && !was {
			s.modesChanged() // first report right after registering
		}
		if err != nil {
			s.log.Warn("pocket core: registration failed, retrying", "err", err, "in", wait.String())
		} else {
			wait = 30 * time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if err != nil && wait < 5*time.Minute {
			wait *= 2
		}
	}
}

func (s *Server) registerWithCore(ctx context.Context) error {
	m := core.Manifest{
		Slug: "money", Name: "Pocket Money",
		Description: "Personal finance for a homelab: accounts in any currency, quick entry, subscriptions, budgets, savings goals, a forecast and reports.",
		Icon:        "/favicon.svg", Version: Version, Category: "Money",
		URL: s.cfg.CoreAppURL, PublicURL: s.cfg.BaseURL, HealthPath: "/healthz", EnvPrefix: "MONEY",
		Publishes: []string{"money.transaction_created", "money.transaction_deleted", "money.subscription_paid", "money.subscription_saved"},
		Offers:    linkOffers,
		Uses:      append(append([]core.Use{}, linkUses...), core.InferenceUse()),
		Portable:  portable, Capabilities: capabilities,
	}
	if s.cfg.BaseURL != "" {
		// ask Core for a relying-party client so "Sign in with Pocket Core" needs no configuration
		m.OIDC = &core.OIDCRequest{RedirectURIs: []string{s.oidcCallbackURL()}}
	}
	reg, err := s.core.Register(ctx, s.cfg.CoreRegistrationKey, m)
	if err != nil {
		return err
	}
	if reg.Token != "" {
		s.log.Info("pocket core: registered, app token stored", "core", s.cfg.CoreURL)
	} else {
		s.log.Debug("pocket core: re-registered", "core", s.cfg.CoreURL)
	}
	return nil
}

// publish persists an event locally; the SDK retries network delivery.

// resolveSibling asks Core where a sibling app lives (cached a minute) so the
// *_URL settings may stay empty on a box with Core.
func (s *Server) resolveSibling(ctx context.Context, slug string) string {
	if !s.core.Configured() {
		return ""
	}
	s.coreMu.Lock()
	if r, ok := s.resolved[slug]; ok && time.Since(r.at) < time.Minute {
		s.coreMu.Unlock()
		return r.url
	}
	s.coreMu.Unlock()
	url := ""
	if res, err := s.core.Resolve(ctx, slug); err == nil {
		url = res.URL
	}
	s.coreMu.Lock()
	s.resolved[slug] = resolvedURL{url: url, at: time.Now()}
	s.coreMu.Unlock()
	return url
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"core_outbox": s.coreOutboxHealth(r.Context()), "status": "ok", "version": Version, "uptime": time.Since(s.started).Round(time.Second).String()})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DB.PingContext(r.Context()); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	counts := s.store.Counts(ctx)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprintf(w, "# HELP pocket_money_info Build info.\n# TYPE pocket_money_info gauge\npocket_money_info{version=%q} 1\n", Version)
	fmt.Fprintf(w, "# HELP pocket_money_uptime_seconds Process uptime.\n# TYPE pocket_money_uptime_seconds gauge\npocket_money_uptime_seconds %d\n", int(time.Since(s.started).Seconds()))
	fmt.Fprintf(w, "# HELP pocket_money_http_requests_total HTTP requests served.\n# TYPE pocket_money_http_requests_total counter\npocket_money_http_requests_total %d\n", s.requests.Load())
	fmt.Fprintf(w, "# HELP pocket_money_http_errors_total HTTP 5xx responses.\n# TYPE pocket_money_http_errors_total counter\npocket_money_http_errors_total %d\n", s.errors.Load())
	fmt.Fprintf(w, "# HELP pocket_money_rows Rows per table.\n# TYPE pocket_money_rows gauge\n")
	for k, v := range counts {
		fmt.Fprintf(w, "pocket_money_rows{table=%q} %d\n", k, v)
	}
}

// ---------- static / SPA ----------

func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if s.webFS == nil {
		http.Error(w, "web UI not built (run `make web`)", http.StatusNotFound)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		path = "index.html"
	}
	if f, err := s.webFS.Open(path); err == nil {
		f.Close()
		if strings.HasPrefix(path, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		http.FileServerFS(s.webFS).ServeHTTP(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	r.URL.Path = "/"
	http.FileServerFS(s.webFS).ServeHTTP(w, r)
}

// ---------- files ----------

// saveFile writes bytes under FILES_DIR/<yyyy-mm>/ with a random name and returns the relative path.
func (s *Server) saveFile(bucket string, ext string, data []byte) (string, error) {
	dir := filepath.Join(s.cfg.FilesDir, bucket)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	ext = strings.ToLower(filepath.Ext("x" + ext))
	if len(ext) > 8 {
		ext = ""
	}
	name := store.RandomToken(12) + ext
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		return "", err
	}
	return bucket + "/" + name, nil
}

func (s *Server) filePath(rel string) string {
	rel = filepath.Clean("/" + rel)
	return filepath.Join(s.cfg.FilesDir, rel)
}

func (s *Server) removeFile(rel string) {
	if rel == "" {
		return
	}
	_ = os.Remove(s.filePath(rel))
}

func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, rel, mime, download string) {
	if rel == "" {
		writeErr(w, http.StatusNotFound, "no file")
		return
	}
	p := s.filePath(rel)
	if _, err := os.Stat(p); err != nil {
		writeErr(w, http.StatusNotFound, "file missing")
		return
	}
	if mime != "" {
		w.Header().Set("Content-Type", mime)
	}
	if download != "" {
		w.Header().Set("Content-Disposition", `attachment; filename="`+strings.ReplaceAll(download, `"`, "")+`"`)
	}
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeFile(w, r, p)
}

// readUpload reads one multipart file field (or the raw body) up to the limit.
func (s *Server) readUpload(r *http.Request, field string) ([]byte, string, string, error) {
	r.Body = http.MaxBytesReader(nil, r.Body, s.cfg.MaxUploadBytes)
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(s.cfg.MaxUploadBytes); err != nil {
			return nil, "", "", err
		}
		f, hdr, err := r.FormFile(field)
		if err != nil {
			return nil, "", "", err
		}
		defer f.Close()
		b, err := io.ReadAll(f)
		if err != nil {
			return nil, "", "", err
		}
		return b, hdr.Filename, hdr.Header.Get("Content-Type"), nil
	}
	b, err := io.ReadAll(r.Body)
	return b, r.URL.Query().Get("name"), ct, err
}

// maintenance runs one-time data fixes for databases made by older versions.
func (s *Server) maintenance(ctx context.Context) {
	if _, _, done := s.store.CacheGet(ctx, "maint:everyday-v1"); !done {
		all, _ := s.store.AllAccounts(ctx)
		ff := map[string]*store.Account{}
		for i := range all {
			if strings.HasPrefix(all[i].ExternalID, "firefly:") {
				ff[all[i].ExternalID] = &all[i]
			}
		}
		if len(ff) > 0 {
			s.guessEveryday(ctx, ff)
			s.seedTemplateUse(ctx, s.store.OwnerID(ctx))
		}
		_ = s.store.CachePut(ctx, "maint:everyday-v1", store.Now())
	}
}
