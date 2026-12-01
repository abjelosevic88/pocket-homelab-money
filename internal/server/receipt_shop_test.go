package server

import (
	"fmt"
	"testing"

	"github.com/abjelosevic88/pocket-homelab-money/internal/store"
)

// A receipt booked from its QR code alone can be named by hand: the shop goes
// to the transaction as payee unless the person wrote their own there.
func TestReceiptShopByHand(t *testing.T) {
	fake := &fakeSUF{receipts: map[uint32]string{
		7: sufTestJSON(7, 2, [3]any{"Deterdzent/KO", 1.0, 16.22}),
	}}
	receiptTransport = fake
	defer func() { receiptTransport = nil }()

	c := newTestServer(t)
	var bank store.Account
	c.do("POST", "/api/v1/accounts", map[string]any{"name": "UniCredit", "currency": "BAM"}, &bank)
	c.do("PUT", "/api/v1/receipts/settings", map[string]any{"card_account_id": bank.ID}, nil)

	fake.offline.Store(true)
	var off scanOut
	if c.do("POST", "/api/v1/receipts/scan", map[string]any{"url": sufTestLink(7, 16.22)}, &off); off.Status != "partial" || off.Receipt == nil || off.Transaction == nil {
		t.Fatalf("offline: %+v", off)
	}
	if off.Transaction.Payee != "" {
		t.Fatalf("payee before naming %q", off.Transaction.Payee)
	}
	rid, path := off.Receipt.ID, fmt.Sprintf("/api/v1/receipts/%d", off.Receipt.ID)
	var got store.Receipt
	c.do("GET", path, nil, &got)
	if got.Complete || !got.StillTrying {
		t.Fatalf("still trying: %+v", got)
	}

	type shopOut struct {
		Receipt     store.Receipt      `json:"receipt"`
		Transaction *store.Transaction `json:"transaction"`
	}
	var named shopOut
	if code := c.do("PUT", path+"/shop", map[string]any{"shop_name": " Bingo ", "shop_note": "household supplies"}, &named); code != 200 {
		t.Fatalf("name shop: %d", code)
	}
	if named.Receipt.ID != rid || named.Receipt.ShopName != "Bingo" || named.Receipt.ShopNote != "household supplies" || named.Transaction == nil || named.Transaction.Payee != "Bingo" {
		t.Fatalf("named: %+v / %+v", named.Receipt, named.Transaction)
	}
	// renamed: the payee it set follows
	c.do("PUT", path+"/shop", map[string]any{"shop_name": "Bingo Borik"}, &named)
	if named.Transaction == nil || named.Transaction.Payee != "Bingo Borik" || named.Receipt.ShopNote != "" {
		t.Fatalf("renamed: %+v / %+v", named.Receipt, named.Transaction)
	}
	// a payee the person wrote stays
	tid := off.Transaction.ID
	c.do("PUT", fmt.Sprintf("/api/v1/transactions/%d", tid), map[string]any{"payee": "Mine"}, nil)
	c.do("PUT", path+"/shop", map[string]any{"shop_name": "Other"}, &named)
	if named.Transaction != nil {
		t.Fatalf("payee overwritten: %+v", named.Transaction)
	}
	var tx store.Transaction
	c.do("GET", fmt.Sprintf("/api/v1/transactions/%d", tid), nil, &tx)
	if tx.Payee != "Mine" {
		t.Fatalf("payee %q", tx.Payee)
	}

	// once the tax office sends it, the receipt has its own shop
	fake.offline.Store(false)
	var retried scanOut
	c.do("POST", fmt.Sprintf("/api/v1/receipts/scans/%d/retry", off.Scan.ID), nil, &retried)
	got = store.Receipt{}
	c.do("GET", path, nil, &got)
	if retried.Status != "booked" || !got.Complete || got.StillTrying {
		t.Fatalf("retry: %s %+v", retried.Status, got)
	}
	if code := c.do("PUT", path+"/shop", map[string]any{"shop_name": "X"}, nil); code != 400 {
		t.Fatalf("naming a complete receipt: %d", code)
	}
}
