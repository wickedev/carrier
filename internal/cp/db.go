// Package cp is the control-plane store: accounts, orgs, memberships,
// projects, sessions, configuration layers, and the plugin marketplace —
// the data model ported from the TS BFF (web/apps/bff/src/db/client.ts).
//
// The store is plain database/sql over Postgres (github.com/jackc/pgx/v5/stdlib).
// Postgres is required: SQLite is not supported, so the store is a single
// pgvector-capable path (the Context Engine, plan 04 phase 3, builds on it).
// The schema is bootstrapped idempotently on every Open, mirroring the BFF's
// CREATE TABLE IF NOT EXISTS behavior, so first boot and tests need no
// migration files.
package cp

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver "pgx"
)

// DB is a control-plane database handle: an *sql.DB over a Postgres connection.
type DB struct {
	*sql.DB
}

// Open opens the control-plane Postgres database and bootstraps the schema.
//
// databaseURL must be a "postgres://" or "postgresql://" URL. Any other value
// (including the empty string) is rejected: SQLite and other drivers are not
// supported — Postgres is required.
func Open(databaseURL string) (*DB, error) {
	if !strings.HasPrefix(databaseURL, "postgres://") && !strings.HasPrefix(databaseURL, "postgresql://") {
		return nil, fmt.Errorf("cp: DATABASE_URL must be a postgres:// URL")
	}
	sdb, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return nil, fmt.Errorf("cp: open postgres: %w", err)
	}
	db := &DB{DB: sdb}
	if err := db.bootstrap(); err != nil {
		sdb.Close()
		return nil, err
	}
	if err := db.migrate(); err != nil {
		sdb.Close()
		return nil, err
	}
	return db, nil
}

// addColumn is one additive column migration: a column a CREATE TABLE IF NOT
// EXISTS cannot add to a table that already existed from an earlier release.
type addColumn struct {
	table, column, typ string
}

// additiveColumns are applied idempotently after bootstrap so databases created
// by an earlier release gain columns added later. Append-only; each entry must
// be a nullable column (existing rows get NULL).
var additiveColumns = []addColumn{
	// run.automation_id — added in plan 03 phase 1; the run table itself
	// predates it (plan 02), so existing deployments need the ALTER.
	{"run", "automation_id", "TEXT"},
}

// migrate applies additive column migrations. It introspects the live schema
// (information_schema) and only ALTERs when the column is absent, so it is safe
// on both fresh and existing databases.
func (d *DB) migrate() error {
	for _, m := range additiveColumns {
		has, err := d.hasColumn(m.table, m.column)
		if err != nil {
			return fmt.Errorf("cp: migrate %s.%s: %w", m.table, m.column, err)
		}
		if has {
			continue
		}
		if _, err := d.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", m.table, m.column, m.typ)); err != nil {
			return fmt.Errorf("cp: migrate %s.%s: %w", m.table, m.column, err)
		}
	}
	return nil
}

// hasColumn reports whether table.column exists, via Postgres schema
// introspection (information_schema.columns).
func (d *DB) hasColumn(table, column string) (bool, error) {
	q := `SELECT COUNT(*) FROM information_schema.columns WHERE table_name = ? AND column_name = ?`
	var n int
	if err := d.QueryRow(d.Rebind(q), table, column).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// bootstrap applies the idempotent schema. Statements are executed one at a
// time because pgx's default (extended) protocol rejects multi-statement
// Exec; the DDL is written without literal semicolons or SQL comments so a
// plain split is safe.
func (d *DB) bootstrap() error {
	for _, stmt := range strings.Split(ddl, ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if _, err := d.Exec(stmt); err != nil {
			return fmt.Errorf("cp: bootstrap: %w\nstatement: %s", err, stmt)
		}
	}
	return nil
}

// Now returns the canonical timestamp representation for the schema's TEXT
// timestamp columns: UTC RFC 3339 with sub-second precision. RFC 3339 sorts
// lexicographically, so TEXT comparisons order correctly.
func Now() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
