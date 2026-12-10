package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/abjelosevic88/pocket-homelab-money/internal/fiscal"
	"github.com/abjelosevic88/pocket-homelab-money/internal/notify"
	"github.com/abjelosevic88/pocket-homelab-money/internal/store"
)

// ---- the daily product check ----
//
// Once a day (at the person's hour) every product without a group is
// looked at, in three passes:
//  1. keywords: the groups' keywords, as on every scan;
//  2. similar: a product whose first word only ever appears in one group's
//     products joins that group ("Jabuka zlatni" next to "Jabuka BIO" in
//     Fruit);
//  3. AI (when chosen): the rest are sent once — names only, with the
//     groups, their keywords and example products — and the AI places
//     them or suggests new groups, which are created right away (or, with
//     that switched off, wait in the report for a click).
// With AI sorting of categories switched on, products without a category
// are sorted too. Every run leaves a report and, if wanted, a notification.

type checkMove struct {
	ProductID int64  `json:"product_id"`
	Product   string `json:"product"`
	GroupID   int64  `json:"group_id"`
	Group     string `json:"group"`
	Icon      string `json:"icon"`
	How       string `json:"how"` // keywords | similar | ai
}

type checkSuggestion struct {
	Name       string   `json:"name"`
	Icon       string   `json:"icon"`
	Keywords   string   `json:"keywords"`
	Products   []string `json:"products"`
	ProductIDs []int64  `json:"product_ids"`
	GroupID    int64    `json:"group_id,omitempty"` // set once it was created
}

type checkReport struct {
	Moves       []checkMove       `json:"moves"`
	Suggestions []checkSuggestion `json:"suggestions"`
	Created     []checkSuggestion `json:"created,omitempty"`
	Left        []string          `json:"left"`
	AINote      string            `json:"ai_note,omitempty"`
}

// firstWord is a product key's first real word: letters, at least three
// of them ("ods424 pritiskivac…" → "pritiskivac").
func firstWord(key string) string {
	for _, w := range strings.Fields(key) {
		if len([]rune(w)) < 3 || strings.ContainsFunc(w, unicode.IsDigit) {
			continue
		}
		return strings.Trim(w, ".,-+/%")
	}
	return ""
}

// runProductCheck runs the passes over every product without a group, or
// only the given ones (a receipt just scanned). trigger: daily | manual | scan.
func (s *Server) runProductCheck(ctx context.Context, trigger string, only []int64) (*store.ProductCheckRun, error) {
	return s.runProductCheckMode(ctx, trigger, only, "")
}

// runProductCheckMode runs the check in a given mode ("keywords" leaves the
// AI out, "" is the person's setting): a scan places by keywords and similar
// products before booking and asks the AI after (refineLater).
func (s *Server) runProductCheckMode(ctx context.Context, trigger string, only []int64, mode string) (*store.ProductCheckRun, error) {
	if trigger != "manual" {
		ctx = autoAI(ctx, featGrouping) // the daily check and grouping on scan run by themselves
	}
	uid := actorID(ctx)
	rs := s.store.GetReceiptSettings(ctx, uid)
	if mode == "" {
		mode = rs.GroupJob
	}
	run := &store.ProductCheckRun{Trigger: trigger, Mode: mode, StartedAt: store.Now()}
	if run.Mode == "off" {
		run.Mode = "keywords" // "run now" works with the job switched off
	}
	rep := checkReport{Moves: []checkMove{}, Suggestions: []checkSuggestion{}, Left: []string{}}
	groups, err := s.store.ListGroups(ctx, uid)
	if err != nil {
		return nil, err
	}
	byID := map[int64]store.ProductGroup{}
	for _, g := range groups {
		byID[g.ID] = g
	}
	scope := func(list []store.UngroupedProduct) []store.UngroupedProduct {
		if only == nil {
			return list
		}
		want := map[int64]bool{}
		for _, id := range only {
			want[id] = true
		}
		var out []store.UngroupedProduct
		for _, p := range list {
			if want[p.ID] {
				out = append(out, p)
			}
		}
		return out
	}
	all, err := s.store.UngroupedProducts(ctx, uid)
	if err != nil {
		return nil, err
	}
	before := scope(all)
	run.Checked = len(before)
	move := func(p store.UngroupedProduct, gid int64, how string) {
		g := byID[gid]
		rep.Moves = append(rep.Moves, checkMove{ProductID: p.ID, Product: p.Name, GroupID: gid, Group: g.Name, Icon: g.Icon, How: how})
	}

	// 1. keywords
	if _, err := s.store.RegroupProducts(ctx, uid); err != nil {
		return nil, err
	}
	afterAll, _ := s.store.UngroupedProducts(ctx, uid)
	after := scope(afterAll)
	still := map[int64]bool{}
	for _, p := range after {
		still[p.ID] = true
	}
	for _, p := range before {
		if !still[p.ID] {
			if gid := store.GroupFor(p.Key, groups); gid != nil {
				move(p, *gid, "keywords")
				run.ByKeywords++
			}
		}
	}

	// 2. similar products
	grouped, _ := s.store.GroupedProducts(ctx, uid)
	wordGroups := map[string]map[int64]bool{}
	for _, g := range grouped {
		if w := firstWord(g.Key); w != "" {
			if wordGroups[w] == nil {
				wordGroups[w] = map[int64]bool{}
			}
			wordGroups[w][g.GroupID] = true
		}
	}
	var left []store.UngroupedProduct
	for _, p := range after {
		w := firstWord(p.Key)
		if gs := wordGroups[w]; w != "" && len(gs) == 1 {
			for gid := range gs {
				if err := s.store.SetProductGroup(ctx, uid, p.ID, gid, "similar"); err == nil {
					move(p, gid, "similar")
					run.BySimilar++
				}
			}
			continue
		}
		left = append(left, p)
	}

	// 3. AI
	if run.Mode == "ai" && len(left) > 0 {
		var ask []store.UngroupedProduct
		for _, p := range left {
			if !p.AIAsked {
				ask = append(ask, p)
			}
		}
		if len(ask) > 0 {
			placed, sugg, note := s.aiGroupProducts(ctx, ask, groups, grouped)
			rep.AINote = note
			done := map[int64]bool{}
			for _, p := range ask {
				if gid, ok := placed[p.ID]; ok {
					if err := s.store.SetProductGroup(ctx, uid, p.ID, gid, "ai"); err == nil {
						move(p, gid, "ai")
						run.ByAI++
						done[p.ID] = true
					}
				}
			}
			if rs.AutoGroups {
				for _, sg := range sugg {
					g, placedIDs, err := s.createSuggestedGroup(ctx, sg)
					if err != nil {
						s.log.Warn("product check: create group", "group", sg.Name, "err", err)
						rep.Suggestions = append(rep.Suggestions, sg)
						continue
					}
					byID[g.ID] = *g
					sg.GroupID = g.ID
					rep.Created = append(rep.Created, sg)
					for _, id := range placedIDs {
						for _, p := range ask {
							if p.ID == id {
								move(p, g.ID, "ai")
								run.ByAI++
								done[id] = true
							}
						}
					}
				}
				if len(rep.Created) > 0 {
					// the new groups' keywords catch the rest ("Krofna" joins the new Bakery)
					if _, err := s.store.RegroupProducts(ctx, uid); err == nil {
						fresh, _ := s.store.ListGroups(ctx, uid)
						nowUngrouped, _ := s.store.UngroupedProducts(ctx, uid)
						still := map[int64]bool{}
						for _, p := range nowUngrouped {
							still[p.ID] = true
						}
						for _, p := range left {
							if !done[p.ID] && !still[p.ID] {
								if gid := store.GroupFor(p.Key, fresh); gid != nil {
									byID[*gid] = groupByID(fresh, *gid)
									move(p, *gid, "keywords")
									run.ByKeywords++
								}
								done[p.ID] = true
							}
						}
					}
				}
			} else {
				rep.Suggestions = append(rep.Suggestions, sugg...)
			}
			var rest []store.UngroupedProduct
			for _, p := range left {
				if !done[p.ID] {
					rest = append(rest, p)
				}
			}
			left = rest
		}
		if rs.AIItems && trigger != "scan" { // a scan sorts its own products right after
			if _, n, err := s.sortProducts(ctx, nil, 300); err == nil {
				run.Categorized = n
			}
		}
	}
	for i, p := range left {
		if i == 60 {
			break
		}
		rep.Left = append(rep.Left, p.Name)
	}
	run.StillUngrouped = len(left)
	run.FinishedAt = store.Now()
	b, _ := json.Marshal(rep)
	run.Report = b
	// a scan leaves a report only when it placed or suggested something
	if trigger != "scan" || len(rep.Moves) > 0 || len(rep.Suggestions) > 0 || len(rep.Created) > 0 {
		if err := s.store.SaveProductCheckRun(ctx, uid, run); err != nil {
			return nil, err
		}
	}
	if trigger == "daily" && rs.GroupJobNotify && (len(rep.Moves) > 0 || len(rep.Suggestions) > 0 || len(rep.Created) > 0) { // a run by hand shows its report on screen
		s.notifyProductCheck(ctx, run, rep)
	}
	return run, nil
}

// aiGroupProducts asks the AI to put products into the person's groups, or
// suggest new groups for the ones that fit none.
func (s *Server) aiGroupProducts(ctx context.Context, ask []store.UngroupedProduct, groups []store.ProductGroup, grouped []store.GroupedProduct) (map[int64]int64, []checkSuggestion, string) {
	uid := actorID(ctx)
	placed := map[int64]int64{}
	client, detail := s.receiptAI(ctx)
	if client == nil {
		return placed, nil, "AI was not available: " + detail
	}
	examples := map[int64][]string{}
	for _, g := range grouped {
		if len(examples[g.GroupID]) < 6 {
			examples[g.GroupID] = append(examples[g.GroupID], g.Name)
		}
	}
	valid := map[int64]bool{}
	var b strings.Builder
	b.WriteString("Product groups (id: name; keywords; example products):\n")
	for _, g := range groups {
		valid[g.ID] = true
		fmt.Fprintf(&b, "- %d: %s; %s", g.ID, g.Name, g.Keywords)
		if ex := examples[g.ID]; len(ex) > 0 {
			fmt.Fprintf(&b, "; e.g. %s", strings.Join(ex, ", "))
		}
		b.WriteString("\n")
	}
	var sugg []checkSuggestion
	for start := 0; start < len(ask) && start < 300; start += 60 {
		batch := ask[start:min(start+60, len(ask))]
		var u strings.Builder
		u.WriteString(b.String())
		u.WriteString("\nProducts:\n")
		for i, p := range batch {
			if p.Shop != "" {
				fmt.Fprintf(&u, "%d. %s (bought at %s)\n", i+1, p.Name, p.Shop)
			} else {
				fmt.Fprintf(&u, "%d. %s\n", i+1, p.Name)
			}
		}
		var out struct {
			Items []struct {
				N       int    `json:"n"`
				GroupID FlexID `json:"group_id"`
			} `json:"items"`
			NewGroups []struct {
				Name     string `json:"name"`
				Icon     string `json:"icon"`
				Keywords string `json:"keywords"`
				Products []int  `json:"products"`
			} `json:"new_groups"`
		}
		actx, cancel := context.WithTimeout(ctx, 60*time.Second)
		usage, err := client.JSON(actx, groupPrompt, u.String(), &out)
		cancel()
		s.store.LogAI(ctx, uid, "product-groups", usage.Model, usage.PromptTokens, usage.CompletionTokens)
		ids := make([]int64, 0, len(batch))
		for _, p := range batch {
			ids = append(ids, p.ID)
		}
		if err != nil {
			if s.aiRefused(ctx, err) {
				return placed, sugg, err.Error() // the products are asked again once there is a key
			}
			return placed, sugg, "AI failed: " + err.Error()
		}
		s.aiAnswered(ctx)
		_ = s.store.MarkGroupAsked(ctx, ids)
		for _, it := range out.Items {
			if it.N >= 1 && it.N <= len(batch) && valid[int64(it.GroupID)] {
				placed[batch[it.N-1].ID] = int64(it.GroupID)
			}
		}
		for _, ng := range out.NewGroups {
			name := strings.TrimSpace(ng.Name)
			if name == "" {
				continue
			}
			sg := checkSuggestion{Name: name, Icon: strings.TrimSpace(ng.Icon), Keywords: tidyKeywords(ng.Keywords)}
			for _, n := range ng.Products {
				if n >= 1 && n <= len(batch) {
					if _, done := placed[batch[n-1].ID]; !done {
						sg.Products = append(sg.Products, batch[n-1].Name)
						sg.ProductIDs = append(sg.ProductIDs, batch[n-1].ID)
					}
				}
			}
			if len(sg.ProductIDs) > 0 {
				sugg = append(sugg, sg)
			}
		}
	}
	return placed, sugg, ""
}

// tidyKeywords writes a keyword list as "a, b, c" without repeats.
func tidyKeywords(list string) string {
	seen := map[string]bool{}
	var out []string
	for _, k := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ';' || r == '\n' }) {
		k = strings.TrimSpace(k)
		if k != "" && !seen[fiscal.Fold(k)] {
			seen[fiscal.Fold(k)] = true
			out = append(out, k)
		}
	}
	return strings.Join(out, ", ")
}

const groupPrompt = `You sort products from shop receipts into a person's product groups ("Milk", "Coffee"…). Receipts are from Bosnia and Herzegovina, Serbia, Montenegro or Croatia; names are short and abbreviated ("VODA PR 0,5L" is bottled water, "KESA" a shopping bag).

Put a product in a group only when it clearly belongs there, judging by the group's name, keywords and example products. For products that fit no group, suggest new groups — only when at least one product needs it — with a short English name, one emoji and comma-separated keywords in the receipt's language that would match such product names. The groups are created as you name them, so make them broad everyday kinds ("Bakery", "Deli meats", "Pet food"), never one per brand or product, and never a near-copy of a group that already exists.

Answer only JSON: {"items":[{"n":<product number>,"group_id":<id or null>}],"new_groups":[{"name":"…","icon":"…","keywords":"…","products":[<product numbers>]}]}.`

func (s *Server) notifyProductCheck(ctx context.Context, run *store.ProductCheckRun, rep checkReport) {
	c := s.clients(ctx)
	if !c.notify.Configured() {
		return
	}
	parts := []string{}
	if n := run.ByKeywords + run.BySimilar + run.ByAI; n > 0 {
		parts = append(parts, fmt.Sprintf("%d grouped (%d keywords, %d similar, %d AI)", n, run.ByKeywords, run.BySimilar, run.ByAI))
	}
	if len(rep.Created) > 0 {
		names := []string{}
		for _, sg := range rep.Created {
			names = append(names, strings.TrimSpace(sg.Icon+" "+sg.Name))
		}
		parts = append(parts, fmt.Sprintf("%d new groups: %s", len(rep.Created), strings.Join(names, ", ")))
	}
	if len(rep.Suggestions) > 0 {
		names := []string{}
		for _, sg := range rep.Suggestions {
			names = append(names, sg.Name)
		}
		parts = append(parts, fmt.Sprintf("%d new groups suggested: %s", len(rep.Suggestions), strings.Join(names, ", ")))
	}
	if run.StillUngrouped > 0 {
		parts = append(parts, fmt.Sprintf("%d still without a group", run.StillUngrouped))
	}
	link := strings.TrimRight(s.cfg.BaseURL, "/") + "/products?report=1"
	if err := c.notify.Send(ctx, notify.Message{Title: "🛒 Product check", Body: strings.Join(parts, "\n"), Priority: "info", Tags: []string{"shopping_cart"}, Link: link}); err != nil {
		s.log.Warn("product check notify", "err", err)
	}
}

// maybeProductCheck runs the daily check once a day at the person's hour.
func (s *Server) maybeProductCheck(ctx context.Context) {
	uid := actorID(ctx)
	rs := s.store.GetReceiptSettings(ctx, uid)
	if rs.GroupJob == "off" {
		return
	}
	now := time.Now()
	key := fmt.Sprintf("productcheck:day:%d", uid)
	if last, _, _ := s.store.CacheGet(ctx, key); last == now.Format("2006-01-02") || now.Hour() < rs.GroupJobHour {
		return
	}
	_ = s.store.CachePut(ctx, key, now.Format("2006-01-02"))
	if ungrouped, _ := s.store.UngroupedProducts(ctx, uid); len(ungrouped) == 0 {
		return // nothing to do, no empty report
	}
	if run, err := s.runProductCheck(ctx, "daily", nil); err != nil {
		s.log.Warn("product check", "user", uid, "err", err)
	} else {
		s.log.Info("product check", "user", uid, "keywords", run.ByKeywords, "similar", run.BySimilar, "ai", run.ByAI, "left", run.StillUngrouped)
	}
}

// ---- handlers ----

func (s *Server) handleProductCheckRuns(w http.ResponseWriter, r *http.Request) {
	runs, err := s.store.ProductCheckRuns(r.Context(), actorID(r.Context()), 30)
	if err != nil {
		s.fail(w, err, "product check")
		return
	}
	ungrouped, _ := s.store.UngroupedProducts(r.Context(), actorID(r.Context()))
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs, "ungrouped": len(ungrouped)})
}

func (s *Server) handleRunProductCheck(w http.ResponseWriter, r *http.Request) {
	run, err := s.runProductCheck(r.Context(), "manual", nil)
	if err != nil {
		s.fail(w, err, "product check")
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// createSuggestedGroup makes a group the check suggested (or finds the
// person's group of that name) and puts its products without a group in it.
func (s *Server) createSuggestedGroup(ctx context.Context, sg checkSuggestion) (*store.ProductGroup, []int64, error) {
	uid := actorID(ctx)
	name := strings.TrimSpace(sg.Name)
	if name == "" {
		return nil, nil, fmt.Errorf("a group needs a name")
	}
	var g *store.ProductGroup
	groups, err := s.store.ListGroups(ctx, uid)
	if err != nil {
		return nil, nil, err
	}
	for i := range groups {
		if fiscal.Fold(groups[i].Name) == fiscal.Fold(name) {
			g = &groups[i]
			break
		}
	}
	if g == nil {
		g = &store.ProductGroup{UserID: uid, Name: name, Icon: strings.TrimSpace(sg.Icon), Keywords: strings.Join(fiscal.Keywords(sg.Keywords), ", ")}
		if err := s.store.CreateGroup(ctx, g); err != nil {
			return nil, nil, err
		}
	}
	var placed []int64
	for _, id := range sg.ProductIDs {
		if p, err := s.store.GetProduct(ctx, uid, id); err == nil && p.GroupID == nil {
			if s.store.SetProductGroup(ctx, uid, id, g.ID, "ai") == nil {
				placed = append(placed, id)
			}
		}
	}
	return g, placed, nil
}

func groupByID(groups []store.ProductGroup, id int64) store.ProductGroup {
	for _, g := range groups {
		if g.ID == id {
			return g
		}
	}
	return store.ProductGroup{ID: id}
}

// handleCreateSuggestedGroup creates a group the check suggested and puts
// its products in it.
func (s *Server) handleCreateSuggestedGroup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in checkSuggestion
	if err := decode(r, &in); err != nil || strings.TrimSpace(in.Name) == "" {
		writeErr(w, http.StatusBadRequest, "a group needs a name")
		return
	}
	g, placed, err := s.createSuggestedGroup(ctx, in)
	if err != nil {
		s.fail(w, err, "create group")
		return
	}
	moved, _ := s.store.RegroupProducts(ctx, actorID(ctx))
	writeJSON(w, http.StatusCreated, map[string]any{"group": g, "placed": len(placed), "moved": moved})
}
