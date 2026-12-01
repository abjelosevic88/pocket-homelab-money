package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"strings"

	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// The change feed (docs/changes.md in pocket-homelab-core): what changed in
// the export's categories[] and transactions[] since a reader's cursor,
// deletions included. SQLite triggers journal every change in the same
// transaction; the feed then loads the records through the export's own
// code (server/changes.go).
//
// The owner of a journal row is a person's user id as text, and it names
// everyone whose export holds the record:
//
//   - a category is in its user_id's export only (ListCategories);
//   - a transaction is in the export of everyone who sees its account or the
//     other account of its transfer: their owners and their members
//     (visibleAccounts and TxFilter.where). A transaction on a shared
//     account is journalled once per person who sees it.
//
// A transaction's element also carries values from other tables (the
// account's name and currency, category, tag, subscription and creator
// names, attachment count, receipt and its items): a change there is a
// change of every transaction showing it, fanned out to all who see them.
// amount_home is stored on the row (re-valuing writes it), and the home
// currency is the export's meta, sent with every answer.
var ChangeFeed = &core.ChangeFeed{Sources: []core.ChangeSource{
	// categories[]: the category, and its children (full_name names the parent)
	{Kind: "category", Table: "categories",
		Rows: `SELECT {row}.user_id AS owner, {row}.id AS id UNION ALL SELECT c.user_id, c.id FROM categories c WHERE c.parent_id = {row}.id`},
	// tx_count counts the transactions booked in it
	{Kind: "category", Table: "transactions", Columns: []string{"category_id"},
		Rows: `SELECT c.user_id AS owner, c.id AS id FROM categories c WHERE c.id = {row}.category_id`},

	// transactions[]: the row itself, as it is (NEW) and as it was (OLD: an
	// account moved away from someone is gone for them)
	{Kind: "transaction", Table: "transactions",
		Rows: `SELECT a.owner_id AS owner, {row}.id AS id FROM accounts a WHERE a.id IN ({row}.account_id, {row}.to_account_id)
			UNION SELECT m.user_id, {row}.id FROM account_members m WHERE m.account_id IN ({row}.account_id, {row}.to_account_id)`},
	{Kind: "transaction", Table: "transaction_tags", Rows: txViewers(`t.id = {row}.transaction_id`)},
	{Kind: "transaction", Table: "transaction_splits", Rows: txViewers(`t.id = {row}.transaction_id`)},
	{Kind: "transaction", Table: "attachments", Columns: []string{"transaction_id"}, Rows: txViewers(`t.id = {row}.transaction_id`)},
	{Kind: "transaction", Table: "receipts", Columns: []string{"transaction_id", "provider"}, Rows: txViewers(`t.id = {row}.transaction_id`)},
	{Kind: "transaction", Table: "receipt_items", Columns: []string{"receipt_id", "line", "name", "quantity", "unit", "total", "product_id"},
		Rows: txViewers(`t.id = (SELECT r.transaction_id FROM receipts r WHERE r.id = {row}.receipt_id)`)},
	{Kind: "transaction", Table: "products", Columns: []string{"group_id"},
		Rows: txViewers(`t.id IN (SELECT r.transaction_id FROM receipt_items i JOIN receipts r ON r.id = i.receipt_id WHERE i.product_id = {row}.id)`)},
	{Kind: "transaction", Table: "product_groups", Columns: []string{"icon"},
		Rows: txViewers(`t.id IN (SELECT r.transaction_id FROM products p JOIN receipt_items i ON i.product_id = p.id JOIN receipts r ON r.id = i.receipt_id WHERE p.group_id = {row}.id)`)},
	{Kind: "transaction", Table: "tags", Columns: []string{"name"},
		Rows: txViewers(`t.id IN (SELECT x.transaction_id FROM transaction_tags x WHERE x.tag_id = {row}.id)`)},
	{Kind: "transaction", Table: "categories", Columns: []string{"name", "icon", "color"},
		Rows: txViewers(`t.category_id = {row}.id OR t.id IN (SELECT s.transaction_id FROM transaction_splits s WHERE s.category_id = {row}.id)`)},
	{Kind: "transaction", Table: "subscriptions", Columns: []string{"name"}, Rows: txViewers(`t.subscription_id = {row}.id`)},
	{Kind: "transaction", Table: "users", Columns: []string{"name", "email"}, Rows: txViewers(`t.created_by = {row}.id`)},
	// an account: its name and currency are on its transactions; a new owner
	// sees them (NEW), the old one no longer does (OLD); deleting it cascades
	// to its transactions, named here before they go
	{Kind: "transaction", Table: "accounts", Columns: []string{"name", "currency", "owner_id"},
		Rows: `SELECT {row}.owner_id AS owner, t.id AS id FROM transactions t WHERE t.account_id = {row}.id OR t.to_account_id = {row}.id
			UNION ` + txViewers(`t.account_id = {row}.id OR t.to_account_id = {row}.id`)},
	// sharing an account with someone shows them its transactions; ending it
	// takes them away
	{Kind: "transaction", Table: "account_members", Columns: []string{"account_id", "user_id"},
		Rows: `SELECT {row}.user_id AS owner, t.id AS id FROM transactions t WHERE t.account_id = {row}.account_id OR t.to_account_id = {row}.account_id`},
}}

// txViewers is the fan-out to the transactions picked by where (on t) for
// everyone who sees them: the owners and members of their accounts.
func txViewers(where string) string {
	return `SELECT a.owner_id AS owner, t.id AS id FROM transactions t JOIN accounts a ON a.id IN (t.account_id, t.to_account_id) WHERE (` + where + `)
		UNION SELECT m.user_id, t.id FROM transactions t JOIN account_members m ON m.account_id IN (t.account_id, t.to_account_id) WHERE (` + where + `)`
}

// dropChangeTriggers removes the feed's triggers before migrations run: a
// migration that rebuilds a table (CREATE new, DROP, RENAME) fails while a
// trigger on another table names it. Open puts them back (Install) after
// the migrations, and since what the migrations changed was not journalled,
// a reader's cursor from before is answered with a reset (a full listing).
func dropChangeTriggers(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'pocket_changes_%'`)
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		names = append(names, n)
	}
	rows.Close()
	for _, n := range names {
		if _, err := db.ExecContext(ctx, `DROP TRIGGER IF EXISTS "`+strings.ReplaceAll(n, `"`, `""`)+`"`); err != nil {
			return err
		}
	}
	// A new journal identity: the SDK answers every cursor from before with a
	// reset (it names another journal), also when the journal is empty.
	var b [8]byte
	_, _ = rand.Read(b[:])
	_, err = db.ExecContext(ctx, `UPDATE pocket_changes_meta SET v = ? WHERE k = 'log'`, hex.EncodeToString(b[:]))
	if err != nil && strings.Contains(err.Error(), "no such table") {
		err = nil // the feed was never installed
	}
	return err
}
