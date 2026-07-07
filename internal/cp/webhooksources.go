package cp

// WebhookSource CRUD: inbound webhook endpoints (plan 03 Phase 1). A source
// binds a provider (sentry|github|generic) to an org (and optionally a single
// project) and holds the signing secret used to verify inbound deliveries. The
// secret is stored as an opaque string here — the api layer encrypts it before
// calling Create/UpdateSecret and decrypts what Get returns. This package never
// interprets it.

import (
	"context"
	"database/sql"
	"fmt"
)

// WebhookSource is one row of the webhook_source table. Nullable columns are
// pointers (nil = SQL NULL); timestamps are TEXT RFC 3339 (see Now()).
type WebhookSource struct {
	ID               string
	OrgID            string
	ProjectID        *string // nil = org-scoped (any project)
	Provider         string  // sentry | github | generic
	SigningSecretEnc string  // opaque ciphertext supplied by the api layer
	CreatedAt        string
	LastDeliveryAt   *string
}

// CreateWebhookSource inserts s. Empty CreatedAt defaults to Now(). ID, OrgID,
// and Provider are required.
func (d *DB) CreateWebhookSource(ctx context.Context, s WebhookSource) error {
	if s.ID == "" || s.OrgID == "" || s.Provider == "" {
		return fmt.Errorf("cp: create webhook source: id, org_id, and provider are required")
	}
	if s.CreatedAt == "" {
		s.CreatedAt = Now()
	}
	_, err := d.ExecContext(ctx, d.Rebind(
		`INSERT INTO webhook_source (id, org_id, project_id, provider, signing_secret_enc, created_at, last_delivery_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`),
		s.ID, s.OrgID, s.ProjectID, s.Provider, s.SigningSecretEnc, s.CreatedAt, s.LastDeliveryAt,
	)
	if err != nil {
		return fmt.Errorf("cp: create webhook source: %w", err)
	}
	return nil
}

const webhookSourceColumns = `id, org_id, project_id, provider, signing_secret_enc, created_at, last_delivery_at`

func scanWebhookSource(scan func(dest ...any) error) (WebhookSource, error) {
	var s WebhookSource
	err := scan(
		&s.ID, &s.OrgID, &s.ProjectID, &s.Provider, &s.SigningSecretEnc, &s.CreatedAt, &s.LastDeliveryAt,
	)
	return s, err
}

// GetWebhookSource returns the source by id; ok is false when it does not exist.
func (d *DB) GetWebhookSource(ctx context.Context, id string) (WebhookSource, bool, error) {
	row := d.QueryRowContext(ctx, d.Rebind(
		`SELECT `+webhookSourceColumns+` FROM webhook_source WHERE id = ?`), id)
	s, err := scanWebhookSource(row.Scan)
	if err == sql.ErrNoRows {
		return WebhookSource{}, false, nil
	}
	if err != nil {
		return WebhookSource{}, false, fmt.Errorf("cp: get webhook source: %w", err)
	}
	return s, true, nil
}

// ListWebhookSources returns the org's sources, newest first. A non-empty
// projectID additionally narrows to that project (org-scoped sources, whose
// project_id is NULL, are excluded when a project filter is given).
func (d *DB) ListWebhookSources(ctx context.Context, orgID, projectID string) ([]WebhookSource, error) {
	q := `SELECT ` + webhookSourceColumns + ` FROM webhook_source WHERE org_id = ?`
	args := []any{orgID}
	if projectID != "" {
		q += ` AND project_id = ?`
		args = append(args, projectID)
	}
	q += ` ORDER BY created_at DESC, id DESC`
	rows, err := d.QueryContext(ctx, d.Rebind(q), args...)
	if err != nil {
		return nil, fmt.Errorf("cp: list webhook sources: %w", err)
	}
	defer rows.Close()
	var out []WebhookSource
	for rows.Next() {
		s, err := scanWebhookSource(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("cp: list webhook sources: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cp: list webhook sources: %w", err)
	}
	return out, nil
}

// UpdateWebhookSecret rotates the signing secret. secretEnc is the opaque
// ciphertext supplied by the api layer. It errors on a missing source.
func (d *DB) UpdateWebhookSecret(ctx context.Context, id, secretEnc string) error {
	res, err := d.ExecContext(ctx, d.Rebind(
		`UPDATE webhook_source SET signing_secret_enc = ? WHERE id = ?`), secretEnc, id)
	if err != nil {
		return fmt.Errorf("cp: update webhook secret: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("cp: update webhook secret: no such source %q", id)
	}
	return nil
}

// TouchWebhookLastDelivery stamps last_delivery_at with Now() (or the given
// time when non-empty). It errors on a missing source.
func (d *DB) TouchWebhookLastDelivery(ctx context.Context, id, at string) error {
	if at == "" {
		at = Now()
	}
	res, err := d.ExecContext(ctx, d.Rebind(
		`UPDATE webhook_source SET last_delivery_at = ? WHERE id = ?`), at, id)
	if err != nil {
		return fmt.Errorf("cp: touch webhook last delivery: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("cp: touch webhook last delivery: no such source %q", id)
	}
	return nil
}
