package engine

import (
	"context"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// driftClock is a movable clock for the drift report tests.
type driftClock struct{ now time.Time }

func (c *driftClock) Now() time.Time          { return c.now }
func (c *driftClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

// settledTarget deploys and promotes the fixture target. The plan observes the
// target first, as a real deploy does, so the store holds the fingerprint from
// before the rollout; the promotion happens a minute later.
func settledTarget(t *testing.T, extra ...Option) (*Engine, *sqlite.Store, *fakeTarget, *driftClock, rollout.Rollout) {
	t.Helper()
	clock := &driftClock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}, fp: rollout.Fingerprint{Value: "previous-release"}}
	e, db := newEngine(t, fake, append([]Option{WithClock(clock.Now)}, extra...)...)
	ctx := context.Background()
	r, err := e.Apply(ctx, ApplyRequest{Config: loadConfig(t)})
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	promoted, err := e.Promote(ctx, r.ID, rollout.Identity{}, false)
	if err != nil {
		t.Fatal(err)
	}
	return e, db, fake, clock, promoted
}

// watchCheck runs the watch's marker-only drift check with the live
// fingerprint set to fp.
func watchCheck(t *testing.T, e *Engine, fake *fakeTarget, fp string) ReleaseDrift {
	t.Helper()
	fake.fp = rollout.Fingerprint{Value: fp}
	got, err := e.ObserveReleaseDrift(context.Background(), loadConfig(t), nil, true)
	if err != nil || got.RecordErr != nil {
		t.Fatalf("watch check: %v, record: %v", err, got.RecordErr)
	}
	return got
}

func onlyItem(t *testing.T, e *Engine) DriftItem {
	t.Helper()
	items, err := e.DriftReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("DriftReport = %+v, want one target", items)
	}
	return items[0]
}

// The watch checked the target before the rollout settled (it still ran
// release A, so the check found drift against the declared B). Comparing
// that called the second release drifted, the false alarm of #353 one
// release later. A check that started before the rollout settled says
// nothing about it and counts as none.
func TestDriftReport_ACheckFromBeforeTheRolloutCountsAsNone(t *testing.T) {
	clock := &driftClock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	e, _ := newEngine(t, fake, WithClock(clock.Now))
	ctx := context.Background()
	r, err := e.Apply(ctx, ApplyRequest{Config: loadConfig(t)})
	if err != nil {
		t.Fatal(err)
	}
	if check := watchCheck(t, e, fake, "release-a"); !check.Drifted {
		t.Fatal("fixture: the check before the rollout settled must find drift")
	}
	clock.Advance(time.Minute)
	promoted, err := e.Promote(ctx, r.ID, rollout.Identity{}, false)
	if err != nil {
		t.Fatal(err)
	}
	item := onlyItem(t, e)
	if !item.SettledAt.Equal(promoted.UpdatedAt) || !item.ObservedAt.IsZero() {
		t.Fatalf("settledAt=%s observedAt=%s, want the promotion and no counted check", item.SettledAt, item.ObservedAt)
	}
	if item.Drifted || item.Observation != ObservationAwaited {
		t.Fatalf("check from before the rollout, just settled: drifted=%t observation=%q, want not drifted and %q", item.Drifted, item.Observation, ObservationAwaited)
	}
	clock.Advance(UnobservedAfter + time.Second)
	if item = onlyItem(t, e); item.Drifted || item.Observation != ObservationMissing {
		t.Fatalf("still no check since the rollout: drifted=%t observation=%q, want not drifted and %q", item.Drifted, item.Observation, ObservationMissing)
	}
}

// Observing has failed for days; the last fingerprint still matches. That is
// not "in sync" without its age: an in-sync observation older than the window
// is reported as unobserved, and the report carries when it was made.
func TestDriftReport_AnOldInSyncObservationIsUnobserved(t *testing.T) {
	e, _, fake, clock, _ := settledTarget(t)
	clock.Advance(time.Minute)
	observedAt := clock.now
	watchCheck(t, e, fake, onlyItem(t, e).Desired)
	item := onlyItem(t, e)
	if item.Observation != ObservationInSync || !item.ObservedAt.Equal(observedAt) {
		t.Fatalf("fresh matching observation: observation=%q observedAt=%s, want %q at %s", item.Observation, item.ObservedAt, ObservationInSync, observedAt)
	}
	clock.Advance(3 * 24 * time.Hour)
	item = onlyItem(t, e)
	if item.Drifted || item.Observation != ObservationMissing || !item.ObservedAt.Equal(observedAt) {
		t.Fatalf("matching observation three days old: drifted=%t observation=%q observedAt=%s, want unobserved, still saying %s",
			item.Drifted, item.Observation, item.ObservedAt, observedAt)
	}
}

// A later save of a settled rollout (a checkpoint, a note) moves UpdatedAt.
// The time it settled is when it entered its phase, from the history, so the
// window does not restart.
func TestDriftReport_SettledAtIsWhenThePhaseWasEntered(t *testing.T) {
	e, db, _, clock, promoted := settledTarget(t)
	settled := promoted.UpdatedAt
	clock.Advance(UnobservedAfter + time.Minute)
	later := promoted
	later.UpdatedAt = clock.now.Add(-time.Second)
	if err := db.SaveRollout(context.Background(), later); err != nil {
		t.Fatal(err)
	}
	item := onlyItem(t, e)
	if !item.SettledAt.Equal(settled) || item.Observation != ObservationMissing {
		t.Fatalf("after a later save: settledAt=%s observation=%q, want %s and %q", item.SettledAt, item.Observation, settled, ObservationMissing)
	}
}

// A target taken down by a completed workload retirement has nothing left to
// observe. It must not stay in the report, or alert, for ever.
func TestDriftReport_LeavesOutRetiredTargets(t *testing.T) {
	e, db, _, clock, promoted := settledTarget(t)
	clock.Advance(UnobservedAfter + time.Minute)
	e.store = retiringStore{Store: db, retired: map[string]bool{promoted.TargetRef: true}, now: clock.now}
	items, err := e.DriftReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("DriftReport = %+v, want the retired target left out", items)
	}
}

// The window follows the watch's poll interval: with polls further apart
// than UnobservedAfter, every target would read unobserved between polls.
func TestDriftReport_WindowFollowsTheOption(t *testing.T) {
	e, _, _, clock, _ := settledTarget(t, WithObservationWindow(time.Hour))
	clock.Advance(UnobservedAfter + time.Minute)
	if item := onlyItem(t, e); item.Observation != ObservationAwaited {
		t.Fatalf("within a one-hour window: observation=%q, want %q", item.Observation, ObservationAwaited)
	}
	clock.Advance(time.Hour)
	if item := onlyItem(t, e); item.Observation != ObservationMissing {
		t.Fatalf("past a one-hour window: observation=%q, want %q", item.Observation, ObservationMissing)
	}
}

// retiringStore reports a completed retirement fence for some targets.
type retiringStore struct {
	*sqlite.Store
	retired map[string]bool
	now     time.Time
}

func (s retiringStore) Retirements() port.RetirementRepository {
	return fenceRepo{RetirementRepository: s.Store.Retirements(), retired: s.retired, now: s.now}
}

type fenceRepo struct {
	port.RetirementRepository
	retired map[string]bool
	now     time.Time
}

func (r fenceRepo) Active(_ context.Context, targetRef string) (deployment.RetirementIntent, error) {
	if !r.retired[targetRef] {
		return deployment.RetirementIntent{}, port.ErrNotFound
	}
	return deployment.RetirementIntent{TargetRef: targetRef, AdmittedAt: r.now, CompletedAt: r.now}, nil
}
