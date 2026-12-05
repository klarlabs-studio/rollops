package reconcile

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
	pt "go.klarlabs.de/rollops/pkg/target"
)

func setupWithStore(t *testing.T, fake *fakeTarget) (*Reconciler, *sqlite.Store, *config.Config) {
	t.Helper()
	db, err := sqlite.Open(t.TempDir() + "/r.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reg := itarget.NewRegistry()
	reg.Register("fake", testtarget.Factory("fake", func(config.Target) (testtarget.Double, error) { return fake, nil }))
	clock := time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)
	eng := engine.New(db, reg, engine.WithClock(func() time.Time { return clock }), engine.WithIDGen(func() string { return "ro-next" }))
	c, err := config.Load([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	return New(eng, audit.New(&bytes.Buffer{})), db, c
}

// A rollout whose post-deploy gate failed with auto-rollback off (or
// blocked) is left in verifying. When the live checksum already matches,
// the plan reports no change and nothing ran the gate again, so the row
// stayed verifying for good and every dependsOn dependent was skipped.
func TestReconcile_StuckVerifyingIsVerifiedAgain(t *testing.T) {
	fake := &fakeTarget{}
	r, db, c := setupWithStore(t, fake)
	ctx := context.Background()
	plan, err := r.eng.Plan(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	fake.fp = pt.Fingerprint{Value: plan.Desired.Checksum} // live matches Git
	if err := db.SaveRollout(ctx, rollout.Rollout{
		ID: "ro-stuck", TargetRef: c.Spec.Target.Ref, Phase: rollout.PhaseVerifying,
		Strategy: rollout.StrategyRolling, Desired: plan.Desired,
		CreatedAt: time.Date(2026, 6, 8, 11, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 6, 8, 11, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, c, actor); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got, _ := db.LoadRollout(ctx, "ro-stuck")
	if got.Phase != rollout.PhasePromoted {
		t.Fatalf("phase = %q; the gate must run again and promote a now-healthy target", got.Phase)
	}
}

// The in-flight check is documented as running before the plan, but Plan
// ran first, so any plan error (an Observe that cannot reach the target)
// also stopped an in-flight rollout from being stepped.
func TestReconcile_InFlightRolloutIsSteppedWhenThePlanFails(t *testing.T) {
	fake := &fakeTarget{observeErr: errors.New("kubernetes: read live checksum: connection refused")}
	r, db, c := setupWithStore(t, fake)
	ctx := context.Background()
	if err := db.SaveRollout(ctx, rollout.Rollout{
		ID: "ro-inflight", TargetRef: c.Spec.Target.Ref, Phase: rollout.PhaseDeploying,
		Strategy:  rollout.StrategyRolling,
		CreatedAt: time.Date(2026, 6, 8, 11, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 6, 8, 11, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = r.Reconcile(ctx, c, actor)
	got, _ := db.LoadRollout(ctx, "ro-inflight")
	if got.Phase == rollout.PhaseDeploying {
		t.Fatal("the in-flight rollout was not stepped because the plan failed")
	}
}

func TestReconcile_LeavesAdmittedDeploymentToStoredWorkflow(t *testing.T) {
	for _, phase := range []rollout.Phase{rollout.PhaseDeploying, rollout.PhaseVerifying, rollout.PhasePromoted, rollout.PhaseFailed, rollout.PhaseRolledBack} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := t.Context()
			fake := &fakeTarget{}
			r, db, c := setupWithStore(t, fake)
			p, err := r.eng.Plan(ctx, c)
			if err != nil {
				t.Fatal(err)
			}
			fake.fp = pt.Fingerprint{Value: p.Desired.Checksum}
			if phase == rollout.PhasePromoted || phase == rollout.PhaseFailed || phase == rollout.PhaseRolledBack {
				fake.fp.Value = "catalog-managed-live-state"
			}
			id, err := identity.NewPlanID(identity.NewSequenceGenerator())
			if err != nil {
				t.Fatal(err)
			}
			at := time.Date(2026, 6, 8, 11, 0, 0, 0, time.UTC)
			if err := db.SaveRollout(ctx, rollout.Rollout{
				ID: string(id), TargetRef: c.Spec.Target.Ref, Phase: phase,
				Strategy: rollout.StrategyCanary, Desired: p.Desired, CreatedAt: at, UpdatedAt: at,
			}); err != nil {
				t.Fatal(err)
			}
			outcome, err := r.Reconcile(ctx, c, actor)
			if err != nil || outcome.Reconciled || len(fake.applied) != 0 {
				t.Fatalf("config reconcile touched the admitted deployment: %+v, %v", outcome, err)
			}
			if phase == rollout.PhasePromoted {
				_, err := r.eng.Apply(ctx, engine.ApplyRequest{Config: c, Initiator: actor})
				if !errors.Is(err, engine.ErrCatalogManagedTarget) || len(fake.applied) != 0 {
					t.Fatalf("direct config apply changed the catalog-managed target: %v", err)
				}
				old := rollout.Rollout{ID: "ro-old-approval", TargetRef: c.Spec.Target.Ref,
					Phase: rollout.PhaseAwaitingApproval, Strategy: rollout.StrategyRolling, Desired: p.Desired}
				if err := db.SaveRollout(ctx, old); err != nil {
					t.Fatal(err)
				}
				if _, err := r.eng.Approve(ctx, old.ID, actor); !errors.Is(err, engine.ErrCatalogManagedTarget) {
					t.Fatalf("approval of a pre-cutover rollout returned %v", err)
				}
				old.Phase = rollout.PhaseVerifying
				if err := db.SaveRollout(ctx, old); err != nil {
					t.Fatal(err)
				}
				if _, err := r.eng.Promote(ctx, old.ID, actor, true); !errors.Is(err, engine.ErrCatalogManagedTarget) {
					t.Fatalf("forced promotion of a pre-cutover rollout returned %v", err)
				}
				if _, err := r.eng.Rollback(ctx, old.ID, p.Desired, true); !errors.Is(err, engine.ErrCatalogManagedTarget) {
					t.Fatalf("forced rollback of a pre-cutover rollout returned %v", err)
				}
				if len(fake.applied) != 0 {
					t.Fatal("a pre-cutover rollout wrote to a catalog-managed target")
				}
			}
			got, err := db.LoadRollout(ctx, string(id))
			if err != nil || got.Phase != phase {
				t.Fatalf("admitted deployment phase = %s, error = %v; want %s", got.Phase, err, phase)
			}
		})
	}
}
