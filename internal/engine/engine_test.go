package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

const fakeYAML = `
apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata:
  name: demo
spec:
  target:
    kind: fake
    ref: demo/prod/app
    criticality: medium
    spec:
      x: 1
  strategy:
    type: rolling
`

// fakeTarget is an in-memory Target the registry hands back, so tests can
// inspect what the engine applied and steer Observe/Health.
type fakeTarget struct {
	applied []rollout.Manifest
	fp      rollout.Fingerprint
	health  targetv1.HealthStatus
	// healthErrs are returned by successive Health calls before health.
	healthErrs []error
	applyErr   error
	diffErr    error // when set, Diff returns this error (drives the drift fail-closed path)
	// liveAwareDiff makes Diff report "in sync" for the manifest that was
	// applied last — what a real target's diff says about the live state —
	// instead of the default of always reporting a difference.
	liveAwareDiff bool
	// referenced + rendered exercise rendered-manifest planning: when referenced
	// is true the engine stamps the checksum over rendered (default off, so
	// existing tests are unaffected).
	referenced bool
	rendered   []byte

	// renders and diffs count what a plan costs. the typed contract answers "what would change"
	// and "what would be sent" in one verb, so a caller that wants both is cheap
	// to write and expensive to run if it asks twice.
	renders int
	diffs   int
}

func (f *fakeTarget) Apply(_ context.Context, m rollout.Manifest) (targetv1.ApplyResult, error) {
	if f.applyErr != nil {
		return targetv1.ApplyResult{}, f.applyErr
	}
	f.applied = append(f.applied, m)
	return targetv1.ApplyResult{Changed: true}, nil
}
func (f *fakeTarget) Observe(context.Context) (rollout.Fingerprint, error) { return f.fp, nil }
func (f *fakeTarget) Health(context.Context) (targetv1.HealthStatus, error) {
	if len(f.healthErrs) > 0 {
		err := f.healthErrs[0]
		f.healthErrs = f.healthErrs[1:]
		return targetv1.HealthStatus{}, err
	}
	return f.health, nil
}
func (f *fakeTarget) Diff(_ context.Context, m rollout.Manifest) (string, error) {
	f.diffs++
	if f.diffErr != nil {
		return "", f.diffErr
	}
	if f.liveAwareDiff && len(f.applied) > 0 && f.applied[len(f.applied)-1].Checksum == m.Checksum {
		return "", nil
	}
	return "diff for " + m.Checksum, nil
}
func (f *fakeTarget) Resources(context.Context) ([]targetv1.Resource, error) {
	return []targetv1.Resource{{Kind: "Deployment", Name: "app", Status: "ready 1/1"}}, nil
}
func (f *fakeTarget) Referenced(rollout.Manifest) bool { return f.referenced }
func (f *fakeTarget) Render(context.Context, rollout.Manifest) ([]byte, error) {
	f.renders++
	return f.rendered, nil
}

func newEngine(t *testing.T, fake *fakeTarget, extra ...Option) (*Engine, *sqlite.Store) {
	t.Helper()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "e.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reg := itarget.NewRegistry()
	reg.Register("fake", testtarget.Factory("fake", func(config.Target) (testtarget.Double, error) { return fake, nil }))

	clock := time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)
	n := 0
	opts := append([]Option{
		WithClock(func() time.Time { return clock }),
		WithIDGen(func() string { n++; return "ro-test" }),
	}, extra...)
	e := New(db, reg, opts...)
	return e, db
}

func loadConfig(t *testing.T) *config.Config {
	t.Helper()
	c, err := config.Load([]byte(fakeYAML))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return c
}

func TestApply_DeploysAndPersists(t *testing.T) {
	fake := &fakeTarget{}
	e, db := newEngine(t, fake)
	ctx := context.Background()

	r, err := e.Apply(ctx, ApplyRequest{Config: loadConfig(t), Initiator: rollout.Identity{Kind: "human", Name: "felix"}})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if r.Phase != rollout.PhaseVerifying {
		t.Errorf("phase = %q, want verifying", r.Phase)
	}
	if len(fake.applied) != 1 {
		t.Fatalf("target applied %d times, want 1", len(fake.applied))
	}
	if fake.applied[0].Kind != "fake" || fake.applied[0].Checksum == "" {
		t.Errorf("applied manifest = %+v", fake.applied[0])
	}
	got, err := db.LoadRollout(ctx, r.ID)
	if err != nil {
		t.Fatalf("LoadRollout: %v", err)
	}
	if got.Phase != rollout.PhaseVerifying || got.Initiator.Name != "felix" {
		t.Errorf("persisted rollout = %+v", got)
	}
}

func TestApplyDoesNotDeployAnOriginalScheduledConfigImmediately(t *testing.T) {
	fake := &fakeTarget{}
	e, _ := newEngine(t, fake)
	cfg := loadConfig(t)
	cfg.Spec.Schedule = "2027-01-02T03:04:05Z"

	_, err := e.Apply(t.Context(), ApplyRequest{
		Config: cfg, Initiator: rollout.Identity{Kind: "human", Name: "felix"},
	})
	if err == nil || !strings.Contains(err.Error(), "rollops migrate config") || len(fake.applied) != 0 {
		t.Fatalf("apply = %v, target writes = %d, want the schedule migration diagnostic and no writes", err, len(fake.applied))
	}
}

func TestApply_PersistsStepProgress(t *testing.T) {
	fake := &fakeTarget{}
	e, db := newEngine(t, fake)
	ctx := context.Background()

	r, err := e.Apply(ctx, ApplyRequest{Config: loadConfig(t), Initiator: rollout.Identity{Kind: "human", Name: "felix"}})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	got, err := db.LoadRollout(ctx, r.ID)
	if err != nil {
		t.Fatalf("LoadRollout: %v", err)
	}
	// rolling = 4 steps (25/50/75/100); all passed, so progress is complete.
	if got.StepIndex != 4 || got.StepTotal != 4 || got.StepWeight != 100 {
		t.Errorf("step progress = %d/%d (%d%%), want 4/4 (100%%)", got.StepIndex, got.StepTotal, got.StepWeight)
	}
	recs, err := db.History(ctx, "demo/prod/app")
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	var stepNotes int
	for _, rec := range recs {
		if strings.Contains(rec.Note, "passed health gate") {
			stepNotes++
		}
	}
	if stepNotes != 4 {
		t.Errorf("step notes in history = %d, want 4", stepNotes)
	}
}

func TestApply_TargetFailure_RecordsRolledBack(t *testing.T) {
	fake := &fakeTarget{applyErr: context.DeadlineExceeded}
	e, db := newEngine(t, fake)
	ctx := context.Background()

	r, err := e.Apply(ctx, ApplyRequest{Config: loadConfig(t)})
	if err == nil {
		t.Fatal("expected apply error")
	}
	got, _ := db.LoadRollout(ctx, r.ID)
	if got.Phase != rollout.PhaseRolledBack {
		t.Errorf("phase = %q, want rolled-back", got.Phase)
	}
}

func TestApply_AgentRequiresPlan(t *testing.T) {
	fake := &fakeTarget{}
	e, _ := newEngine(t, fake)
	_, err := e.Apply(context.Background(), ApplyRequest{
		Config:    loadConfig(t),
		Initiator: rollout.Identity{Kind: "agent", Name: "nomi"},
		Planned:   false,
	})
	if err == nil {
		t.Fatal("agent apply without a plan must be rejected")
	}
	if len(fake.applied) != 0 {
		t.Fatal("target must not be touched when apply is rejected")
	}
}

func TestApply_AgentWithPlan_Deploys(t *testing.T) {
	fake := &fakeTarget{}
	e, _ := newEngine(t, fake)
	r, err := e.Apply(context.Background(), ApplyRequest{
		Config:    loadConfig(t),
		Initiator: rollout.Identity{Kind: "agent", Name: "nomi"},
		Planned:   true,
	})
	if err != nil {
		t.Fatalf("agent apply with plan: %v", err)
	}
	if r.Phase != rollout.PhaseVerifying || len(fake.applied) != 1 {
		t.Fatalf("expected deploy; phase=%q applied=%d", r.Phase, len(fake.applied))
	}
}

func TestApply_GatedHaltsAtApproval(t *testing.T) {
	fake := &fakeTarget{}
	e, db := newEngine(t, fake)
	r, err := e.Apply(context.Background(), ApplyRequest{
		Config:        loadConfig(t),
		NeedsApproval: true,
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if r.Phase != rollout.PhaseAwaitingApproval {
		t.Errorf("phase = %q, want awaiting-approval", r.Phase)
	}
	if len(fake.applied) != 0 {
		t.Error("gated rollout must not touch the target")
	}
	got, _ := db.LoadRollout(context.Background(), r.ID)
	if got.Phase != rollout.PhaseAwaitingApproval {
		t.Errorf("persisted phase = %q", got.Phase)
	}
}

func TestObserve_PersistsFingerprint(t *testing.T) {
	fake := &fakeTarget{fp: rollout.Fingerprint{Value: "fp-xyz"}}
	e, db := newEngine(t, fake)
	ctx := context.Background()

	c := loadConfig(t)
	fp, err := e.Observe(ctx, c.Spec.Target)
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if fp.Value != "fp-xyz" {
		t.Errorf("fp = %q", fp.Value)
	}
	stored, err := db.ObservedState(ctx, c.Spec.Target.Ref)
	if err != nil {
		t.Fatalf("ObservedState: %v", err)
	}
	if stored.Value != "fp-xyz" {
		t.Errorf("stored fp = %q", stored.Value)
	}
}

func TestPlan_DetectsChangeByChecksum(t *testing.T) {
	fake := &fakeTarget{} // fp.Value == "" != checksum -> changed
	e, _ := newEngine(t, fake)
	ctx := context.Background()
	c := loadConfig(t)

	p1, err := e.Plan(ctx, c)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if !p1.Changed {
		t.Error("expected Changed=true when observed differs from desired")
	}
	// Make the observed fingerprint match the desired checksum -> no change.
	fake.fp = rollout.Fingerprint{Value: p1.Desired.Checksum}
	p2, err := e.Plan(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if p2.Changed {
		t.Error("expected Changed=false when observed matches desired checksum")
	}
}

// TestApply_CapturesAnalysisConfig proves the deploy path persists the
// spec.analysis descriptor on the rollout as opaque JSON, so a later manual
// Verify/Promote can run the same metric-analysis gate as the auto path.
func TestApply_CapturesAnalysisConfig(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	e, db := newEngine(t, fake)
	ctx := context.Background()
	c, err := config.Load([]byte(analysisYAML))
	if err != nil {
		t.Fatalf("load analysis config: %v", err)
	}
	r, err := e.Apply(ctx, ApplyRequest{Config: c})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	got, err := db.LoadRollout(ctx, r.ID)
	if err != nil {
		t.Fatalf("load rollout: %v", err)
	}
	if len(got.Analysis) == 0 {
		t.Fatal("Apply should capture spec.analysis on the rollout, got none")
	}
	var a config.Analysis
	if err := json.Unmarshal(got.Analysis, &a); err != nil {
		t.Fatalf("captured analysis is not valid JSON: %v", err)
	}
	if a.Provider != "prometheus" || a.Condition != "errorRate < 0.05" {
		t.Errorf("captured analysis = %+v, want prometheus provider + errorRate condition", a)
	}
}

// TestApply_NoAnalysisLeavesEmpty proves a config without spec.analysis leaves
// the captured descriptor empty, so the len==0 guard in the manual gate holds.
func TestApply_NoAnalysisLeavesEmpty(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	e, db := newEngine(t, fake)
	ctx := context.Background()
	r, err := e.Apply(ctx, ApplyRequest{Config: loadConfig(t)})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	got, err := db.LoadRollout(ctx, r.ID)
	if err != nil {
		t.Fatalf("load rollout: %v", err)
	}
	if len(got.Analysis) != 0 {
		t.Errorf("no spec.analysis should leave Analysis empty, got %q", got.Analysis)
	}
}

func TestVerify_HealthGate(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	e, _ := newEngine(t, fake)
	ctx := context.Background()
	r, _ := e.Apply(ctx, ApplyRequest{Config: loadConfig(t)})

	rep, err := e.Verify(ctx, r.ID)
	if err != nil {
		t.Fatalf("healthy verify should not error: %v", err)
	}
	if !rep.OK {
		t.Fatalf("healthy verify should pass: %+v", rep.Gates)
	}
	fake.health = targetv1.HealthStatus{State: targetv1.HealthUnhealthy, Reason: "503"}
	// A failing gate is a RESULT, not an error: the report says not-OK.
	rep, err = e.Verify(ctx, r.ID)
	if err != nil {
		t.Fatalf("a failing gate must not be an operational error: %v", err)
	}
	if rep.OK {
		t.Fatal("unhealthy verify should report OK=false")
	}
	if !strings.Contains(rep.Reason, "health check failed") {
		t.Errorf("reason = %q, want the health failure", rep.Reason)
	}
	// The dry run must not advance (or otherwise touch) the phase.
	if rep.Rollout.Phase != rollout.PhaseVerifying {
		t.Errorf("phase = %q, want it untouched at verifying", rep.Rollout.Phase)
	}
}

// TestVerify_RunsMetricAnalysisFails proves a manual Verify runs the same
// metric-analysis gate as the auto path: a healthy target still fails Verify
// when the injected metrics provider breaches the analysis condition.
func TestVerify_RunsMetricAnalysisFails(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	// fixedMetrics(0.2) breaches "errorRate < 0.05".
	e, _ := newEngine(t, fake, WithMetricAnalysis(), WithMetricsProvider(fixedMetrics(0.2)))
	ctx := context.Background()
	c, err := config.Load([]byte(analysisYAML))
	if err != nil {
		t.Fatalf("load analysis config: %v", err)
	}
	r, err := e.Apply(ctx, ApplyRequest{Config: c})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	rep, err := e.Verify(ctx, r.ID)
	if err != nil {
		t.Fatalf("a breaching gate must not be an operational error: %v", err)
	}
	if rep.OK {
		t.Fatal("manual verify should not pass when metric analysis breaches, even with a healthy target")
	}
	if !strings.Contains(rep.Reason, "analysis") {
		t.Errorf("reason = %q, want an analysis failure", rep.Reason)
	}
}

// TestVerify_RunsMetricAnalysisPasses proves a healthy target plus a passing
// analysis clears Verify.
func TestVerify_RunsMetricAnalysisPasses(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	e, _ := newEngine(t, fake, WithMetricAnalysis(), WithMetricsProvider(fixedMetrics(0.01)))
	ctx := context.Background()
	c, _ := config.Load([]byte(analysisYAML))
	r, err := e.Apply(ctx, ApplyRequest{Config: c})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	rep, err := e.Verify(ctx, r.ID)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !rep.OK {
		t.Fatalf("healthy target + passing analysis should verify: %+v", rep.Gates)
	}
}

// TestVerify_AnalysisNoopWhenDisabled proves the manual analysis gate stays
// opt-in: with analysis disabled (no WithMetricAnalysis) a breaching provider
// is ignored and Verify remains health-only.
func TestVerify_AnalysisNoopWhenDisabled(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	e, _ := newEngine(t, fake) // analysis off by default
	ctx := context.Background()
	c, _ := config.Load([]byte(analysisYAML))
	r, err := e.Apply(ctx, ApplyRequest{Config: c})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	rep, err := e.Verify(ctx, r.ID)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !rep.OK {
		t.Fatalf("analysis disabled: verify should be health-only: %+v", rep.Gates)
	}
	if g := gateByName(t, rep, GateAnalysis); g.Status != GateSkipped {
		t.Errorf("analysis gate = %+v, want skipped when analysis is disabled", g)
	}
}

// TestVerify_AnalysisNoopWhenAbsent proves that even with analysis enabled and a
// breaching provider, a rollout with no captured analysis config verifies on
// health alone — the len(r.Analysis)==0 guard holds.
func TestVerify_AnalysisNoopWhenAbsent(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	e, _ := newEngine(t, fake, WithMetricAnalysis(), WithMetricsProvider(fixedMetrics(0.2)))
	ctx := context.Background()
	// fakeYAML carries no spec.analysis, so r.Analysis stays empty.
	r, err := e.Apply(ctx, ApplyRequest{Config: loadConfig(t)})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	rep, err := e.Verify(ctx, r.ID)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !rep.OK {
		t.Fatalf("no captured analysis: verify should be health-only: %+v", rep.Gates)
	}
	if g := gateByName(t, rep, GateAnalysis); g.Status != GateSkipped {
		t.Errorf("analysis gate = %+v, want skipped when nothing was captured", g)
	}
}

// TestPromote_RunsMetricAnalysisFails proves a direct manual Promote — which
// can be issued on a freshly-deployed rollout without a prior Verify (the phase
// is already `verifying` after Apply) — cannot skip the metric-analysis gate: a
// breaching provider fails the promote and the rollout stays in verifying.
func TestPromote_RunsMetricAnalysisFails(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	e, db := newEngine(t, fake, WithMetricAnalysis(), WithMetricsProvider(fixedMetrics(0.2)))
	ctx := context.Background()
	c, err := config.Load([]byte(analysisYAML))
	if err != nil {
		t.Fatalf("load analysis config: %v", err)
	}
	r, err := e.Apply(ctx, ApplyRequest{Config: c})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	_, err = e.Promote(ctx, r.ID, rollout.Identity{}, false)
	if err == nil {
		t.Fatal("direct promote must not bypass a breaching metric-analysis gate")
	}
	if !strings.Contains(err.Error(), "analysis") {
		t.Errorf("promote error = %q, want an analysis failure", err)
	}
	got, err := db.LoadRollout(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != rollout.PhaseVerifying {
		t.Errorf("phase = %q, want it held at verifying (not promoted)", got.Phase)
	}
}

// TestPromote_RunsMetricAnalysisPasses proves the promote gate lets a passing
// analysis through to promoted.
func TestPromote_RunsMetricAnalysisPasses(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	e, _ := newEngine(t, fake, WithMetricAnalysis(), WithMetricsProvider(fixedMetrics(0.01)))
	ctx := context.Background()
	c, _ := config.Load([]byte(analysisYAML))
	r, err := e.Apply(ctx, ApplyRequest{Config: c})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	pr, err := e.Promote(ctx, r.ID, rollout.Identity{}, false)
	if err != nil {
		t.Fatalf("passing analysis should promote: %v", err)
	}
	if pr.Phase != rollout.PhasePromoted {
		t.Errorf("phase = %q, want promoted", pr.Phase)
	}
}

func TestPromote(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	e, db := newEngine(t, fake)
	ctx := context.Background()
	r, _ := e.Apply(ctx, ApplyRequest{Config: loadConfig(t)})

	pr, err := e.Promote(ctx, r.ID, rollout.Identity{}, false)
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if pr.Phase != rollout.PhasePromoted {
		t.Errorf("phase = %q, want promoted", pr.Phase)
	}
	got, _ := db.LoadRollout(ctx, r.ID)
	if got.Phase != rollout.PhasePromoted {
		t.Errorf("persisted phase = %q", got.Phase)
	}
}

func TestRollback_ReappliesPrior(t *testing.T) {
	fake := &fakeTarget{}
	e, db := newEngine(t, fake)
	ctx := context.Background()
	r, _ := e.Apply(ctx, ApplyRequest{Config: loadConfig(t)})

	prior := rollout.Manifest{Kind: "fake", Spec: []byte(`{"x":0}`), Checksum: "prior"}
	rb, err := e.Rollback(ctx, r.ID, prior, false)
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if rb.Phase != rollout.PhaseRolledBack {
		t.Errorf("phase = %q, want rolled-back", rb.Phase)
	}
	last := fake.applied[len(fake.applied)-1]
	if last.Checksum != "prior" {
		t.Errorf("rollback re-applied %q, want prior manifest", last.Checksum)
	}
	got, _ := db.LoadRollout(ctx, r.ID)
	if got.Desired.Checksum != "prior" {
		t.Errorf("persisted desired = %q, want prior", got.Desired.Checksum)
	}
}

// A rollback outside Git leaves the target running the restored manifest
// while Git still declares the release. The watch compares live state with
// what Git declares, as the catalog's drift events do, and the report says
// what the watch found (#353: one truth): drifted until Git and the target
// agree again.
func TestDriftReport_RollbackOutsideGitIsDrift(t *testing.T) {
	fake := &fakeTarget{}
	clock := &driftClock{now: time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)}
	e, _ := newEngine(t, fake, WithClock(clock.Now))
	ctx := context.Background()
	r, _ := e.Apply(ctx, ApplyRequest{Config: loadConfig(t)})
	declared := r.Desired.Checksum

	prior := rollout.Manifest{Kind: "fake", Spec: []byte(`{"x":0}`), Checksum: "prior"}
	if _, err := e.Rollback(ctx, r.ID, prior, false); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	clock.Advance(time.Second)
	watchCheck(t, e, fake, "prior")
	items, err := e.DriftReport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || !items[0].Drifted || items[0].Observation != ObservationDrifted {
		t.Fatalf("restored manifest against the declared release must drift: %+v", items)
	}

	// Live state matches what Git declares again: in sync.
	clock.Advance(time.Second)
	watchCheck(t, e, fake, declared)
	if items, err = e.DriftReport(ctx); err != nil || len(items) != 1 || items[0].Drifted || items[0].Observation != ObservationInSync {
		t.Fatalf("matching the declared release again: %+v, %v", items, err)
	}
}

// Compile-time guard: the engine must satisfy whatever the callers expect.
var _ = func() *Engine { return New(nil, nil) }

// incIDs returns a rollout-id generator that yields a fresh id per call, so a
// test that performs multiple applies gets distinct rollout rows (the default
// test idgen returns a constant, which would overwrite the prior rollout).
func incIDs() func() string {
	n := 0
	return func() string { n++; return fmt.Sprintf("ro-%d", n) }
}

// #353: a settled target that nothing has observed yet has no fingerprint,
// and DriftReport called that drift: a one-shot deploy that passed its
// verification showed in the attention queue as drifted. Not observed is not
// drift. It is not "in sync" either: a target that stays unobserved past
// UnobservedAfter is reported as unobserved, so it cannot sit quietly.
func TestDriftReport_UnobservedIsNeitherDriftNorInSync(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	now := time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)
	e, _ := newEngine(t, fake, WithClock(func() time.Time { return now }))
	ctx := context.Background()
	r, err := e.Apply(ctx, ApplyRequest{Config: loadConfig(t)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Promote(ctx, r.ID, rollout.Identity{}, false); err != nil {
		t.Fatal(err)
	}
	report := func() DriftItem {
		t.Helper()
		items, err := e.DriftReport(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != 1 {
			t.Fatalf("DriftReport = %+v, want one target", items)
		}
		return items[0]
	}

	item := report()
	if !item.Phase.Settled() {
		t.Fatalf("phase %s: the fixture must settle for this test", item.Phase)
	}
	if item.Drifted || item.Observation != ObservationAwaited {
		t.Fatalf("just settled, never observed: drifted=%t observation=%q, want not drifted and %q", item.Drifted, item.Observation, ObservationAwaited)
	}

	now = now.Add(UnobservedAfter + time.Second)
	item = report()
	if item.Drifted || item.Observation != ObservationMissing {
		t.Fatalf("still unobserved after %s: drifted=%t observation=%q, want not drifted and %q", UnobservedAfter, item.Drifted, item.Observation, ObservationMissing)
	}

	now = now.Add(time.Second)
	watchCheck(t, e, fake, item.Desired)
	if item = report(); item.Drifted || item.Observation != ObservationInSync {
		t.Fatalf("observed and matching: drifted=%t observation=%q, want %q", item.Drifted, item.Observation, ObservationInSync)
	}

	now = now.Add(time.Second)
	watchCheck(t, e, fake, "changed-out-of-band")
	if item = report(); !item.Drifted || item.Observation != ObservationDrifted {
		t.Fatalf("observed and different: drifted=%t observation=%q, want drifted and %q", item.Drifted, item.Observation, ObservationDrifted)
	}
}
