// Package cptest provides a shared Postgres backend for control-plane tests.
//
// It starts one pgvector/pgvector:pg17 container per test binary (lazily, once,
// via testcontainers-go) and hands each caller its own freshly-created database
// so tests are fully isolated and re-runnable. It deliberately does NOT import
// internal/cp (that would create an import cycle for cp's in-package tests): it
// returns a connection URL, and callers pass it to cp.Open.
//
// This package is imported only from _test.go files; the production binary
// (cmd/carrier) never links testcontainers — verify with
//
//	go list -deps ./cmd/carrier | grep testcontainers   # → empty
//
// Fallback: if TEST_DATABASE_URL is set (a base postgres:// URL), that server
// is used instead of starting a container — handy for CI images that already
// run Postgres, or machines without Docker. If neither Docker nor
// TEST_DATABASE_URL is available, FreshDB skips the test with a clear message.
package cptest

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver "pgx"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

var (
	baseOnce sync.Once
	baseURL  string
	adminDB  *sql.DB
	baseErr  error
	counter  atomic.Uint64
)

// base starts (once per test binary) the shared Postgres server and returns its
// base connection URL plus a shared, connection-capped admin pool used for the
// CREATE/DROP DATABASE round-trips. A single shared pool keeps the connection
// churn low no matter how many tests call FreshDB.
func base(ctx context.Context) (string, *sql.DB, error) {
	baseOnce.Do(func() {
		url := os.Getenv("TEST_DATABASE_URL")
		if url == "" {
			container, err := postgres.Run(ctx, "pgvector/pgvector:pg17",
				postgres.WithDatabase("carrier"),
				postgres.WithUsername("carrier"),
				postgres.WithPassword("carrier"),
				testcontainers.WithWaitStrategy(
					wait.ForLog("database system is ready to accept connections").
						WithOccurrence(2).
						WithStartupTimeout(90*time.Second),
				),
			)
			if err != nil {
				baseErr = err
				return
			}
			u, err := container.ConnectionString(ctx, "sslmode=disable")
			if err != nil {
				baseErr = err
				return
			}
			url = u
		}
		db, err := sql.Open("pgx", url)
		if err != nil {
			baseErr = err
			return
		}
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(2)
		if err := db.PingContext(ctx); err != nil {
			baseErr = err
			return
		}
		baseURL = url
		adminDB = db
	})
	return baseURL, adminDB, baseErr
}

// FreshDB creates a uniquely-named empty database on the shared Postgres server
// and returns its connection URL. The database is dropped when the test ends,
// so every test gets a clean, isolated schema. If no Postgres backend is
// available (no Docker and no TEST_DATABASE_URL), the test is skipped.
func FreshDB(t testing.TB) string {
	t.Helper()
	ctx := context.Background()

	b, admin, err := base(ctx)
	if err != nil {
		t.Skipf("cptest: no Postgres backend available (start Docker or set TEST_DATABASE_URL): %v", err)
	}

	name := fmt.Sprintf("carrier_test_%d_%d", os.Getpid(), counter.Add(1))
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("cptest: create database %s: %v", name, err)
	}

	t.Cleanup(func() {
		// A lingering pooled connection would block DROP DATABASE; terminate
		// any backend still attached to the test database first.
		_, _ = admin.Exec("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1", name)
		_, _ = admin.Exec("DROP DATABASE IF EXISTS " + name)
	})

	return withDBName(b, name)
}

// withDBName returns baseURL with its database path replaced by name.
func withDBName(baseURL, name string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return baseURL
	}
	u.Path = "/" + name
	return u.String()
}
