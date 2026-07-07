package cp

// Delivery CRUD: the durable inbound webhook log (plan 03 Phase 1). Every
// verified-or-rejected inbound request is recorded as one delivery row before
// any run is created, so carrier owns re-processing (neither GitHub nor Sentry
// guarantees retries). outcome is NULL until the async router classifies the
// delivery (run:<id> | dedup_drop | filter_drop | unsigned | no_match).

import (
	"context"
	"fmt"
)

// Delivery is one row of the delivery table. signature_ok is stored as INTEGER
// 0/1; external_id/outcome/automation_id are nullable; received_at is TEXT
// RFC 3339 (see Now()).
type Delivery struct {
	ID           string
	SourceID     string
	Provider     string
	ReceivedAt   string
	SignatureOK  bool
	EventType    string
	ExternalID   *string // dedup key: X-GitHub-Delivery, Sentry Request-ID, …
	PayloadJSON  string
	Outcome      *string // nil until the router classifies it
	AutomationID *string
}

// CreateDelivery inserts dl. Empty ReceivedAt defaults to Now(). ID, SourceID,
// and Provider are required.
func (d *DB) CreateDelivery(ctx context.Context, dl Delivery) error {
	if dl.ID == "" || dl.SourceID == "" || dl.Provider == "" {
		return fmt.Errorf("cp: create delivery: id, source_id, and provider are required")
	}
	if dl.ReceivedAt == "" {
		dl.ReceivedAt = Now()
	}
	_, err := d.ExecContext(ctx, d.Rebind(
		`INSERT INTO delivery (id, source_id, provider, received_at, signature_ok, event_type, external_id, payload_json, outcome, automation_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		dl.ID, dl.SourceID, dl.Provider, dl.ReceivedAt, boolToInt(dl.SignatureOK),
		dl.EventType, dl.ExternalID, dl.PayloadJSON, dl.Outcome, dl.AutomationID,
	)
	if err != nil {
		return fmt.Errorf("cp: create delivery: %w", err)
	}
	return nil
}

const deliveryColumns = `id, source_id, provider, received_at, signature_ok, event_type, external_id, payload_json, outcome, automation_id`

func scanDelivery(scan func(dest ...any) error) (Delivery, error) {
	var dl Delivery
	var sigOK int64
	err := scan(
		&dl.ID, &dl.SourceID, &dl.Provider, &dl.ReceivedAt, &sigOK,
		&dl.EventType, &dl.ExternalID, &dl.PayloadJSON, &dl.Outcome, &dl.AutomationID,
	)
	dl.SignatureOK = sigOK != 0
	return dl, err
}

func (d *DB) queryDeliveries(ctx context.Context, q string, args ...any) ([]Delivery, error) {
	rows, err := d.QueryContext(ctx, d.Rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		dl, err := scanDelivery(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, dl)
	}
	return out, rows.Err()
}

// SetDeliveryOutcome records the router's classification (and optionally the
// automation that matched). It errors on a missing delivery.
func (d *DB) SetDeliveryOutcome(ctx context.Context, id, outcome string, automationID *string) error {
	res, err := d.ExecContext(ctx, d.Rebind(
		`UPDATE delivery SET outcome = ?, automation_id = ? WHERE id = ?`),
		outcome, automationID, id,
	)
	if err != nil {
		return fmt.Errorf("cp: set delivery outcome: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("cp: set delivery outcome: no such delivery %q", id)
	}
	return nil
}

// RecentDeliveriesByExternalID returns deliveries for sourceID whose
// external_id equals externalID and whose received_at is >= since (RFC 3339),
// newest first. Used for dedup: a non-empty result means a matching delivery
// arrived within the window.
func (d *DB) RecentDeliveriesByExternalID(ctx context.Context, sourceID, externalID, since string) ([]Delivery, error) {
	out, err := d.queryDeliveries(ctx,
		`SELECT `+deliveryColumns+` FROM delivery
		 WHERE source_id = ? AND external_id = ? AND received_at >= ?
		 ORDER BY received_at DESC, id DESC`,
		sourceID, externalID, since,
	)
	if err != nil {
		return nil, fmt.Errorf("cp: recent deliveries by external id: %w", err)
	}
	return out, nil
}

// ListDeliveriesBySource returns the source's deliveries, newest first (served
// by the (source_id, received_at) index).
func (d *DB) ListDeliveriesBySource(ctx context.Context, sourceID string) ([]Delivery, error) {
	out, err := d.queryDeliveries(ctx,
		`SELECT `+deliveryColumns+` FROM delivery WHERE source_id = ? ORDER BY received_at DESC, id DESC`,
		sourceID,
	)
	if err != nil {
		return nil, fmt.Errorf("cp: list deliveries by source: %w", err)
	}
	return out, nil
}

// ListUnprocessedDeliveries returns deliveries with a NULL outcome, oldest
// first, for restart recovery (re-queue what the router never classified).
func (d *DB) ListUnprocessedDeliveries(ctx context.Context) ([]Delivery, error) {
	out, err := d.queryDeliveries(ctx,
		`SELECT `+deliveryColumns+` FROM delivery WHERE outcome IS NULL ORDER BY received_at ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("cp: list unprocessed deliveries: %w", err)
	}
	return out, nil
}
