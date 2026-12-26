package grpcapi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/verification"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store/sqlite"
)

// startCanaryWithMetrics deploys a reviewed canary over steps 10, 50 and 100,
// each baking a minute, with a Prometheus check whose n-th sample (1-based)
// reads sample(n); an empty value answers 503. tick advances the clock a
// minute and runs the daemon's recovery loop once.
func startCanaryWithMetrics(t *testing.T, automatic bool, sample func(n int32) string, extra ...func(*environment.Environment, *sqlite.Store, *time.Time)) (*engine.Engine, func() rollout.Rollout, func(), *atomic.Int32, identity.DeploymentID, *time.Time, *sqlite.Store) {
	t.Helper()
	ctx := t.Context()
	now := time.Now()
	samples := &atomic.Int32{}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		value := sample(samples.Add(1))
		if value == "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"scalar","result":[1700000000,"`+value+`"]}}`)
	}))
	t.Cleanup(provider.Close)
	t.Setenv("ROLLOPS_PROMETHEUS_URL", provider.URL)

	db, target, eng := deploymentEngine(t, engine.WithClock(func() time.Time { return now }))
	target.trackAppliedFingerprint = true
	actor := rollout.Identity{Kind: "human", Name: "admin"}
	principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
	env, rel, _ := seedDeployment(t, db, principal)
	env.Targets[0].CanarySteps = []deployment.CanaryStep{
		{Weight: 10, Pause: time.Minute}, {Weight: 50, Pause: time.Minute}, {Weight: 100, Pause: time.Minute},
	}
	env.Targets[0].Prometheus = &verification.PrometheusCheck{
		Metrics: []verification.PrometheusMetric{{Name: "errors", Query: "canary_error_ratio"}}, Condition: "errors < 0.5",
	}
	for _, f := range extra {
		f(&env, db, &now)
	}
	_, err := db.Environments().Update(ctx, env)
	mustDeploy(t, err)
	next := registerNextDeploymentRelease(t, db, principal, rel)
	svc := deploy.New(eng, db)
	auth := func(config.Target) error { return nil }

	baseline, err := svc.PlanDeployment(ctx, deploy.PlanCommand{EnvironmentID: env.ID, ReleaseID: rel.ID,
		Strategy: deployment.StrategyRolling, Actor: principal, Lifetime: time.Hour}, nil)
	mustDeploy(t, err)
	_, err = svc.ApplyStoredPlan(ctx, baseline.ID, actor, auth)
	mustDeploy(t, err)
	_, err = eng.PromoteAdmitted(ctx, baseline.ID, actor, "")
	mustDeploy(t, err)
	samples.Store(0)

	canary, err := svc.PlanDeployment(ctx, deploy.PlanCommand{EnvironmentID: env.ID, ReleaseID: next.ID,
		Strategy: deployment.StrategyCanary, AutomaticRollback: automatic, Actor: principal, Lifetime: time.Hour}, nil)
	mustDeploy(t, err)
	_, err = svc.ApplyStoredPlan(ctx, canary.ID, actor, auth)
	mustDeploy(t, err)
	deploymentID, err := identity.DeploymentIDForPlan(canary.ID)
	mustDeploy(t, err)

	status := func() rollout.Rollout {
		t.Helper()
		r, err := eng.Status(ctx, string(canary.ID))
		mustDeploy(t, err)
		return r
	}
	tick := func() {
		t.Helper()
		now = now.Add(time.Minute)
		_ = eng.RecoverStoredDeployments(ctx) // a failed step records a durable failed phase
	}
	return eng, status, tick, samples, deploymentID, &now, db
}

// #399: the declared checks run at the end of every step's bake, and only a
// pass raises the weight. A version whose figures fail at 50% never reaches
// 100%, and the analysis never runs at 100%.
func TestCanaryChecksRunAtEveryStep(t *testing.T) {
	_, status, tick, samples, deploymentID, _, db := startCanaryWithMetrics(t, false, func(n int32) string {
		if n == 2 {
			return "0.9" // the second sample, taken at 50%, fails
		}
		return "0.1"
	})

	maxWeight := status().StepWeight
	for range 4 {
		tick()
		r := status()
		maxWeight = max(maxWeight, r.StepWeight)
		if r.Phase.Settled() || r.Phase == rollout.PhaseFailed {
			break
		}
	}
	r := status()
	if r.Phase != rollout.PhaseFailed {
		t.Fatalf("phase = %s, want failed at 50%%", r.Phase)
	}
	if maxWeight > 50 {
		t.Fatalf("the canary reached %d%% although its figures failed at 50%%", maxWeight)
	}
	if got := samples.Load(); got != 2 {
		t.Fatalf("the analysis ran %d times, want twice: at 10%% and at 50%%, never at 100%%", got)
	}
	failure, err := db.Events().LatestForAggregate(t.Context(), event.AggregateDeployment, string(deploymentID))
	mustDeploy(t, err)
	if failure.Type != event.DeploymentFailed || failure.Metadata[event.FailureCauseKey] != event.FailureCauseCanaryAnalysis {
		t.Fatalf("failure evidence = %+v", failure)
	}
}

// All steps passing: the weight reaches 100% only after the analysis passed
// at 50%.
func TestCanaryReachesFullWeightOnlyAfterEveryStepPassed(t *testing.T) {
	var at50 atomic.Bool
	var samplesAtFull int32
	_, status, tick, samples, _, _, _ := startCanaryWithMetrics(t, false, func(n int32) string {
		if n == 2 {
			at50.Store(true)
		}
		return "0.1"
	})
	for range 5 {
		before := samples.Load()
		tick()
		r := status()
		if r.StepWeight == 100 && samplesAtFull == 0 {
			samplesAtFull = before
			if !at50.Load() {
				t.Fatalf("the canary reached 100%% before the analysis passed at 50%% (samples %d)", before)
			}
		}
		if r.Phase == rollout.PhaseVerifying {
			break
		}
	}
	if r := status(); r.Phase != rollout.PhaseVerifying || samples.Load() != 3 {
		t.Fatalf("phase %s after %d samples, want verifying after one sample per step", r.Phase, samples.Load())
	}
}

func failures(t *testing.T, db *sqlite.Store, id identity.DeploymentID) []event.Event {
	t.Helper()
	all, err := db.Events().ForAggregate(t.Context(), event.AggregateDeployment, string(id), port.Page{})
	mustDeploy(t, err)
	var out []event.Event
	for _, e := range all {
		if e.Type == event.DeploymentFailed {
			out = append(out, e)
		}
	}
	return out
}

// #413: the checks of one step run one after another under the target
// lease, which lasts two minutes and was not renewed, so several checks at
// their bounds could outlast it. The lease is renewed before each check; if
// another owner took the target meanwhile, the tick stops before acting:
// it neither records a verdict nor runs the next check.
func TestCanaryStopsWhenTheLeaseIsLostBetweenChecks(t *testing.T) {
	var armed atomic.Bool
	var stolen atomic.Bool
	_, status, tick, samples, deploymentID, _, db := startCanaryWithMetrics(t, false, func(int32) string { return "0.1" },
		func(env *environment.Environment, db *sqlite.Store, now *time.Time) {
			probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if armed.Load() && !stolen.Load() {
					// The probe takes long enough for the lease to run out,
					// and another daemon replica takes the target.
					*now = now.Add(3 * time.Minute)
					ok, err := db.AcquireLease(r.Context(), "target:checkout/dev/app", "replica-2", 2*time.Minute, *now)
					if err != nil || !ok {
						t.Errorf("fixture: the other replica could not take the expired lease: %v %v", ok, err)
					}
					stolen.Store(true)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(probe.Close)
			t.Setenv(config.HTTPProbeEnv, `{"readiness":"`+probe.URL+`"}`)
			env.Targets[0].HTTPProbe = &verification.HTTPProbe{Endpoint: "readiness", ExpectStatus: http.StatusNoContent, Timeout: time.Second}
		})
	before := status()
	samplesBefore := samples.Load()
	armed.Store(true)
	tick() // the 10% step's bake ends: probe, then (after renewing) metrics
	if !stolen.Load() {
		t.Fatal("fixture: the probe did not run")
	}
	after := status()
	if after.StepWeight != before.StepWeight || after.Phase != before.Phase {
		t.Fatalf("the tick acted without the lease: %s at %d%% -> %s at %d%%", before.Phase, before.StepWeight, after.Phase, after.StepWeight)
	}
	if samples.Load() != samplesBefore {
		t.Fatal("the metric check ran after the lease was lost")
	}
	if n := len(failures(t, db, deploymentID)); n != 0 {
		t.Fatalf("%d failure events recorded without the lease", n)
	}
}
