package api

// Inbound webhook ingress (plan 03 Phase 2). The core contract is: read the
// RAW body first, verify the provider signature over those exact bytes BEFORE
// parsing anything, persist a durable delivery row, respond within the
// provider's deadline (GitHub 10s / Sentry 1s), and hand the delivery id to an
// async worker. No run work happens on the request path.
//
// URL scheme: POST /v1/webhooks/{provider}/{sourceId}. Each connected
// webhook_source gets its own endpoint URL (matching the Integrations-tab
// mockup where "each connected source gets its own endpoint URL"). {provider}
// is validated against the stored source's provider; {sourceId} is the lookup
// key that resolves the per-source signing secret. This is simpler and more
// explicit than provider+org resolution: the secret to verify against is
// unambiguous from the path alone, and a single provider can have many sources.
//
// These routes carry NO cookie/bearer auth middleware — the signature IS the
// authentication (same precedent as the OAuth callback in api.go, mounted
// without RequireAuth). See cmd/carrier/main.go for the mount, which places
// /v1/webhooks/ ahead of the /v1/ machine API (the more specific Go 1.22
// pattern wins regardless of order).

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/wickedev/carrier/internal/cp"
)

// maxWebhookBody caps the raw body we read (and store) per delivery. Generous
// for issue/alert payloads; guards against unbounded memory on a bad actor.
const maxWebhookBody = 5 << 20 // 5 MiB

// genericTolerance is the ± window for the generic provider's timestamped
// signature (Stripe-style replay protection).
const genericTolerance = 5 * time.Minute

// ── provider signature verifiers (crypto/hmac + crypto/sha256 only; NO
//    third-party) ────────────────────────────────────────────────────────────

// verifyGithub checks GitHub's `X-Hub-Signature-256: sha256=<hex>` header,
// where the hex is HMAC-SHA256(secret, raw body). Constant-time compare via
// hmac.Equal (never ==).
func verifyGithub(body, secret []byte, header string) bool {
	const prefix = "sha256="
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	want, err := hex.DecodeString(strings.TrimPrefix(header, prefix))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), want)
}

// verifySentry checks Sentry's `Sentry-Hook-Signature` header, which is the
// bare hex of HMAC-SHA256(clientSecret, raw body). (See the plan's risk note:
// Sentry's JS sample re-serializes the body; carrier verifies the raw bytes,
// to be confirmed against a live delivery.)
func verifySentry(body, secret []byte, header string) bool {
	if header == "" {
		return false
	}
	want, err := hex.DecodeString(header)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), want)
}

// verifyGeneric checks carrier's own `X-Carrier-Signature: t=<unix>,v1=<hex>`
// header, where the hex is HMAC-SHA256(secret, `t + "." + body`). The timestamp
// is checked against `now` (±genericTolerance) BEFORE the constant-time MAC
// compare, binding the timestamp into the MAC to prevent replay.
func verifyGeneric(body, secret []byte, header string, now time.Time) bool {
	var tStr, v1 string
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "t":
			tStr = strings.TrimSpace(v)
		case "v1":
			v1 = strings.TrimSpace(v)
		}
	}
	if tStr == "" || v1 == "" {
		return false
	}
	ts, err := strconv.ParseInt(tStr, 10, 64)
	if err != nil {
		return false
	}
	// Reject stale/future timestamps before touching the MAC.
	if d := now.Sub(time.Unix(ts, 0)); d > genericTolerance || d < -genericTolerance {
		return false
	}
	want, err := hex.DecodeString(v1)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(tStr))
	mac.Write([]byte("."))
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), want)
}

// webhookMeta is the small set of fields extracted from headers per provider:
// event_type (human label) + external_id (dedup key) + the signature header
// value to verify. Only headers are read here — the raw body is kept intact in
// payload_json and is never parsed before verification.
type webhookMeta struct {
	eventType  string
	externalID string
	signature  string
}

func extractMeta(provider string, r *http.Request) webhookMeta {
	switch provider {
	case "github":
		return webhookMeta{
			eventType:  r.Header.Get("X-GitHub-Event"),
			externalID: r.Header.Get("X-GitHub-Delivery"),
			signature:  r.Header.Get("X-Hub-Signature-256"),
		}
	case "sentry":
		return webhookMeta{
			eventType:  r.Header.Get("Sentry-Hook-Resource"),
			externalID: r.Header.Get("Request-ID"),
			signature:  r.Header.Get("Sentry-Hook-Signature"),
		}
	default: // generic
		return webhookMeta{
			eventType:  r.Header.Get("X-Carrier-Event"),
			externalID: r.Header.Get("X-Carrier-Delivery"),
			signature:  r.Header.Get("X-Carrier-Signature"),
		}
	}
}

func verify(provider string, body, secret []byte, meta webhookMeta) bool {
	switch provider {
	case "github":
		return verifyGithub(body, secret, meta.signature)
	case "sentry":
		return verifySentry(body, secret, meta.signature)
	default: // generic
		return verifyGeneric(body, secret, meta.signature, time.Now())
	}
}

// ── handler ────────────────────────────────────────────────────────────────

// handleWebhook returns the ingress handler for one provider. The provider is
// bound at registration (WebhookHandler) and validated against the resolved
// source. Ordering is load-bearing: io.ReadAll BEFORE any parse, verify BEFORE
// trust, persist BEFORE respond, enqueue AFTER persist, respond FAST.
func (a *API) handleWebhook(provider string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		sourceID := r.PathValue("sourceId")

		// Read the raw body FIRST — this is the exact byte sequence every
		// verifier signs. Nothing is parsed before verification.
		body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody))
		if err != nil {
			writeError(w, http.StatusBadRequest, "read_body")
			return
		}

		src, ok, err := a.db.GetWebhookSource(ctx, sourceID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "source_lookup")
			return
		}
		if !ok || src.Provider != provider {
			// Unknown or provider-mismatched source: 404, no detail leaked.
			writeError(w, http.StatusNotFound, "unknown_source")
			return
		}
		secret, err := a.crypto.Decrypt(src.SigningSecretEnc)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "secret_decrypt")
			return
		}

		meta := extractMeta(provider, r)
		var externalID *string
		if meta.externalID != "" {
			externalID = &meta.externalID
		}

		if !verify(provider, body, []byte(secret), meta) {
			// Signature failed: record the attempt (terminal "unsigned"
			// outcome so the worker never re-processes it), log, and 202 —
			// accepted-but-ignored. Do NOT enqueue.
			unsigned := "unsigned"
			dl := cp.Delivery{
				ID: newID(), SourceID: sourceID, Provider: provider,
				SignatureOK: false, EventType: meta.eventType, ExternalID: externalID,
				PayloadJSON: string(body), Outcome: &unsigned,
			}
			if err := a.db.CreateDelivery(ctx, dl); err != nil {
				fmt.Fprintf(os.Stderr, "carrier: webhook: record unsigned delivery for source %s: %v\n", sourceID, err)
			}
			fmt.Fprintf(os.Stderr, "carrier: webhook: UNSIGNED %s delivery for source %s (event=%q) — ignored\n", provider, sourceID, meta.eventType)
			w.WriteHeader(http.StatusAccepted)
			return
		}

		// Verified: persist with a NULL outcome (the async router owns
		// classification), stamp the source, enqueue, and 200 immediately.
		id := newID()
		dl := cp.Delivery{
			ID: id, SourceID: sourceID, Provider: provider,
			SignatureOK: true, EventType: meta.eventType, ExternalID: externalID,
			PayloadJSON: string(body), Outcome: nil,
		}
		if err := a.db.CreateDelivery(ctx, dl); err != nil {
			writeError(w, http.StatusInternalServerError, "record_delivery")
			return
		}
		if err := a.db.TouchWebhookLastDelivery(ctx, sourceID, ""); err != nil {
			fmt.Fprintf(os.Stderr, "carrier: webhook: touch last_delivery for source %s: %v\n", sourceID, err)
		}
		a.enqueueDelivery(id)
		w.WriteHeader(http.StatusOK)
	}
}

// WebhookHandler returns the /v1/webhooks/* mux. It carries NO auth middleware
// — signatures authenticate. Only POST is registered; a GET (or any other
// method) to a webhook path yields 405 from the mux rather than a panic.
func (a *API) WebhookHandler() http.Handler {
	mux := http.NewServeMux()
	for _, provider := range []string{"github", "sentry", "generic"} {
		mux.HandleFunc("POST /v1/webhooks/"+provider+"/{sourceId}", a.handleWebhook(provider))
	}
	return mux
}

// ── async queue + worker (Phase 2 plumbing; Phase 3 fills processDelivery) ───

// webhookSweepInterval is how often the sweeper re-scans the durable delivery
// table for NULL-outcome rows the fast-path queue never processed. A package
// var so tests can shorten it.
var webhookSweepInterval = 30 * time.Second

// enqueueDelivery hands a persisted delivery id to the worker without blocking
// the request path. If the buffer is full the id is dropped and logged — the
// delivery row is already durably persisted with a NULL outcome, so the sweeper
// (ListUnprocessedDeliveries) re-enqueues it on its next pass. The DB, not the
// in-memory queue, is the source of truth: a verified delivery is never lost,
// only delayed under sustained queue pressure.
func (a *API) enqueueDelivery(id string) {
	select {
	case a.webhookQueue <- id:
	default:
		fmt.Fprintf(os.Stderr, "carrier: webhook queue full, dropping delivery %s (sweeper will re-enqueue)\n", id)
	}
}

// StartWebhookWorker launches the async delivery worker and the durable-delivery
// sweeper. Both goroutines exit when ctx is cancelled (serve() passes its base
// signal context, so they stop on shutdown). Safe to call once per API.
func (a *API) StartWebhookWorker(ctx context.Context) {
	fmt.Fprintln(os.Stderr, "carrier: webhook delivery worker started")
	go a.webhookWorkerLoop(ctx)
	go a.sweepUnprocessedDeliveries(ctx)
}

func (a *API) webhookWorkerLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-a.webhookQueue:
			a.processDelivery(ctx, id)
		}
	}
}

// sweepUnprocessedDeliveries re-enqueues deliveries the fast-path queue never
// processed (outcome IS NULL) — both those dropped when the buffer was full and
// those left over from a crash before classification. It runs once immediately
// (restart recovery) and then every webhookSweepInterval so a drop under queue
// pressure is retried WITHOUT waiting for a restart. Re-enqueuing an id that is
// already queued or in flight is harmless: the single worker drains serially and
// routeDelivery early-returns once an outcome exists.
func (a *API) sweepUnprocessedDeliveries(ctx context.Context) {
	a.sweepOnce(ctx)
	t := time.NewTicker(webhookSweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.sweepOnce(ctx)
		}
	}
}

func (a *API) sweepOnce(ctx context.Context) {
	dls, err := a.db.ListUnprocessedDeliveries(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "carrier: webhook: sweep scan failed: %v\n", err)
		return
	}
	for _, dl := range dls {
		select {
		case <-ctx.Done():
			return
		default:
		}
		a.enqueueDelivery(dl.ID)
	}
	if len(dls) > 0 {
		fmt.Fprintf(os.Stderr, "carrier: webhook: sweeper re-enqueued %d unprocessed deliveries\n", len(dls))
	}
}

// The Phase 3 router that fills this seam lives in automations.go
// (routeDelivery): verified delivery → source scope → automation match → dedup →
// headless run, ending by calling SetDeliveryOutcome. It is held as an
// overridable struct field (a.processDelivery, defaulted in api.go New) so tests
// can count invocations / inject a fake. The signature the seam keeps:
//
//	func (a *API) processDelivery(ctx context.Context, id string)
