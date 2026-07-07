// Package cp is the control-plane store: accounts, orgs, memberships,
// projects, sessions, configuration layers, and the plugin marketplace —
// the data model ported from the TS BFF (web/apps/bff/src/db/client.ts).
//
// The store is plain database/sql over one of two drivers: embedded SQLite
// (modernc.org/sqlite, CGO-free) by default, or external Postgres
// (github.com/jackc/pgx/v5/stdlib) when the URL says so. The schema is
// bootstrapped idempotently on every Open, mirroring the BFF's
// CREATE TABLE IF NOT EXISTS behavior, so first boot and tests need no
// migration files.
package cp

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver "pgx"
	_ "modernc.org/sqlite"             // database/sql driver "sqlite"
)

// Dialect identifies which SQL dialect the DB speaks. Dialect differences are
// kept to two places: placeholder style (see Rebind) and nothing else — the
// schema in schema.go is dialect-neutral.
type Dialect int

const (
	DialectSQLite Dialect = iota
	DialectPostgres
)

// String returns the dialect name for logs and test output.
func (d Dialect) String() string {
	switch d {
	case DialectPostgres:
		return "postgres"
	default:
		return "sqlite"
	}
}

// DB is a control-plane database handle: an *sql.DB plus the dialect it was
// opened with.
type DB struct {
	*sql.DB
	dialect Dialect
}

// Dialect reports which dialect this handle speaks.
func (d *DB) Dialect() Dialect { return d.dialect }

// sqlitePragmas is appended to every SQLite DSN. modernc.org/sqlite documents
// the `_pragma=<name>(<value>)` query parameter in driver.go (v1.53.0, Open
// doc comment): "Each value will be run as a 'PRAGMA ...' statement (with the
// PRAGMA keyword added for you)" — applied per pool connection, which is what
// per-connection pragmas like foreign_keys require. The driver splits the DSN
// at '?' even for plain paths and ":memory:" (conn.go newConn), so the params
// may be appended to any DSN form.
const sqlitePragmas = "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"

// Open opens the control-plane database and bootstraps the schema.
//
// URL forms:
//   - "postgres://…" or "postgresql://…" — external Postgres via pgx stdlib.
//   - anything else — a SQLite DSN: a filesystem path, a "file:" URI, or
//     ":memory:" (tests). Path resolution (e.g. defaulting to the data dir)
//     belongs to cmd wiring, so an empty string is an error here.
func Open(databaseURL string) (*DB, error) {
	if databaseURL == "" {
		return nil, fmt.Errorf("cp: empty database URL (caller must pass a SQLite path or a postgres:// URL)")
	}
	if strings.HasPrefix(databaseURL, "postgres://") || strings.HasPrefix(databaseURL, "postgresql://") {
		return open("pgx", databaseURL, DialectPostgres, 0)
	}

	dsn := databaseURL
	if strings.Contains(dsn, "?") {
		dsn += "&" + sqlitePragmas
	} else {
		dsn += "?" + sqlitePragmas
	}
	// A pure in-memory SQLite database is private to its connection: with a
	// pool >1, each conn would see a different empty database. Cap the pool.
	maxConns := 0
	if strings.Contains(databaseURL, ":memory:") || strings.Contains(databaseURL, "mode=memory") {
		maxConns = 1
	}
	return open("sqlite", dsn, DialectSQLite, maxConns)
}

func open(driver, dsn string, dialect Dialect, maxConns int) (*DB, error) {
	sdb, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("cp: open %s: %w", dialect, err)
	}
	if maxConns > 0 {
		sdb.SetMaxOpenConns(maxConns)
	}
	db := &DB{DB: sdb, dialect: dialect}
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
// per dialect (SQLite has no ALTER TABLE ADD COLUMN IF NOT EXISTS) and only
// ALTERs when the column is absent, so it is safe on both fresh and existing
// databases.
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

// hasColumn reports whether table.column exists, using each dialect's schema
// introspection (SQLite pragma_table_info vs Postgres information_schema).
func (d *DB) hasColumn(table, column string) (bool, error) {
	var q string
	switch d.dialect {
	case DialectPostgres:
		q = `SELECT COUNT(*) FROM information_schema.columns WHERE table_name = ? AND column_name = ?`
	default:
		q = `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`
	}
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
// lexicographically, so TEXT comparisons order correctly in both dialects.
func Now() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
