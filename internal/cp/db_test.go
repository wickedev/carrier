package cp

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// forEachDialect runs fn against an in-memory SQLite DB and, when
// TEST_DATABASE_URL is set, against that Postgres database too (skipped
// otherwise). The Postgres tables are cleared first so reruns are
// deterministic against a persistent database.
func forEachDialect(t *testing.T, fn func(t *testing.T, db *DB)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		db, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open(:memory:) = %v", err)
		}
		defer db.Close()
		fn(t, db)
	})

	t.Run("postgres", func(t *testing.T) {
		url := os.Getenv("TEST_DATABASE_URL")
		if url == "" {
			t.Skip("TEST_DATABASE_URL not set")
		}
		db, err := Open(url)
		if err != nil {
			t.Fatalf("Open(%q) = %v", url, err)
		}
		defer db.Close()
		for _, table := range []string{"api_key", "delivery", "automation", "webhook_source", "run", "membership", "org", "account"} {
			if _, err := db.Exec("DELETE FROM " + table); err != nil {
				t.Fatalf("clear %s: %v", table, err)
			}
		}
		fn(t, db)
	})
}

func TestOpenEmptyURL(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Fatal("Open(\"\") = nil error, want error")
	}
}

func TestOpenSQLitePragmas(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "carrier.db"))
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	defer db.Close()
	if got := db.Dialect(); got != DialectSQLite {
		t.Fatalf("Dialect() = %v, want sqlite", got)
	}

	tests := []struct {
		pragma string
		want   string
	}{
		{"journal_mode", "wal"},
		{"busy_timeout", "5000"},
		{"foreign_keys", "1"},
	}
	for _, tt := range tests {
		var got string
		if err := db.QueryRow("PRAGMA " + tt.pragma).Scan(&got); err != nil {
			t.Fatalf("PRAGMA %s: %v", tt.pragma, err)
		}
		if got != tt.want {
			t.Errorf("PRAGMA %s = %q, want %q", tt.pragma, got, tt.want)
		}
	}
}

// TestBootstrapIdempotent reopens the same database file: the second Open
// must re-run the CREATE TABLE IF NOT EXISTS bootstrap without error and
// without losing data.
func TestBootstrapIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "carrier.db")

	db, err := Open(path)
	if err != nil {
		t.Fatalf("first Open = %v", err)
	}
	if _, err := db.Exec(
		db.Rebind("INSERT INTO account (id, login, avatar_url, created_at) VALUES (?, ?, ?, ?)"),
		"acc-1", "alice", "https://example.com/a.png", Now(),
	); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db, err = Open(path)
	if err != nil {
		t.Fatalf("second Open = %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM account").Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("account count after reopen = %d, want 1", n)
	}
}

func TestCRUDSmoke(t *testing.T) {
	forEachDialect(t, func(t *testing.T, db *DB) {
		now := Now()

		if _, err := db.Exec(
			db.Rebind("INSERT INTO account (id, github_user_id, login, name, avatar_url, email, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)"),
			"acc-1", "gh-1", "alice", "Alice", "https://example.com/a.png", "alice@example.com", now,
		); err != nil {
			t.Fatalf("insert account: %v", err)
		}
		if _, err := db.Exec(
			db.Rebind("INSERT INTO org (id, kind, slug, name, owner_account_id, created_at) VALUES (?, ?, ?, ?, ?, ?)"),
			"org-1", "personal", "alice", "alice", "acc-1", now,
		); err != nil {
			t.Fatalf("insert org: %v", err)
		}
		if _, err := db.Exec(
			db.Rebind("INSERT INTO membership (account_id, org_id, role) VALUES (?, ?, ?)"),
			"acc-1", "org-1", "owner",
		); err != nil {
			t.Fatalf("insert membership: %v", err)
		}

		// Read back through a join with multiple placeholders (exercises Rebind numbering).
		var login, role string
		err := db.QueryRow(
			db.Rebind("SELECT a.login, m.role FROM account a JOIN membership m ON m.account_id = a.id WHERE m.org_id = ? AND m.role = ?"),
			"org-1", "owner",
		).Scan(&login, &role)
		if err != nil {
			t.Fatalf("select join: %v", err)
		}
		if login != "alice" || role != "owner" {
			t.Fatalf("select join = (%q, %q), want (alice, owner)", login, role)
		}

		// Update.
		res, err := db.Exec(db.Rebind("UPDATE org SET name = ? WHERE id = ?"), "Alice HQ", "org-1")
		if err != nil {
			t.Fatalf("update org: %v", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("update org affected %d rows, want 1", n)
		}
		var name string
		if err := db.QueryRow(db.Rebind("SELECT name FROM org WHERE id = ?"), "org-1").Scan(&name); err != nil {
			t.Fatalf("select org: %v", err)
		}
		if name != "Alice HQ" {
			t.Fatalf("org name = %q, want %q", name, "Alice HQ")
		}

		// Delete.
		if _, err := db.Exec(db.Rebind("DELETE FROM membership WHERE account_id = ? AND org_id = ?"), "acc-1", "org-1"); err != nil {
			t.Fatalf("delete membership: %v", err)
		}
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM membership").Scan(&n); err != nil {
			t.Fatalf("count membership: %v", err)
		}
		if n != 0 {
			t.Fatalf("membership count after delete = %d, want 0", n)
		}
	})
}

// TestPartialUniqueEmailIndex ports the BFF scenario from
// web/apps/bff/src/test/db-migration.test.ts:12-52 — the partial unique index
// account_password_email_unique constrains password accounts only.
func TestPartialUniqueEmailIndex(t *testing.T) {
	const avatar = "https://www.gravatar.com/avatar/x?d=identicon"
	insert := func(db *DB, id string, githubUserID any, login, email string, passwordHash any) error {
		_, err := db.Exec(
			db.Rebind("INSERT INTO account (id, github_user_id, login, avatar_url, email, password_hash, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)"),
			id, githubUserID, login, avatar, email, passwordHash, Now(),
		)
		return err
	}

	t.Run("rejects second password account with same email", func(t *testing.T) {
		forEachDialect(t, func(t *testing.T, db *DB) {
			if err := insert(db, "pw-1", nil, "a", "dup@example.com", "scrypt$aa$bb"); err != nil {
				t.Fatalf("first password account: %v", err)
			}
			if err := insert(db, "pw-2", nil, "b", "dup@example.com", "scrypt$cc$dd"); err == nil {
				t.Fatal("second password account with same email inserted, want unique violation")
			}
		})
	})

	t.Run("leaves GitHub accounts (null password hash) unconstrained", func(t *testing.T) {
		forEachDialect(t, func(t *testing.T, db *DB) {
			for i, gh := range []string{"gh-1", "gh-2"} {
				if err := insert(db, fmt.Sprintf("gh-acc-%d", i), gh, gh, "shared@example.com", nil); err != nil {
					t.Fatalf("github account %s: %v", gh, err)
				}
			}
			var n int
			if err := db.QueryRow(
				db.Rebind("SELECT COUNT(*) FROM account WHERE email = ?"), "shared@example.com",
			).Scan(&n); err != nil {
				t.Fatalf("count: %v", err)
			}
			if n != 2 {
				t.Fatalf("github accounts sharing an email = %d, want 2", n)
			}
		})
	})
}

func TestRebind(t *testing.T) {
	sqlite := &DB{dialect: DialectSQLite}
	pg := &DB{dialect: DialectPostgres}

	tests := []struct {
		in, wantPG string
	}{
		{"SELECT 1", "SELECT 1"},
		{"SELECT * FROM t WHERE a = ?", "SELECT * FROM t WHERE a = $1"},
		{"INSERT INTO t (a, b, c) VALUES (?, ?, ?)", "INSERT INTO t (a, b, c) VALUES ($1, $2, $3)"},
	}
	for _, tt := range tests {
		if got := sqlite.Rebind(tt.in); got != tt.in {
			t.Errorf("sqlite Rebind(%q) = %q, want unchanged", tt.in, got)
		}
		if got := pg.Rebind(tt.in); got != tt.wantPG {
			t.Errorf("postgres Rebind(%q) = %q, want %q", tt.in, got, tt.wantPG)
		}
	}
}
