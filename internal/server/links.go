package server

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// Pocket Core app links (docs/links.md in pocket-homelab-core): other Pocket
// apps may act here for a person with a pcx_ token, but only within these
// scopes. Everything not listed in linkRoutes stays closed to them, and they
// may change or delete only transactions they created themselves.

var linkOffers = []core.Offer{
	{Scope: "accounts:read", Name: "See accounts and categories", Description: "List your accounts (names, currencies, balances) and categories, so the app can ask where a cost is booked."},
	{Scope: "transactions:write", Name: "Book transactions", Description: "Create transactions on accounts you can book on, and change or delete only the ones that app created."},
	{Scope: "jobs:read", Name: "See scheduled jobs", Description: "List the jobs this app runs on a schedule (background round, reminders, product check, day review), when they ran, how it went and when they run next."},
	{Scope: "jobs:run", Name: "Run jobs now", Description: "Start one of those jobs right away."},
	{Scope: "transactions:read", Name: "See your transactions", Description: "Read your transactions, subscriptions, tags, accounts and categories (including through the Firefly-compatible API) and where you paid, for trip costs, your journal and your map. Nothing can be changed with it."},
}

// portable is what Pocket Move may copy out and bring in (docs/move.md in
// pocket-homelab-core). Imports add; a second run of the same file adds nothing.
var portable = &core.Portable{
	Exports: []core.PortableExport{
		{Path: "/api/v1/export/money.json", File: "money.json", Kind: core.KindPocket, Title: "Accounts, categories, transactions, subscriptions, budgets, goals and receipts as one JSON file"},
		{Path: "/api/v1/export/transactions.csv", File: "transactions.csv", Kind: core.KindCSV, Title: "Every transaction as a table"},
	},
	Imports: []core.PortableImport{
		{Path: "/api/v1/import/money.json", Kind: core.KindPocket, Form: "file", Title: "Adds the accounts, categories, transactions, subscriptions and budgets from another box; what is here already is left alone"},
		{Path: "/api/v1/import/bank.csv", Kind: core.KindBankCSV, Form: "file", Title: "Books a bank statement on the account named in the form field \"account\" (default \"Moved in\", opened if missing); rows already there are skipped"},
	},
}

// capabilities is what Pocket Search, Pocket Day and Pocket Hub may ask of
// Money (docs/capabilities.md in pocket-homelab-core): one fixed route each,
// answered in capabilities.go. Each pocket:* scope opens only its own route.
var capabilities = core.Capabilities{
	Search: &core.Searchable{What: "Your transactions by description, payee, notes, category, tag and receipt items, and your accounts and categories by name",
		Kinds: []string{"transaction", "account", "category"}, Bangs: []string{"money", "spend"}},
	Day:    &core.DayFeed{Label: "Money", One: "payment", Many: "payments", Unit: "amount", What: "What you paid, received and moved between your accounts that day"},
	Widget: &core.Widget{Title: "This month", What: "What you spent and received this month so far, what is left of your budgets and the next bills"},
	Capture: &core.QuickCapture{Kinds: []core.CaptureKind{
		{Kind: "expense", Label: "Expense", What: "A new expense on your usual account, from a line like \"12.50 lunch\"", Fields: []string{"date"}},
	}},
}

type linkRoute struct {
	methods string
	path    *regexp.Regexp
	scope   string // "" = any linked app
}

var linkRoutes = []linkRoute{
	{"GET", regexp.MustCompile(`^/api/v1/auth/me$`), ""},
	{"GET", regexp.MustCompile(`^/api/v1/accounts$`), "accounts:read"},
	{"GET", regexp.MustCompile(`^/api/v1/accounts/\d+/categories$`), "accounts:read"},
	{"GET", regexp.MustCompile(`^/api/v1/categories$`), "accounts:read"},
	{"POST", regexp.MustCompile(`^/api/v1/transactions$`), "transactions:write"},
	{"GET PUT DELETE", regexp.MustCompile(`^/api/v1/transactions/\d+$`), "transactions:write"},

	// jobs:read / jobs:run: Pocket Monitoring's Jobs tab (docs/jobs.md in pocket-homelab-monitoring)
	{"GET", regexp.MustCompile(`^/api/v1/scheduled-jobs$`), "jobs:read"},
	{"POST", regexp.MustCompile(`^/api/v1/scheduled-jobs/[a-z0-9-]+/run$`), "jobs:run"},

	// transactions:read: the person's transactions and what describes them,
	// natively and through the Firefly-compatible API (Pocket Travel's trip
	// costs and Pocket Day's journal point their Firefly client at
	// <money>/firefly). GET only: no write route, native or Firefly, is open.
	{"GET", regexp.MustCompile(`^/api/v1/transactions$`), "transactions:read"},
	{"GET", regexp.MustCompile(`^/api/v1/transactions/\d+$`), "transactions:read"},
	// recurring payments and their next date (Pocket Renewals tracks yearly subscriptions)
	{"GET", regexp.MustCompile(`^/api/v1/subscriptions(/\d+)?$`), "transactions:read"},
	{"GET", regexp.MustCompile(`^/api/v1/tags$`), "transactions:read"},
	{"GET", regexp.MustCompile(`^/api/v1/accounts$`), "transactions:read"},
	{"GET", regexp.MustCompile(`^/api/v1/categories$`), "transactions:read"},
	{"GET", regexp.MustCompile(`^/api/v1/places$`), "transactions:read"}, // purchases with a location (Pocket Movement's map, Pocket Day's stops)
	{"GET", regexp.MustCompile(`^/firefly/api/v1/(about|about/user|currencies)$`), "transactions:read"},
	{"GET", regexp.MustCompile(`^/firefly/api/v1/accounts(/\d+(/transactions)?)?$`), "transactions:read"},
	{"GET", regexp.MustCompile(`^/firefly/api/v1/categories(/\d+)?$`), "transactions:read"},
	{"GET", regexp.MustCompile(`^/firefly/api/v1/tags(/[^/]+(/transactions)?)?$`), "transactions:read"},
	{"GET", regexp.MustCompile(`^/firefly/api/v1/transactions(/\d+)?$`), "transactions:read"},
}

var errLinkScope = errors.New("outside the link's scope")

// linkAllows reports whether a link token may make this request.
func linkAllows(p *principal, r *http.Request) bool {
	if p != nil && (portable.LinkAllows(p.Scopes, r) || changeFeed.LinkAllows(p.Scopes, r) || capabilities.LinkAllows(p.Scopes, r)) {
		return true
	}
	for _, lr := range linkRoutes {
		if !strings.Contains(" "+lr.methods+" ", " "+r.Method+" ") || !lr.path.MatchString(r.URL.Path) {
			continue
		}
		if lr.scope == "" || p.hasScope(lr.scope) {
			return true
		}
	}
	return false
}

// hasScope reports whether a link token carries a scope.
func (p *principal) hasScope(scope string) bool {
	if p == nil {
		return false
	}
	for _, sc := range p.Scopes {
		if sc == scope {
			return true
		}
	}
	return false
}

// linkApp returns the acting app's slug when the request came in on a link token.
func linkApp(p *principal) string {
	if p != nil && p.Kind == "link" {
		return p.LinkApp
	}
	return ""
}

func principalFrom(ctx context.Context) *principal {
	p, _ := ctx.Value(principalKey).(*principal)
	return p
}
