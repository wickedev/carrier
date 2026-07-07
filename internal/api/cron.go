package api

// Cron trigger scheduler (plan 03 Phase 4). A single background goroutine wakes
// on a fixed tick, reloads the enabled cron automations each time
// (ListEnabledAutomations, filtered to triggerSpec.Source=="cron" with a Cron
// expression), and fires any whose next scheduled minute has arrived — creating
// a headless run through the SAME launchRun path the webhook router uses
// (createCronRun), with trigger_source=cron and no delivery.
//
// Why a fixed tick rather than a per-next-fire time.Timer: the enabled set
// changes at runtime (admin enable/disable/create), so a single timer armed to
// the global-soonest Next would have to be torn down and rearmed on every
// automation edit. A modest fixed tick keeps the scheduler stateless w.r.t. the
// automation set — it just re-reads it every tick — and the firing decision is a
// pure function of (spec, since, now), which is what the tests exercise.
//
// Dedup: cronScheduler.last maps automation id → the last fire instant we
// already dispatched. Each tick computes Next(since) where since is that last
// fire (or the automation's first-seen instant), and fires only when Next(since)
// has arrived (<= now). Advancing last to the fire instant guarantees the same
// minute never fires twice, even if two ticks land within it.
//
// First-seen arming: a newly seen automation records now as its baseline and is
// NOT fired on that first tick — otherwise a boot (or a newly created
// automation) would immediately fire every schedule whose previous minute lies
// in the past. It fires from its next matching minute onward. This also means a
// restart does not replay missed cron windows (durable webhook deliveries are
// re-processed; cron ticks are not — a missed cron minute is simply skipped).
//
// Determinism: the firing decision reads cronScheduler.now (a clock field,
// time.Now in production) and cronspec.Next takes the reference time as a
// parameter, so tests drive the whole thing with a fixed, injected clock.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/wickedev/carrier/internal/cp"
)

// cronTickInterval is how often the scheduler re-reads the enabled cron set and
// checks for due schedules. 60s matches cron's minute granularity: any schedule
// is checked at least once per minute. A package var so tests can shorten it.
var cronTickInterval = 60 * time.Second

// cronScheduler owns the per-automation last-fire bookkeeping and the injectable
// clock. Kept off the API struct so the scheduler is self-contained and a test
// can build one with a controlled clock and drive tick() directly.
type cronScheduler struct {
	a    *API
	now  func() time.Time
	last map[string]time.Time // automation id → last dispatched fire instant (or first-seen baseline)
}

func (a *API) newCronScheduler() *cronScheduler {
	return &cronScheduler{
		a:    a,
		now:  func() time.Time { return time.Now().UTC() },
		last: make(map[string]time.Time),
	}
}

// StartCronScheduler launches the cron goroutine on ctx. It exits when ctx is
// cancelled (serve() passes its base signal context, so it stops on shutdown).
// Safe to call once per API, next to StartWebhookWorker.
func (a *API) StartCronScheduler(ctx context.Context) {
	cs := a.newCronScheduler()
	fmt.Fprintln(os.Stderr, "carrier: cron scheduler started")
	go cs.loop(ctx)
}

func (cs *cronScheduler) loop(ctx context.Context) {
	t := time.NewTicker(cronTickInterval)
	defer t.Stop()
	// Prime the baseline immediately so a schedule can fire on the first real
	// tick rather than the second (arming happens inside tick on first sight).
	cs.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			cs.tick(ctx)
		}
	}
}

// tick reloads the enabled cron automations and fires the due ones. Each fire is
// wrapped in recover() so one bad automation (panicking playbook, etc.) cannot
// kill the scheduler goroutine.
func (cs *cronScheduler) tick(ctx context.Context) {
	autos, err := cs.a.db.ListEnabledAutomations(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "carrier: cron: list automations: %v\n", err)
		return
	}
	now := cs.now()
	seen := make(map[string]bool, len(autos))
	for i := range autos {
		au := autos[i]
		spec, ok := cronSpecOf(au)
		if !ok {
			continue // not a cron automation, or an unparsable cron expression
		}
		seen[au.ID] = true

		since, armed := cs.last[au.ID]
		if !armed {
			// First sight: arm at now; do not fire this tick.
			cs.last[au.ID] = now
			continue
		}
		fire, due := cronDue(spec, since, now)
		if !due {
			continue
		}
		// Advance the baseline PAST this fire before dispatching, so a repeat
		// tick in the same minute cannot re-fire it.
		cs.last[au.ID] = fire
		cs.fire(ctx, au)
	}
	// Forget automations that are no longer enabled/cron so last doesn't grow
	// unboundedly and a re-enabled automation re-arms fresh.
	for id := range cs.last {
		if !seen[id] {
			delete(cs.last, id)
		}
	}
}

// fire dispatches one cron run under a panic guard.
func (cs *cronScheduler) fire(ctx context.Context, au cp.Automation) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "carrier: cron: automation %s panicked: %v\n", au.ID, r)
		}
	}()
	runID, err := cs.a.createCronRun(ctx, au)
	if err != nil {
		fmt.Fprintf(os.Stderr, "carrier: cron: automation %s run creation: %v\n", au.ID, err)
		return
	}
	fmt.Fprintf(os.Stderr, "carrier: cron: automation %s fired run %s\n", au.ID, runID)
}

// cronDue reports whether the schedule's next fire after `since` has arrived by
// `now`, returning that fire instant. It is the pure firing decision the tests
// exercise directly: a run is due exactly when Next(since) is at or before now.
func cronDue(spec *cronSpec, since, now time.Time) (time.Time, bool) {
	fire := spec.Next(since)
	if fire.IsZero() {
		return time.Time{}, false
	}
	if fire.After(now) {
		return time.Time{}, false
	}
	return fire, true
}

// cronSpecOf returns the parsed schedule for an automation whose trigger is a
// cron trigger (Source=="cron" with a non-empty, parseable Cron expression);
// ok is false otherwise.
func cronSpecOf(au cp.Automation) (*cronSpec, bool) {
	if au.TriggerJSON == "" {
		return nil, false
	}
	var trig triggerSpec
	if err := json.Unmarshal([]byte(au.TriggerJSON), &trig); err != nil {
		return nil, false
	}
	if trig.Source != "cron" || trig.Cron == "" {
		return nil, false
	}
	spec, err := parseCron(trig.Cron)
	if err != nil {
		fmt.Fprintf(os.Stderr, "carrier: cron: automation %s bad cron %q: %v\n", au.ID, trig.Cron, err)
		return nil, false
	}
	return spec, true
}
