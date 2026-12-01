package server

import (
	"net/http"
	"strconv"

	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
	"github.com/abjelosevic88/pocket-homelab-money/internal/store"
)

// Only what changed (docs/changes.md in pocket-homelab-core): GET
// /api/v1/pocket/changes lists the export's categories[] and transactions[]
// that changed since a reader's cursor, deletions included, for Pocket
// Insights' nightly pull. The journal's sources are in store/changes.go; the
// records are loaded through the export's own code, so each one is the
// element money.json writes.

var changeFeed = store.ChangeFeed

func (s *Server) changeReader() core.ChangeReader {
	return core.ChangeReader{
		Owner: func(r *http.Request) (string, error) { return strconv.FormatInt(actorID(r.Context()), 10), nil },
		Meta:  func(r *http.Request) (map[string]any, error) { return s.exportMeta(r.Context()), nil },
		Load:  s.feedLoad,
		IDs:   s.feedIDs,
	}
}

// feedLoad returns the records among ids that are in the person's export,
// each as the export writes it.
func (s *Server) feedLoad(r *http.Request, kind string, ids []string) (map[string]any, error) {
	ctx := r.Context()
	want := map[int64]bool{}
	var nums []int64
	for _, id := range ids {
		if n, err := strconv.ParseInt(id, 10, 64); err == nil && !want[n] {
			want[n] = true
			nums = append(nums, n)
		}
	}
	out := map[string]any{}
	switch kind {
	case "category":
		cats, err := s.store.ListCategories(ctx, actorID(ctx))
		if err != nil {
			return nil, err
		}
		for _, c := range cats {
			if want[c.ID] {
				out[strconv.FormatInt(c.ID, 10)] = c
			}
		}
	case "transaction":
		if len(nums) == 0 {
			return out, nil
		}
		txs, err := s.exportTransactions(ctx, nums)
		if err != nil {
			return nil, err
		}
		for _, t := range txs {
			out[strconv.FormatInt(t.ID, 10)] = t
		}
	}
	return out, nil
}

// feedIDs lists every record of a kind in the person's export, in its order.
func (s *Server) feedIDs(r *http.Request, kind string) ([]string, error) {
	ctx := r.Context()
	var nums []int64
	switch kind {
	case "category":
		cats, err := s.store.ListCategories(ctx, actorID(ctx))
		if err != nil {
			return nil, err
		}
		for _, c := range cats {
			nums = append(nums, c.ID)
		}
	case "transaction":
		var err error
		if nums, err = s.store.TransactionIDs(ctx, exportTxFilter(s.visibleIDs(ctx), nil)); err != nil {
			return nil, err
		}
	}
	out := make([]string, len(nums))
	for i, n := range nums {
		out[i] = strconv.FormatInt(n, 10)
	}
	return out, nil
}
