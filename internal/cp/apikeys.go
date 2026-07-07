package cp

// APIKey CRUD: bearer credentials for the /v1 program API (plan 03 Phase 1).
// key_hash is an opaque string: the api layer hashes the presented token
// (sha256) and stores/looks up only the digest — the plaintext key is never
// persisted, and this package performs no crypto. scopes_json is likewise an
// opaque blob the api layer parses.

import (
	"context"
	"database/sql"
	"fmt"
)

// APIKey is one row of the api_key table. Nullable columns are pointers;
// timestamps are TEXT RFC 3339 (see Now()). KeyHash is the opaque digest the
// api layer computes — never the plaintext key.
type APIKey struct {
	ID         string
	OrgID      string
	Name       string
	KeyHash    string // opaque sha256 digest supplied by the api layer
	ScopesJSON string // opaque: runs:write | runs:read | usage:read
	CreatedAt  string
	LastUsedAt *string
	RevokedAt  *string
}

// CreateAPIKey inserts k. Empty CreatedAt defaults to Now(). ID, OrgID, Name,
// and KeyHash are required.
func (d *DB) CreateAPIKey(ctx context.Context, k APIKey) error {
	if k.ID == "" || k.OrgID == "" || k.Name == "" || k.KeyHash == "" {
		return fmt.Errorf("cp: create api key: id, org_id, name, and key_hash are required")
	}
	if k.CreatedAt == "" {
		k.CreatedAt = Now()
	}
	_, err := d.ExecContext(ctx, d.Rebind(
		`INSERT INTO api_key (id, org_id, name, key_hash, scopes_json, created_at, last_used_at, revoked_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`),
		k.ID, k.OrgID, k.Name, k.KeyHash, k.ScopesJSON, k.CreatedAt, k.LastUsedAt, k.RevokedAt,
	)
	if err != nil {
		return fmt.Errorf("cp: create api key: %w", err)
	}
	return nil
}

const apiKeyColumns = `id, org_id, name, key_hash, scopes_json, created_at, last_used_at, revoked_at`

func scanAPIKey(scan func(dest ...any) error) (APIKey, error) {
	var k APIKey
	err := scan(
		&k.ID, &k.OrgID, &k.Name, &k.KeyHash, &k.ScopesJSON, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt,
	)
	return k, err
}

// GetAPIKeyByHash returns the key whose key_hash equals hash; ok is false when
// none exists. The caller inspects RevokedAt to reject revoked keys. hash is the
// opaque digest the api layer computed from the presented bearer token.
func (d *DB) GetAPIKeyByHash(ctx context.Context, hash string) (APIKey, bool, error) {
	row := d.QueryRowContext(ctx, d.Rebind(
		`SELECT `+apiKeyColumns+` FROM api_key WHERE key_hash = ?`), hash)
	k, err := scanAPIKey(row.Scan)
	if err == sql.ErrNoRows {
		return APIKey{}, false, nil
	}
	if err != nil {
		return APIKey{}, false, fmt.Errorf("cp: get api key by hash: %w", err)
	}
	return k, true, nil
}

// ListAPIKeysByOrg returns the org's keys, newest first.
func (d *DB) ListAPIKeysByOrg(ctx context.Context, orgID string) ([]APIKey, error) {
	rows, err := d.QueryContext(ctx, d.Rebind(
		`SELECT `+apiKeyColumns+` FROM api_key WHERE org_id = ? ORDER BY created_at DESC, id DESC`), orgID)
	if err != nil {
		return nil, fmt.Errorf("cp: list api keys by org: %w", err)
	}
	defer rows.Close()
	var out []APIKey
	for rows.Next() {
		k, err := scanAPIKey(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("cp: list api keys by org: %w", err)
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cp: list api keys by org: %w", err)
	}
	return out, nil
}

// RevokeAPIKey stamps revoked_at with Now() (idempotent — keeps the original
// revocation time). It errors on a missing key.
func (d *DB) RevokeAPIKey(ctx context.Context, id string) error {
	res, err := d.ExecContext(ctx, d.Rebind(
		`UPDATE api_key SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`), Now(), id)
	if err != nil {
		return fmt.Errorf("cp: revoke api key: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("cp: revoke api key: no such key %q", id)
	}
	return nil
}

// TouchAPIKeyLastUsed stamps last_used_at with Now(). It errors on a missing key.
func (d *DB) TouchAPIKeyLastUsed(ctx context.Context, id string) error {
	res, err := d.ExecContext(ctx, d.Rebind(
		`UPDATE api_key SET last_used_at = ? WHERE id = ?`), Now(), id)
	if err != nil {
		return fmt.Errorf("cp: touch api key last used: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("cp: touch api key last used: no such key %q", id)
	}
	return nil
}
