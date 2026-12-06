package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/rollout"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// TestApply_CrashloopAutoRollsBackToPrior proves that when the deploy's
// health gate fails and rollback.auto is set, Apply reverts to the prior good
// manifest.
func TestApply_CrashloopAutoRollsBackToPrior(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}, liveAwareDiff: true}
	e, db := newEngine(t, fake, WithIDGen(incIDs()))
	ctx := context.Background()

	// First deploy establishes a healthy prior good manifest.
	good, err := e.Apply(ctx, ApplyRequest{Config: loadCrashConfig(t, "{x: 1}"), Initiator: rollout.Identity{Kind: "human", Name: "felix"}})
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}

	// Second deploy of a NEW manifest crashes its health gate mid-step.
	fake.health = targetv1.HealthStatus{State: targetv1.HealthUnhealthy, Reason: "CrashLoopBackOff"}
	bad, err := e.Apply(ctx, ApplyRequest{Config: loadCrashConfig(t, "{x: 2}"), Initiator: rollout.Identity{Kind: "human", Name: "felix"}})
	if err == nil {
		t.Fatal("crashing deploy must return an error")
	}
	if bad == nil || bad.Phase != rollout.PhaseRolledBack {
		t.Fatalf("phase = %v, want rolled-back", bad)
	}
	// The manifest was reverted: the last thing applied is the prior good checksum.
	last := fake.applied[len(fake.applied)-1]
	if last.Checksum != good.Desired.Checksum {
		t.Fatalf("last applied = %q, want prior good %q", short(last.Checksum), short(good.Desired.Checksum))
	}
	if bad.Desired.Checksum != good.Desired.Checksum {
		t.Errorf("rolled-back desired = %q, want prior good", short(bad.Desired.Checksum))
	}
	got, _ := db.LoadRollout(ctx, bad.ID)
	if got.Phase != rollout.PhaseRolledBack {
		t.Errorf("persisted phase = %q, want rolled-back", got.Phase)
	}
}

// TestApply_CrashloopNoPriorFallsBackToMark proves the fall-through: with no
// prior good manifest, Apply is never worse than before — it marks rolled-back.
func TestApply_CrashloopNoPriorFallsBackToMark(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthUnhealthy, Reason: "boom"}}
	e, db := newEngine(t, fake)
	ctx := context.Background()

	r, err := e.Apply(ctx, ApplyRequest{Config: loadCrashConfig(t, `{x: 1}`), Initiator: rollout.Identity{Kind: "human", Name: "felix"}})
	if err == nil {
		t.Fatal("crashing first deploy must error")
	}
	if r.Phase != rollout.PhaseRolledBack {
		t.Errorf("phase = %q, want rolled-back", r.Phase)
	}
	got, _ := db.LoadRollout(ctx, r.ID)
	if got.Phase != rollout.PhaseRolledBack {
		t.Errorf("persisted phase = %q, want rolled-back", got.Phase)
	}
}

func TestManualRollback_ReportsUnreviewedDelivery(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	e, db := newEngine(t, fake)
	ctx := context.Background()
	r, err := e.Apply(ctx, ApplyRequest{Config: loadConfig(t), Initiator: rollout.Identity{Kind: "human", Name: "felix"}})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	r.DeliveryFlag = []byte(`{"flag":"checkout","environment":"prod"}`)
	if err := db.SaveRollout(ctx, *r); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Verify(ctx, r.ID); !errors.Is(err, errUnreviewedFeatureFlag) {
		t.Fatalf("historical flag verification error = %v", err)
	}
	if _, err := e.Promote(ctx, r.ID, r.Initiator, true); !errors.Is(err, errUnreviewedFeatureFlag) {
		t.Fatalf("historical flag promotion error = %v", err)
	}

	r.DeliveryFlag = nil
	r.DeliveryTraffic = []byte(`{"route":"app-route","provider":"gateway"}`)
	if err := db.SaveRollout(ctx, *r); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Verify(ctx, r.ID); !errors.Is(err, errUnreviewedTraffic) {
		t.Fatalf("historical route verification error = %v", err)
	}
	if _, err := e.Promote(ctx, r.ID, r.Initiator, true); !errors.Is(err, errUnreviewedTraffic) {
		t.Fatalf("historical route promotion error = %v", err)
	}
	r.DeliveryFlag = []byte(`{"flag":"checkout","environment":"prod"}`)
	if err := db.SaveRollout(ctx, *r); err != nil {
		t.Fatal(err)
	}

	// Manual rollback: only the prior manifest, no delivery config passed.
	out, err := e.Rollback(ctx, r.ID, rollout.Manifest{Kind: "fake", Checksum: "prior"}, false)
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if out.Phase != rollout.PhaseRolledBack {
		t.Errorf("phase = %q, want rolled-back", out.Phase)
	}
	if !strings.Contains(out.Note, "feature flag requires separate recovery") ||
		!strings.Contains(out.Note, "traffic route requires separate recovery") {
		t.Fatalf("historical delivery recovery note = %q", out.Note)
	}
}

// TestPriorManifest_SkipsCurrentReturnsPrior proves the shared prior-good
// selection RollbackLast and the auto path both rely on.
func TestPriorManifest_SkipsCurrentReturnsPrior(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	e, _ := newEngine(t, fake, WithIDGen(incIDs()))
	ctx := context.Background()

	first, _ := e.Apply(ctx, ApplyRequest{Config: loadCrashConfig(t, `{x: 1}`), Initiator: rollout.Identity{Kind: "human", Name: "felix"}})
	second, _ := e.Apply(ctx, ApplyRequest{Config: loadCrashConfig(t, `{x: 2}`), Initiator: rollout.Identity{Kind: "human", Name: "felix"}})

	prior, ok := e.PriorManifest(ctx, "demo/prod/app", second.Desired.Checksum)
	if !ok {
		t.Fatal("expected a prior manifest")
	}
	if prior.Checksum != first.Desired.Checksum {
		t.Errorf("prior = %q, want first %q", short(prior.Checksum), short(first.Desired.Checksum))
	}
	// No prior distinct from the first deploy's own checksum.
	if _, ok := e.PriorManifest(ctx, "demo/prod/app", first.Desired.Checksum); ok {
		// first and second differ, so excluding first still returns second — ok.
		_ = ok
	}
	if _, ok := e.PriorManifest(ctx, "unknown/ref", "x"); ok {
		t.Error("unknown target must have no prior")
	}
}

func loadCrashConfig(t *testing.T, spec string) *config.Config {
	t.Helper()
	yaml := `
apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata:
  name: demo
spec:
  target:
    kind: fake
    ref: demo/prod/app
    criticality: medium
    spec: ` + spec + `
  strategy:
    type: rolling
  rollback:
    auto: true
`
	c, err := config.Load([]byte(yaml))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return c
}

// TestApply_AutoRollbackRefusesABaselineThatWasNotLive is the 2026-09-19
// production incident. The target was deployed outside rollops after its last
// recorded rollout, so the recorded manifest was stale. A new rollout's health
// gate failed, and auto-rollback "restored" the stale manifest — replacing a
// working service with a month-old one. The recorded manifest is now compared
// with live before deploying; when they differ, a failure is left for a human.
func TestApply_AutoRollbackRefusesABaselineThatWasNotLive(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}, liveAwareDiff: true}
	e, db := newEngine(t, fake, WithIDGen(incIDs()))
	ctx := context.Background()
	felix := rollout.Identity{Kind: "human", Name: "felix"}

	old, err := e.Apply(ctx, ApplyRequest{Config: loadCrashConfig(t, `{v: 1}`), Initiator: felix})
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	// Out of band: something else is live now, and rollops has no record of it.
	fake.applied = append(fake.applied, rollout.Manifest{Checksum: "deployed-with-kubectl"})

	fake.health = targetv1.HealthStatus{State: targetv1.HealthUnhealthy, Reason: "Waiting for deployment rollout to finish"}
	bad, err := e.Apply(ctx, ApplyRequest{Config: loadCrashConfig(t, `{v: 3}`), Initiator: felix})
	if err == nil || !strings.Contains(err.Error(), "auto-rollback was not attempted") {
		t.Fatalf("a failed deploy over a stale baseline must say rollback was not attempted, got %v", err)
	}
	for _, m := range fake.applied[2:] {
		if m.Checksum == old.Desired.Checksum {
			t.Fatalf("the stale recorded manifest %s was re-applied", short(m.Checksum))
		}
	}
	got, _ := db.LoadRollout(ctx, bad.ID)
	if !strings.Contains(got.RollbackBlocked, "changed outside rollops") {
		t.Errorf("persisted reason = %q", got.RollbackBlocked)
	}
}

// A comparison that cannot be made is not evidence the baseline is live, so it
// blocks auto-rollback too.
func TestApply_AutoRollbackFailsClosedWhenTheBaselineCannotBeCompared(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}, liveAwareDiff: true}
	e, db := newEngine(t, fake, WithIDGen(incIDs()))
	ctx := context.Background()
	felix := rollout.Identity{Kind: "human", Name: "felix"}

	if _, err := e.Apply(ctx, ApplyRequest{Config: loadCrashConfig(t, `{v: 1}`), Initiator: felix}); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	fake.diffErr = fmt.Errorf("kubectl: connection refused")
	fake.health = targetv1.HealthStatus{State: targetv1.HealthUnhealthy, Reason: "boom"}
	bad, err := e.Apply(ctx, ApplyRequest{Config: loadCrashConfig(t, `{v: 2}`), Initiator: felix})
	if err == nil || !strings.Contains(err.Error(), "auto-rollback was not attempted") {
		t.Fatalf("got %v", err)
	}
	got, _ := db.LoadRollout(ctx, bad.ID)
	if !strings.Contains(got.RollbackBlocked, "could not be compared") {
		t.Errorf("persisted reason = %q", got.RollbackBlocked)
	}
}
