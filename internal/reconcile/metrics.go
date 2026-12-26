package reconcile

import (
	"context"
	"errors"
	"slices"
	"time"

	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

// MetricsSink receives what each watcher tick did. *metrics.Metrics
// implements it; the interface keeps this package free of Prometheus.
type MetricsSink interface {
	ObserveTick(d time.Duration)
	CountReconcile(result string)
	IncDrift()
	IncOutcome(outcome string)
	SetOldestInFlight(seconds float64)
	// SetTargetFailing reports whether a watched target's last reconcile
	// failed. Targets are bounded by the watch list.
	SetTargetFailing(target string, failing bool)
	// SetImageAutomationFailing reports whether a declaration's last image
	// automation poll failed.
	SetImageAutomationFailing(declaration string, failing bool)
	// ResetFailing drops every failing series: a replica that lost the
	// reconcile lease no longer knows what fails.
	ResetFailing()
	// SetUnobservedTargets replaces the set of settled targets that nothing
	// has observed past engine.UnobservedAfter (#353).
	SetUnobservedTargets(targets []string)
}

// WithMetrics records every tick to sink. Before this option nothing ever
// recorded a metric, so /metrics returned zeros however rollops was doing.
func WithMetrics(sink MetricsSink) WatcherOption {
	return func(w *Watcher) { w.metrics = sink }
}

// recordTick counts one tick's outcomes by result: insync, drift (detected,
// not corrected), reconciled, waiting_dependency, or error. A follower's ErrNotLeader is not an
// outcome and counts as nothing.
func recordTick(sink MetricsSink, d time.Duration, outcomes []RepoOutcome) {
	if sink == nil {
		return
	}
	sink.ObserveTick(d)
	for _, o := range outcomes {
		switch {
		case errors.Is(o.Err, ErrNotLeader):
			// The leader that took over reports the targets; a value kept
			// from before would alert for ever (max by target).
			sink.ResetFailing()
		case o.Repo != "":
			sink.SetTargetFailing(o.Repo, o.Err != nil)
		}
		switch {
		case errors.Is(o.Err, ErrNotLeader):
			continue
		case o.Err != nil:
			sink.CountReconcile("error")
		case o.WaitingOn != "":
			sink.CountReconcile("waiting_dependency")
		case o.Outcome.Reconciled:
			sink.CountReconcile("reconciled")
		case o.Outcome.Drift:
			sink.CountReconcile("drift")
		default:
			sink.CountReconcile("insync")
		}
		if o.Outcome.Drift {
			sink.IncDrift()
		}
		if o.Err == nil && o.Outcome.Rollout != nil && o.Outcome.Rollout.Phase.Settled() {
			sink.IncOutcome(string(o.Outcome.Rollout.Phase))
		}
	}
}

// oldestInFlight returns how long the oldest target has been held in
// deploying or verifying, judged by each target's latest rollout. Paused and
// awaiting-approval are waits a human chose and are not counted. This is the
// 2026-09-19 wedge as a number: a target stuck mid-rollout for 31 days.
func oldestInFlight(now time.Time, rollouts []rollout.Rollout) float64 {
	latest := map[string]rollout.Rollout{}
	for _, r := range rollouts {
		if cur, ok := latest[r.TargetRef]; !ok || r.UpdatedAt.After(cur.UpdatedAt) {
			latest[r.TargetRef] = r
		}
	}
	var oldest time.Duration
	for _, r := range latest {
		if r.Phase != rollout.PhaseDeploying && r.Phase != rollout.PhaseVerifying {
			continue
		}
		if age := now.Sub(r.UpdatedAt); age > oldest {
			oldest = age
		}
	}
	return oldest.Seconds()
}

// recordInFlight updates the in-flight gauge and the unobserved targets from
// the store. A store error leaves them unchanged; /readyz reports an
// unreadable store.
func (w *Watcher) recordInFlight(ctx context.Context) {
	if w.metrics == nil || w.catalog == nil {
		return
	}
	rs, err := w.catalog.deploy.Engine.List(ctx, 0)
	if err != nil {
		return
	}
	w.metrics.SetOldestInFlight(oldestInFlight(w.now(), rs))
	if drift, err := w.catalog.deploy.Engine.DriftReport(ctx); err == nil {
		w.metrics.SetUnobservedTargets(unobservedTargets(drift))
	}
}

// unobservedTargets returns, sorted, the settled targets nothing has
// observed past engine.UnobservedAfter. Their live state is unconfirmed:
// no watch covers them, or observing them fails (#353).
func unobservedTargets(items []engine.DriftItem) []string {
	var out []string
	for _, item := range items {
		if item.Observation == engine.ObservationMissing {
			out = append(out, item.TargetRef)
		}
	}
	slices.Sort(out)
	return out
}
