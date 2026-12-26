package grpcapi

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
)

// unclearAt50 answers every metric query, but the one taken at 50% (the
// second canary sample) cannot be read: a short provider outage.
func unclearAt50(n int32) string {
	if n == 2 {
		return ""
	}
	return "0.1"
}

// unclearFrom50 cannot be read from the 50% step on: the outage lasts.
func unclearFrom50(n int32) string {
	if n >= 2 {
		return ""
	}
	return "0.1"
}

// #400: a canary paused on an unclear reading holds its weight until the
// time limit (10 minutes by default), then counts as failed, exactly once,
// with a cause that names it.
func TestUnclearCanaryFailsAtTheTimeLimit(t *testing.T) {
	_, status, tick, _, deploymentID, now, db := startCanaryWithMetrics(t, false, unclearFrom50)
	tick() // 10% passes
	tick() // 50% is unclear
	if r := status(); r.Phase != rollout.PhasePaused || r.StepWeight != 50 {
		t.Fatalf("phase %s at %d%%, want paused at 50%%", r.Phase, r.StepWeight)
	}
	for range 8 { // up to 9 minutes into the pause
		tick()
		if r := status(); r.Phase != rollout.PhasePaused {
			t.Fatalf("phase %s at %s, want still paused before the limit", r.Phase, now.Format(time.TimeOnly))
		}
	}
	tick()
	tick() // past 10 minutes
	r := status()
	if r.Phase != rollout.PhaseFailed || r.StepWeight > 50 {
		t.Fatalf("phase %s at %d%% past the limit, want failed at 50%%", r.Phase, r.StepWeight)
	}
	got := failures(t, db, deploymentID)
	if len(got) != 1 || got[0].Metadata[event.FailureCauseKey] != event.FailureCauseCanaryUnclear {
		t.Fatalf("failure events %+v, want one with cause %q", got, event.FailureCauseCanaryUnclear)
	}
	tick()
	tick()
	if n := len(failures(t, db, deploymentID)); n != 1 {
		t.Fatalf("%d failure events after more ticks, want still one", n)
	}
}

// A person's pause is not a measurement and never times out.
func TestOperatorPauseDoesNotTimeOut(t *testing.T) {
	eng, status, tick, _, _, _, _ := startCanaryWithMetrics(t, false, func(int32) string { return "0.1" })
	r := status()
	id, err := identity.ParsePlanID(r.ID)
	mustDeploy(t, err)
	_, err = eng.PauseAdmitted(t.Context(), id, rollout.Identity{Kind: "human", Name: "admin"}, "hold for the demo")
	mustDeploy(t, err)
	for range 30 {
		tick()
	}
	if r := status(); r.Phase != rollout.PhasePaused {
		t.Fatalf("an operator's pause ended in %s after 30 minutes", r.Phase)
	}
}

// A person resuming before the limit restarts the bake and clears the
// deadline, even while the readings are still unclear.
func TestResumeBeforeTheLimitClearsIt(t *testing.T) {
	eng, status, tick, _, deploymentID, _, db := startCanaryWithMetrics(t, false, func(n int32) string {
		if n >= 2 && n <= 7 { // 50% and five re-checks in the hold
			return ""
		}
		return "0.1"
	})
	tick()
	tick() // paused, unclear
	for range 5 {
		tick()
	}
	id, err := identity.ParsePlanID(status().ID)
	mustDeploy(t, err)
	_, err = eng.ResumeAdmitted(t.Context(), id, rollout.Identity{Kind: "human", Name: "admin"}, "provider back")
	mustDeploy(t, err)
	for range 10 { // past the old deadline; readings are clear again
		tick()
	}
	if r := status(); r.Phase == rollout.PhaseFailed || len(failures(t, db, deploymentID)) != 0 {
		t.Fatalf("phase %s: the old deadline still applied after the resume", r.Phase)
	}
}

// Point 2 of the review: the process dies after the expired pause is
// recorded as failed and before the automatic rollback ran. Recovery after
// the restart rolls back exactly once, however often it runs.
func TestUnclearTimeoutAfterACrashRollsBackOnce(t *testing.T) {
	eng, status, tick, _, deploymentID, _, db := startCanaryWithMetrics(t, true, unclearFrom50)
	for range 13 { // 10%, unclear at 50%, then past the limit
		tick()
	}
	if r := status(); r.Phase != rollout.PhaseFailed {
		t.Fatalf("phase %s, want failed before the crash", r.Phase)
	}
	// Restart: a fresh API over the same store and engine; nothing in memory
	// survives but what was stored.
	policy := security.DefaultRBACPolicy()
	policy.DefineRole(security.Role{Name: "canary-undo", Grants: []security.Grant{{
		Perm: security.PermRollback, Scope: security.Scope{TargetRef: "checkout/dev/app"},
	}}})
	policy.Bind("system:canary-rollback", "canary-undo")
	api := catalog.New(t.Context(), eng, db, policy)
	t.Cleanup(api.Wait)
	for range 3 {
		api.RecoverAutomaticRollbacks(t.Context())
		mustDeploy(t, eng.RecoverStoredDeployments(t.Context()))
	}
	all, err := db.Events().ForAggregate(t.Context(), event.AggregateDeployment, string(deploymentID), port.Page{})
	mustDeploy(t, err)
	completed := 0
	for _, e := range all {
		if e.Type == event.RollbackCompleted {
			completed++
		}
	}
	if r := status(); r.Phase != rollout.PhaseRolledBack || completed != 1 {
		t.Fatalf("phase %s with %d completed rollbacks, want rolled back exactly once", r.Phase, completed)
	}
}

// The pause says when it will count as failed, so nobody has to know the
// rule to see it coming.
func TestUnclearPauseSaysWhenItFails(t *testing.T) {
	_, status, tick, _, _, now, _ := startCanaryWithMetrics(t, false, unclearAt50)
	tick()
	tick()
	r := status()
	want := now.Add(engine.UnclearTimeout).UTC().Format(time.RFC3339)
	if r.Phase != rollout.PhasePaused || !strings.Contains(r.Note, "counts as failed at "+want) {
		t.Fatalf("paused note %q, want it to name %s", r.Note, want)
	}
}

// Without a daemon nothing expires the pause on its own (INV-008). A late
// resume must not carry on past the limit as if it had not passed: it
// records the failure, once, and says so.
func TestLateResumeWithoutADaemonFailsTheExpiredPause(t *testing.T) {
	eng, status, tick, _, deploymentID, now, db := startCanaryWithMetrics(t, false, unclearAt50)
	tick()
	tick()                                              // paused, unclear at 50%
	*now = now.Add(engine.UnclearTimeout + time.Minute) // no recovery loop runs meanwhile
	id, err := identity.ParsePlanID(status().ID)
	mustDeploy(t, err)
	_, err = eng.ResumeAdmitted(t.Context(), id, rollout.Identity{Kind: "human", Name: "admin"}, "back from lunch")
	if !errors.Is(err, engine.ErrDeploymentState) {
		t.Fatalf("late resume error = %v, want ErrDeploymentState", err)
	}
	if r := status(); r.Phase != rollout.PhaseFailed {
		t.Fatalf("phase %s after a late resume, want failed", r.Phase)
	}
	_, _ = eng.ResumeAdmitted(t.Context(), id, rollout.Identity{Kind: "human", Name: "admin"}, "again")
	if n := len(failures(t, db, deploymentID)); n != 1 {
		t.Fatalf("%d failure events, want one", n)
	}
}

// The limit can be set on the binding; the reviewed plan states it, and the
// canary keeps the value it was admitted with.
func TestTheBindingSetsTheUnclearLimit(t *testing.T) {
	_, status, tick, _, deploymentID, now, db := startCanaryWithMetrics(t, false, unclearFrom50,
		func(env *environment.Environment, _ *sqlite.Store, _ *time.Time) {
			env.Targets[0].CanaryInconclusiveTimeout = 20 * time.Minute
		})
	tick()
	tick() // paused, unclear at 50%
	want := now.Add(20 * time.Minute).UTC().Format(time.RFC3339)
	if r := status(); !strings.Contains(r.Note, "counts as failed at "+want) {
		t.Fatalf("paused note %q, want it to name %s", r.Note, want)
	}
	for range 15 {
		tick()
	}
	if r := status(); r.Phase != rollout.PhasePaused {
		t.Fatalf("phase %s 15 minutes into a 20-minute limit, want paused", r.Phase)
	}
	for range 6 {
		tick()
	}
	if r := status(); r.Phase != rollout.PhaseFailed || len(failures(t, db, deploymentID)) != 1 {
		t.Fatalf("phase %s past the 20-minute limit, want failed once", r.Phase)
	}
}

// A plan states the limit it was reviewed with, so a reader sees it and a
// change of the binding afterwards makes the plan stale.
func TestThePlanStatesASetUnclearLimit(t *testing.T) {
	_, status, _, _, _, _, db := startCanaryWithMetrics(t, false, unclearAt50,
		func(env *environment.Environment, _ *sqlite.Store, _ *time.Time) {
			env.Targets[0].CanaryInconclusiveTimeout = 45 * time.Minute
		})
	id, err := identity.ParsePlanID(status().ID)
	mustDeploy(t, err)
	p, err := db.Plans().Get(t.Context(), id)
	mustDeploy(t, err)
	for _, c := range p.Operations[0].Diff.Changes {
		if c.Path == "strategy.canary.inconclusiveTimeout" && c.To == "45m0s" {
			return
		}
	}
	t.Fatalf("plan changes %+v do not state the 45m limit", p.Operations[0].Diff.Changes)
}

// Status shows why a paused canary holds and until when, so nobody needs a
// gauge or the rule to see the deadline coming (ADR-0011 item 2).
func TestDeploymentStatusShowsTheCanaryHold(t *testing.T) {
	policy := security.DefaultRBACPolicy()
	admin := catalog.WithCaller(t.Context(), rollout.Identity{Kind: "human", Name: "admin"})
	hold := func(eng *engine.Engine, db *sqlite.Store, id identity.DeploymentID) *pb.CanaryHold {
		t.Helper()
		api := catalog.New(t.Context(), eng, db, policy)
		t.Cleanup(api.Wait)
		d, err := api.GetDeployment(admin, &pb.GetDeploymentRequest{Id: string(id)})
		mustDeploy(t, err)
		return d.GetCanaryHold()
	}

	t.Run("unclear", func(t *testing.T) {
		eng, _, tick, _, id, now, db := startCanaryWithMetrics(t, false, unclearAt50)
		tick()
		tick()
		h := hold(eng, db, id)
		if !h.GetUnclear() || !h.GetFailsAt().AsTime().Equal(now.Add(engine.UnclearTimeout)) || !strings.Contains(h.GetSummary(), "fails at") {
			t.Fatalf("hold = %v, want unclear, failing at %s", h, now.Add(engine.UnclearTimeout))
		}
	})
	t.Run("a person's pause", func(t *testing.T) {
		eng, status, _, _, id, _, db := startCanaryWithMetrics(t, false, func(int32) string { return "0.1" })
		planID, err := identity.ParsePlanID(status().ID)
		mustDeploy(t, err)
		_, err = eng.PauseAdmitted(t.Context(), planID, rollout.Identity{Kind: "human", Name: "admin"}, "demo")
		mustDeploy(t, err)
		h := hold(eng, db, id)
		if h == nil || h.GetUnclear() || h.GetFailsAt() != nil || h.GetSummary() != "paused by a person; no time limit" {
			t.Fatalf("hold = %v, want a person's pause without a limit", h)
		}
	})
	t.Run("paused before 1.5", func(t *testing.T) {
		eng, status, tick, _, id, _, db := startCanaryWithMetrics(t, false, unclearAt50)
		tick()
		tick()
		// What v1.4.0 stored: the same pause without its start.
		r := status()
		var snap map[string]any
		mustDeploy(t, json.Unmarshal(r.StepperSnap, &snap))
		delete(snap, "unclear_since")
		r.StepperSnap, _ = json.Marshal(snap)
		r.Note = "canary metrics are inconclusive"
		mustDeploy(t, db.SaveRollout(t.Context(), r))
		h := hold(eng, db, id)
		if !h.GetUnclear() || h.GetFailsAt() != nil || h.GetSummary() != "paused before 1.5, no time limit" {
			t.Fatalf("hold = %v, want an unclear pause from before 1.5 without a limit", h)
		}
	})
	t.Run("not paused", func(t *testing.T) {
		eng, _, _, _, id, _, db := startCanaryWithMetrics(t, false, func(int32) string { return "0.1" })
		if h := hold(eng, db, id); h != nil {
			t.Fatalf("hold = %v on a running canary", h)
		}
	})
}

// While a canary holds on an unclear reading, the daemon measures again at
// the step's interval. A short outage that clears resumes the SAME step with
// a fresh bake; it never skips to the next weight and is not rolled back.
func TestUnclearBlipThenPassResumesTheSameStep(t *testing.T) {
	_, status, tick, _, deploymentID, _, db := startCanaryWithMetrics(t, false, unclearAt50)
	tick() // 10% passes
	tick() // 50% unclear: hold
	if r := status(); r.Phase != rollout.PhasePaused || r.StepWeight != 50 {
		t.Fatalf("phase %s at %d%%, want paused at 50%%", r.Phase, r.StepWeight)
	}
	tick() // re-check passes
	if r := status(); r.Phase != rollout.PhaseDeploying || r.StepWeight != 50 {
		t.Fatalf("after a passing re-check: %s at %d%%, want deploying at 50%% with a fresh bake", r.Phase, r.StepWeight)
	}
	tick() // the fresh bake ends and passes: 100%
	if r := status(); r.StepWeight != 100 {
		t.Fatalf("after the fresh bake: %s at %d%%, want 100%%", r.Phase, r.StepWeight)
	}
	for range 3 {
		tick()
	}
	if r := status(); r.Phase == rollout.PhaseFailed || r.Phase == rollout.PhaseRolledBack || len(failures(t, db, deploymentID)) != 0 {
		t.Fatalf("a short outage failed a healthy canary: %s", r.Phase)
	}
}

// A failing re-check in the hold takes the failure path at once, without
// waiting for the limit.
func TestFailingRecheckInTheHoldFailsAtOnce(t *testing.T) {
	_, status, tick, _, deploymentID, _, db := startCanaryWithMetrics(t, false, func(n int32) string {
		switch n {
		case 2:
			return ""
		case 3:
			return "0.9" // errors above the reviewed 0.5
		}
		return "0.1"
	})
	tick()
	tick()
	tick()
	r := status()
	got := failures(t, db, deploymentID)
	if r.Phase != rollout.PhaseFailed || r.StepWeight > 50 || len(got) != 1 ||
		got[0].Metadata[event.FailureCauseKey] != event.FailureCauseCanaryAnalysis {
		t.Fatalf("phase %s at %d%%, failures %+v: want failed at once with cause %q", r.Phase, r.StepWeight, got, event.FailureCauseCanaryAnalysis)
	}
}

// Unclear, then a pass that does not survive the fresh bake, then unclear
// again: the deadline still counts from the first unclear reading, so
// flapping cannot extend it.
func TestFlappingKeepsTheFirstDeadline(t *testing.T) {
	_, status, tick, _, deploymentID, now, db := startCanaryWithMetrics(t, false, func(n int32) string {
		if n == 1 || n == 3 {
			return "0.1"
		}
		return ""
	})
	tick()
	tick() // first unclear reading
	first := *now
	tick() // re-check passes: same step, fresh bake
	if r := status(); r.Phase != rollout.PhaseDeploying || r.StepWeight != 50 {
		t.Fatalf("after the pass: %s at %d%%, want deploying at 50%%", r.Phase, r.StepWeight)
	}
	tick() // the bake ends unclear: hold again
	want := first.Add(engine.UnclearTimeout).UTC().Format(time.RFC3339)
	if r := status(); r.Phase != rollout.PhasePaused || !strings.Contains(r.Note, "counts as failed at "+want) {
		t.Fatalf("second hold: %s, note %q; want the deadline %s from the first reading", r.Phase, r.Note, want)
	}
	for now.Before(first.Add(engine.UnclearTimeout - time.Minute)) {
		tick()
	}
	if r := status(); r.Phase != rollout.PhasePaused {
		t.Fatalf("phase %s a minute before the first deadline, want paused", r.Phase)
	}
	tick()
	if r := status(); r.Phase != rollout.PhaseFailed || len(failures(t, db, deploymentID)) != 1 {
		t.Fatalf("phase %s at the first deadline, want failed once", r.Phase)
	}
}
