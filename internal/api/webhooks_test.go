package api

// Phase 2 webhook ingress tests: known-vector signature verifiers, the
// handler E2E (200 + enqueue on a valid signature, 202 + no enqueue on a
// forged one), restart recovery, and the async-not-synchronous proof.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wickedev/carrier/internal/cp"
)

// hmacHex is the shared helper the tests use to compute the SAME MAC the
// verifiers do — so a passing vector proves the verifier agrees with the spec,
// not with a hand-copied constant.
func hmacHex(secret, msg []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(msg)
	return hex.EncodeToString(mac.Sum(nil))
}

// ── verifier known-vector tests ──────────────────────────────────────────────

func TestVerifyGithub(t *testing.T) {
	secret := []byte("gh-secret")
	body := []byte(`{"action":"labeled","issue":{"number":7}}`)
	header := "sha256=" + hmacHex(secret, body)

	if !verifyGithub(body, secret, header) {
		t.Fatal("valid GitHub signature rejected")
	}
	// Flip one body byte → MAC changes → reject.
	bad := append([]byte(nil), body...)
	bad[0] ^= 0xff
	if verifyGithub(bad, secret, header) {
		t.Fatal("forged GitHub body accepted")
	}
	// Missing sha256= prefix → reject.
	if verifyGithub(body, secret, hmacHex(secret, body)) {
		t.Fatal("GitHub signature without sha256= prefix accepted")
	}
	// Wrong secret → reject.
	if verifyGithub(body, []byte("other"), header) {
		t.Fatal("GitHub signature under wrong secret accepted")
	}
}

func TestVerifySentry(t *testing.T) {
	secret := []byte("sentry-client-secret")
	body := []byte(`{"data":{"issue":{"id":"abc"}}}`)
	header := hmacHex(secret, body)

	if !verifySentry(body, secret, header) {
		t.Fatal("valid Sentry signature rejected")
	}
	bad := append([]byte(nil), body...)
	bad[len(bad)-1] ^= 0xff
	if verifySentry(bad, secret, header) {
		t.Fatal("forged Sentry body accepted")
	}
	if verifySentry(body, secret, "") {
		t.Fatal("empty Sentry signature accepted")
	}
}

func TestVerifyGeneric(t *testing.T) {
	secret := []byte("carrier-secret")
	body := []byte(`{"hello":"world"}`)
	now := time.Unix(1_700_000_000, 0)

	sign := func(ts int64) string {
		tStr := fmt.Sprintf("%d", ts)
		v1 := hmacHex(secret, []byte(tStr+"."+string(body)))
		return fmt.Sprintf("t=%s,v1=%s", tStr, v1)
	}

	// Fresh timestamp accepted.
	if !verifyGeneric(body, secret, sign(now.Unix()), now) {
		t.Fatal("fresh generic signature rejected")
	}
	// Within tolerance (4 min old) accepted.
	if !verifyGeneric(body, secret, sign(now.Add(-4*time.Minute).Unix()), now) {
		t.Fatal("4-min-old generic signature rejected")
	}
	// Expired (6 min old) rejected — BEFORE MAC even matters, but MAC is valid
	// here so this proves the timestamp gate.
	if verifyGeneric(body, secret, sign(now.Add(-6*time.Minute).Unix()), now) {
		t.Fatal("expired generic signature accepted")
	}
	// Future beyond tolerance rejected.
	if verifyGeneric(body, secret, sign(now.Add(6*time.Minute).Unix()), now) {
		t.Fatal("future generic signature accepted")
	}
	// Fresh timestamp but body tampered → MAC mismatch → reject.
	tampered := append([]byte(nil), body...)
	tampered[0] ^= 0xff
	if verifyGeneric(tampered, secret, sign(now.Unix()), now) {
		t.Fatal("tampered generic body accepted")
	}
	// Malformed header → reject.
	if verifyGeneric(body, secret, "v1=deadbeef", now) {
		t.Fatal("generic header missing t= accepted")
	}
}

// ── handler harness ──────────────────────────────────────────────────────────

// seedSource inserts a webhook_source whose signing secret is encrypted with
// the API's own crypto (the same path production uses), and returns its id and
// the plaintext secret for signing test requests.
func seedSource(t *testing.T, a *API, provider string) (sourceID, secret string) {
	t.Helper()
	secret = "test-secret-for-" + provider
	enc, err := a.crypto.Encrypt(secret)
	if err != nil {
		t.Fatalf("encrypt secret: %v", err)
	}
	sourceID = newID()
	err = a.db.CreateWebhookSource(context.Background(), cp.WebhookSource{
		ID: sourceID, OrgID: "org-1", Provider: provider, SigningSecretEnc: enc,
	})
	if err != nil {
		t.Fatalf("create webhook source: %v", err)
	}
	return sourceID, secret
}

// newWebhookServer builds an API over an in-memory cp DB and mounts only the
// webhook handler. The worker is NOT started so tests can inspect the queue
// directly (draining a.webhookQueue proves what the handler enqueued).
func newWebhookServer(t *testing.T) (*API, *httptest.Server) {
	t.Helper()
	a, _ := newTestAPI(t, devConfig())
	ts := httptest.NewServer(a.WebhookHandler())
	t.Cleanup(ts.Close)
	return a, ts
}

func postWebhook(t *testing.T, ts *httptest.Server, path string, headers map[string]string, body string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post %s: %v", path, err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// ── handler E2E ──────────────────────────────────────────────────────────────

func TestHandleWebhookValidGithub(t *testing.T) {
	a, ts := newWebhookServer(t)
	sourceID, secret := seedSource(t, a, "github")
	body := `{"action":"opened","issue":{"number":42}}`
	headers := map[string]string{
		"X-GitHub-Event":      "issues",
		"X-GitHub-Delivery":   "delivery-guid-1",
		"X-Hub-Signature-256": "sha256=" + hmacHex([]byte(secret), []byte(body)),
	}

	status := postWebhook(t, ts, "/v1/webhooks/github/"+sourceID, headers, body)
	if status != http.StatusOK {
		t.Fatalf("valid webhook: status = %d, want 200", status)
	}

	// Delivery persisted with signature_ok=1 and NULL outcome.
	dls, err := a.db.ListDeliveriesBySource(context.Background(), sourceID)
	if err != nil {
		t.Fatalf("list deliveries: %v", err)
	}
	if len(dls) != 1 {
		t.Fatalf("delivery count = %d, want 1", len(dls))
	}
	dl := dls[0]
	if !dl.SignatureOK {
		t.Error("signature_ok = false, want true")
	}
	if dl.Outcome != nil {
		t.Errorf("outcome = %v, want NULL", *dl.Outcome)
	}
	if dl.EventType != "issues" {
		t.Errorf("event_type = %q, want issues", dl.EventType)
	}
	if dl.ExternalID == nil || *dl.ExternalID != "delivery-guid-1" {
		t.Errorf("external_id = %v, want delivery-guid-1", dl.ExternalID)
	}
	if dl.PayloadJSON != body {
		t.Errorf("payload_json = %q, want raw body", dl.PayloadJSON)
	}

	// The id was enqueued (worker not started → drain directly).
	select {
	case id := <-a.webhookQueue:
		if id != dl.ID {
			t.Errorf("enqueued id = %q, want %q", id, dl.ID)
		}
	default:
		t.Fatal("valid delivery was not enqueued")
	}

	// last_delivery_at stamped on the source.
	src, _, _ := a.db.GetWebhookSource(context.Background(), sourceID)
	if src.LastDeliveryAt == nil {
		t.Error("last_delivery_at not stamped")
	}
}

func TestHandleWebhookForged(t *testing.T) {
	a, ts := newWebhookServer(t)
	sourceID, _ := seedSource(t, a, "github")
	body := `{"action":"opened"}`
	headers := map[string]string{
		"X-GitHub-Event":      "issues",
		"X-GitHub-Delivery":   "forged-1",
		"X-Hub-Signature-256": "sha256=" + strings.Repeat("00", 32),
	}

	status := postWebhook(t, ts, "/v1/webhooks/github/"+sourceID, headers, body)
	if status != http.StatusAccepted {
		t.Fatalf("forged webhook: status = %d, want 202", status)
	}

	dls, err := a.db.ListDeliveriesBySource(context.Background(), sourceID)
	if err != nil {
		t.Fatalf("list deliveries: %v", err)
	}
	if len(dls) != 1 {
		t.Fatalf("delivery count = %d, want 1", len(dls))
	}
	if dls[0].SignatureOK {
		t.Error("signature_ok = true, want false for forged")
	}
	if dls[0].Outcome == nil || *dls[0].Outcome != "unsigned" {
		t.Errorf("outcome = %v, want unsigned", dls[0].Outcome)
	}

	// Nothing enqueued.
	if len(a.webhookQueue) != 0 {
		t.Errorf("forged delivery enqueued %d ids, want 0", len(a.webhookQueue))
	}
}

func TestHandleWebhookUnknownSource(t *testing.T) {
	a, ts := newWebhookServer(t)
	_ = a
	status := postWebhook(t, ts, "/v1/webhooks/github/does-not-exist", map[string]string{
		"X-Hub-Signature-256": "sha256=00",
	}, `{}`)
	if status != http.StatusNotFound {
		t.Fatalf("unknown source: status = %d, want 404", status)
	}
}

func TestHandleWebhookProviderMismatch(t *testing.T) {
	a, ts := newWebhookServer(t)
	// Source is registered as sentry; hitting the github route must 404.
	sourceID, _ := seedSource(t, a, "sentry")
	status := postWebhook(t, ts, "/v1/webhooks/github/"+sourceID, map[string]string{
		"X-Hub-Signature-256": "sha256=00",
	}, `{}`)
	if status != http.StatusNotFound {
		t.Fatalf("provider mismatch: status = %d, want 404", status)
	}
}

func TestHandleWebhookGetIsNotFoundNotPanic(t *testing.T) {
	_, ts := newWebhookServer(t)
	// A GET to a webhook path must not panic; the POST-only mux answers 405.
	resp, err := http.Get(ts.URL + "/v1/webhooks/github/whatever")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed && resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET webhook: status = %d, want 405 or 404 (a sane non-panic)", resp.StatusCode)
	}
}

// ── async proof: the handler does NOT call processDelivery synchronously ─────

func TestHandlerDoesNotProcessSynchronously(t *testing.T) {
	a, ts := newWebhookServer(t)
	// Override the seam to record calls; the worker is not started.
	called := make(chan string, 4)
	a.processDelivery = func(_ context.Context, id string) { called <- id }

	sourceID, secret := seedSource(t, a, "generic")
	body := `{"x":1}`
	tStr := fmt.Sprintf("%d", time.Now().Unix())
	headers := map[string]string{
		"X-Carrier-Delivery":  "gen-1",
		"X-Carrier-Signature": fmt.Sprintf("t=%s,v1=%s", tStr, hmacHex([]byte(secret), []byte(tStr+"."+body))),
	}
	status := postWebhook(t, ts, "/v1/webhooks/generic/"+sourceID, headers, body)
	if status != http.StatusOK {
		t.Fatalf("valid generic webhook: status = %d, want 200", status)
	}

	// The handler returned; processDelivery must NOT have run (no worker).
	select {
	case id := <-called:
		t.Fatalf("processDelivery ran synchronously in the handler for %s", id)
	default:
	}
	// But the id IS queued, ready for the worker.
	if len(a.webhookQueue) != 1 {
		t.Fatalf("queue depth = %d, want 1 (handler enqueued, worker consumes)", len(a.webhookQueue))
	}
}

// ── restart recovery ─────────────────────────────────────────────────────────

func TestRestartRecoveryReEnqueues(t *testing.T) {
	a, _ := newTestAPI(t, devConfig())
	// Seed a NULL-outcome (unprocessed) delivery, as if the router never ran.
	sourceID := newID()
	if err := a.db.CreateWebhookSource(context.Background(), cp.WebhookSource{
		ID: sourceID, OrgID: "org-1", Provider: "github", SigningSecretEnc: "x",
	}); err != nil {
		t.Fatalf("seed source: %v", err)
	}
	deliveryID := newID()
	if err := a.db.CreateDelivery(context.Background(), cp.Delivery{
		ID: deliveryID, SourceID: sourceID, Provider: "github",
		SignatureOK: true, EventType: "issues", PayloadJSON: "{}", Outcome: nil,
	}); err != nil {
		t.Fatalf("seed delivery: %v", err)
	}

	// Observe the seam instead of the stub.
	processed := make(chan string, 4)
	a.processDelivery = func(_ context.Context, id string) { processed <- id }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.StartWebhookWorker(ctx)

	select {
	case id := <-processed:
		if id != deliveryID {
			t.Fatalf("recovered id = %q, want %q", id, deliveryID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("restart recovery did not re-enqueue the unprocessed delivery")
	}
}

// A verified delivery dropped because the queue was full must still be
// processed WITHOUT a restart: the periodic sweeper re-scans the durable table
// and re-enqueues NULL-outcome rows. Regression for "accepted but never
// processed under queue pressure".
func TestSweeperReprocessesDroppedDelivery(t *testing.T) {
	a, _ := newTestAPI(t, devConfig())

	// Shrink the sweep interval for the test; restore after.
	orig := webhookSweepInterval
	webhookSweepInterval = 100 * time.Millisecond
	defer func() { webhookSweepInterval = orig }()

	sourceID := newID()
	if err := a.db.CreateWebhookSource(context.Background(), cp.WebhookSource{
		ID: sourceID, OrgID: "org-1", Provider: "github", SigningSecretEnc: "x",
	}); err != nil {
		t.Fatalf("seed source: %v", err)
	}
	// A NULL-outcome delivery that the fast path never enqueued (simulating a
	// drop under queue pressure): it exists durably but was never queued.
	deliveryID := newID()
	if err := a.db.CreateDelivery(context.Background(), cp.Delivery{
		ID: deliveryID, SourceID: sourceID, Provider: "github",
		SignatureOK: true, EventType: "issues", PayloadJSON: "{}", Outcome: nil,
	}); err != nil {
		t.Fatalf("seed delivery: %v", err)
	}

	// The fake seam records the id AND sets a terminal outcome, mirroring the
	// real router — so a processed delivery drops out of the unprocessed set and
	// is not swept again (otherwise the sweeper would re-enqueue it forever).
	processed := make(chan string, 4)
	a.processDelivery = func(ctx context.Context, id string) {
		_ = a.db.SetDeliveryOutcome(ctx, id, "no_match", nil)
		processed <- id
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.StartWebhookWorker(ctx)

	// First pass (immediate) picks it up; but even if it hadn't, a later tick
	// would. Assert it is processed within a few sweep intervals.
	select {
	case id := <-processed:
		if id != deliveryID {
			t.Fatalf("swept id = %q, want %q", id, deliveryID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sweeper never re-enqueued the dropped delivery")
	}

	// And it keeps sweeping: a SECOND unprocessed delivery inserted after the
	// worker started is also picked up on a later tick (proves it's periodic,
	// not a one-shot boot scan).
	deliveryID2 := newID()
	if err := a.db.CreateDelivery(context.Background(), cp.Delivery{
		ID: deliveryID2, SourceID: sourceID, Provider: "github",
		SignatureOK: true, EventType: "issues", PayloadJSON: "{}", Outcome: nil,
	}); err != nil {
		t.Fatalf("seed delivery 2: %v", err)
	}
	select {
	case id := <-processed:
		if id != deliveryID2 {
			t.Fatalf("second swept id = %q, want %q", id, deliveryID2)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("periodic sweeper did not pick up a delivery inserted after boot")
	}
}

func TestWorkerRespectsContextCancellation(t *testing.T) {
	a, _ := newTestAPI(t, devConfig())
	done := make(chan struct{})
	a.processDelivery = func(ctx context.Context, id string) {
		// If the worker is alive, this would fire; we assert it stops instead.
		close(done)
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.StartWebhookWorker(ctx)
	cancel()
	// Give the loop a moment to observe cancellation, then enqueue: a stopped
	// worker must not consume it.
	time.Sleep(50 * time.Millisecond)
	a.enqueueDelivery("late-id")
	select {
	case <-done:
		t.Fatal("worker consumed a delivery after context cancellation")
	case <-time.After(200 * time.Millisecond):
		// expected: nothing processed
	}
}
