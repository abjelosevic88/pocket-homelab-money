package store

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// rebuildMembers rebuilds account_members the way a migration rebuilds a
// table (CREATE new, copy, DROP, RENAME), as applyMigration runs one:
// foreign keys off, one transaction.
func rebuildMembers(db *sql.DB) error {
	_, _ = db.Exec(`PRAGMA foreign_keys = OFF`)
	defer db.Exec(`PRAGMA foreign_keys = ON`) //nolint:errcheck
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`CREATE TABLE members_new (account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			role TEXT NOT NULL DEFAULT 'editor', created_at TEXT NOT NULL DEFAULT '', PRIMARY KEY (account_id, user_id))`,
		`INSERT INTO members_new SELECT account_id, user_id, role, created_at FROM account_members`,
		`DROP TABLE account_members`,
		`ALTER TABLE members_new RENAME TO account_members`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func readFeed(t *testing.T, db *sql.DB, since string) *core.Changes {
	t.Helper()
	req := httptest.NewRequest("GET", core.ChangesPath+"?since="+since, nil)
	got, err := ChangeFeed.Read(req, db, core.ChangeReader{
		Owner: func(*http.Request) (string, error) { return "1", nil },
		Load:  func(*http.Request, string, []string) (map[string]any, error) { return map[string]any{}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// A migration that rebuilds a table fails while a feed trigger on another
// table names it; migrate drops the triggers first, Open puts them back, and
// a cursor from before answers with a reset (what the migration changed was
// not journalled).
func TestChangeFeedAcrossMigrations(t *testing.T) {
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(t.TempDir(), "t.db")
	st, err := Open(path, log)
	if err != nil {
		t.Fatal(err)
	}
	u := &User{Email: "a@example.com", Name: "A", Role: "admin"}
	if err := st.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAccount(ctx, &Account{OwnerID: u.ID, Name: "Cash", Kind: "cash", Currency: "EUR"}); err != nil {
		t.Fatal(err)
	}
	cursor, err := ChangeFeed.Cursor(ctx, st.DB)
	if err != nil {
		t.Fatal(err)
	}
	if err := rebuildMembers(st.DB); err == nil || !strings.Contains(err.Error(), "pocket_changes_") {
		t.Fatalf("a rebuild under the feed's triggers: %v", err)
	}

	// a pending migration (this one can run again): the triggers go first
	if _, err := st.DB.Exec(`DELETE FROM schema_migrations WHERE name = '0018_item_guess_every_expense.sql'`); err != nil {
		t.Fatal(err)
	}
	if err := dropChangeTriggers(ctx, st.DB); err != nil {
		t.Fatal(err)
	}
	if err := rebuildMembers(st.DB); err != nil {
		t.Fatalf("a rebuild without them: %v", err)
	}
	st.Close()

	// the next start runs the pending migration and installs the triggers again
	st, err = Open(path, log)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var n int
	_ = st.DB.QueryRow(`SELECT COUNT(1) FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'pocket_changes_%'`).Scan(&n)
	if n != 3*len(ChangeFeed.Sources) {
		t.Fatalf("%d triggers after the start, want %d", n, 3*len(ChangeFeed.Sources))
	}
	got := readFeed(t, st.DB, cursor)
	if !got.Reset {
		t.Fatalf("a cursor from before the migration: %+v", got)
	}
	if again := readFeed(t, st.DB, got.Cursor); again.Reset {
		t.Fatalf("the new cursor: %+v", again)
	}
}
