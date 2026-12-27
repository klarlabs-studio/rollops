package reconcile

import (
	"context"
	"errors"
	"testing"
	"time"
)

// flipLease grants the reconcile lease while held is true.
type flipLease struct{ held bool }

func (l *flipLease) AcquireLease(context.Context, string, string, time.Duration, time.Time) (bool, error) {
	return l.held, nil
}
func (l *flipLease) ReleaseLease(context.Context, string, string) error { return nil }
func (l *flipLease) RenewLease(context.Context, string, string, time.Duration, time.Time) (bool, error) {
	return l.held, nil
}

// With more than one replica, a leader whose target failed and that then lost
// the lease kept rollops_target_failing=1 for ever: not-leader comes as one
// outcome without a target, and `max by (target)` alerted although the new
// leader reconciled fine. Losing the lease resets both failing gauges and
// forgets every streak, so a regained lease does not report a duration from
// before.
func TestLosingTheLeaseForgetsWhatFailed(t *testing.T) {
	sink := newFakeSink()
	lease := &flipLease{held: true}
	w, err := NewWatcher(t.Context(), nil, t.TempDir(), nil, WithMetrics(sink), WithLeaderElection(lease, "rollopsd-0", time.Minute))
	mustWatch(t, err)
	clock := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	w.failures.now = func() time.Time { return clock }
	w.imageReports.failures.now = func() time.Time { return clock }

	denied := errors.New("image automation could not list registry tags: DENIED: denied")
	sink.failing["shop"] = true
	sink.imageFailing["shop/.rollops/v1/api.json"] = true
	w.failures.noteError("shop", denied)
	w.imageReports.failures.noteError("shop/.rollops/v1/api.json", denied)

	lease.held = false
	outcomes := w.Tick(t.Context())
	recordTick(sink, time.Second, outcomes)
	if sink.resets == 0 {
		t.Fatal("losing the lease did not reset the failing gauges")
	}
	if len(sink.failing) != 0 || len(sink.imageFailing) != 0 {
		t.Fatalf("after losing the lease failing = %v, image = %v; want both empty", sink.failing, sink.imageFailing)
	}

	clock = clock.Add(3 * time.Hour)
	for name, f := range map[string]*failStreak{"reconcile": w.failures, "image automation": w.imageReports.failures} {
		for key := range map[string]bool{"shop": true, "shop/.rollops/v1/api.json": true} {
			if d := f.failingFor(key); d != 0 {
				t.Errorf("%s streak for %s still counts %s from before the lease was lost", name, key, d)
			}
		}
	}
}

// An outcome without a target (a lease the store could not grant) names no
// series: a gauge labelled target="" would alert on nothing nameable.
func TestRecordTick_AnOutcomeWithoutATargetSetsNoGauge(t *testing.T) {
	sink := newFakeSink()
	recordTick(sink, time.Second, []RepoOutcome{{Err: errors.New("watch: acquire leader lease: database is locked")}})
	if _, ok := sink.failing[""]; ok {
		t.Fatal(`recordTick set rollops_target_failing{target=""}`)
	}
}
