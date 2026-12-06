package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

func TestRetirementIntentSurvivesRestartAndKeepsItsFence(t *testing.T) {
	ctx := t.Context()
	at := time.Date(2026, 12, 6, 8, 0, 0, 123, time.UTC)
	const ref = "shop/prod/app"
	path := filepath.Join(t.TempDir(), "rollops.db")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	s, err := Open(path)
	must(err)
	t.Cleanup(func() { _ = s.Close() })
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO projects (id, name, created_at, updated_at) VALUES ('prj_1', 'shop', '2026-12-06T08:00:00Z', '2026-12-06T08:00:00Z');
		INSERT INTO environments (id, project_id, name, kind, revision) VALUES ('env_1', 'prj_1', 'prod', 'production', 1);
		INSERT INTO releases (id, project_id, version, fingerprint, source, created_by, created_at)
		VALUES ('rel_1', 'prj_1', '1.0.0', 'fixture-fingerprint', '{}', '{}', '2026-12-06T08:00:00Z');`)
	must(err)
	ids, clock := identity.NewSequenceGenerator(), identity.NewFixedClock(at)
	createPlan := func(kind plan.OperationKind) plan.DeploymentPlan {
		t.Helper()
		proposal := plan.DeploymentPlan{
			ProjectID: "prj_1", EnvironmentID: "env_1", ReleaseID: "rel_1", BaseRevision: 1,
			Strategy:   deployment.StrategyDirect,
			Operations: []plan.PlannedOperation{{ID: "operation", Target: "app", Kind: kind, Summary: "Change workload"}},
			Policy:     policy.Decision{Allowed: true, Risk: policy.RiskAssessment{Level: policy.RiskLow}},
		}
		if kind == plan.OperationRetire {
			proposal.Policy.Requirements = []policy.Requirement{{Type: policy.RequireApproval, Count: 1}}
		}
		p, err := plan.New(ids, clock, identity.Principal{ID: "author", Type: identity.PrincipalHuman}, time.Hour, proposal)
		must(err)
		must(s.Plans().Create(ctx, p))
		return p
	}
	initial := createPlan(plan.OperationApply)
	candidate := createPlan(plan.OperationRetire)
	competitor := createPlan(plan.OperationRetire)
	must(s.SaveRollout(ctx, rollout.Rollout{ID: string(initial.ID), TargetRef: ref, Phase: rollout.PhasePromoted, CreatedAt: at}))

	intent := deployment.RetirementIntent{
		PlanID: candidate.ID, Hash: candidate.Hash, PreviousPlanID: initial.ID, TargetRef: ref, AdmittedAt: at,
	}
	if err := s.WithinTransaction(ctx, func(ctx context.Context) error {
		added, err := s.Retirements().Admit(ctx, intent)
		if !added || err != nil {
			t.Fatalf("admit inside transaction: %v, %v", added, err)
		}
		return errors.New("abort admission")
	}); err == nil {
		t.Fatal("transaction unexpectedly succeeded")
	}
	if _, err := s.Retirements().Active(ctx, ref); !errors.Is(err, port.ErrNotFound) {
		t.Fatalf("rolled-back retirement remains active: %v", err)
	}
	stale := intent
	stale.Hash = competitor.Hash
	if added, err := s.Retirements().Admit(ctx, stale); added || err != nil {
		t.Fatalf("mismatched hash admission: %v, %v", added, err)
	}
	apply := intent
	apply.PlanID, apply.Hash = initial.ID, initial.Hash
	if added, err := s.Retirements().Admit(ctx, apply); added || err != nil {
		t.Fatalf("ordinary apply admission: %v, %v", added, err)
	}
	_, err = s.db.ExecContext(ctx, "UPDATE environments SET revision = 2 WHERE id = 'env_1'")
	must(err)
	if added, err := s.Retirements().Admit(ctx, intent); added || err != nil {
		t.Fatalf("stale environment admission: %v, %v", added, err)
	}
	_, err = s.db.ExecContext(ctx, "UPDATE environments SET revision = 1 WHERE id = 'env_1'")
	must(err)
	if added, err := s.Retirements().Admit(ctx, intent); !added || err != nil {
		t.Fatalf("initial admission: %v, %v", added, err)
	}
	if added, err := s.Retirements().Admit(ctx, intent); added || err != nil {
		t.Fatalf("duplicate admission: %v, %v", added, err)
	}
	second := intent
	second.PlanID, second.Hash = competitor.ID, competitor.Hash
	if added, err := s.Retirements().Admit(ctx, second); added || err != nil {
		t.Fatalf("competing admission: %v, %v", added, err)
	}
	must(s.Close())
	reopened, err := Open(path)
	must(err)
	t.Cleanup(func() { _ = reopened.Close() })
	eng := engine.New(reopened, nil)
	assertFenced := func() {
		t.Helper()
		cfg := &config.Config{}
		cfg.Spec.Target.Ref = ref
		if _, err := eng.Apply(ctx, engine.ApplyRequest{Config: cfg}); !errors.Is(err, engine.ErrTargetRetired) {
			t.Fatalf("ordinary apply on a fenced target returned %v", err)
		}
		must(eng.WithTargetLease(ctx, ref, func() error { return nil }))
	}
	assertFenced()
	active, err := reopened.Retirements().Active(ctx, ref)
	must(err)
	if active != intent {
		t.Fatalf("after restart got %+v, want %+v", active, intent)
	}
	second.Supersedes = intent.PlanID
	if added, err := reopened.Retirements().Admit(ctx, second); !added || err != nil {
		t.Fatalf("new review could not replace the pending intent: %v, %v", added, err)
	}
	superseding, err := reopened.Retirements().Active(ctx, ref)
	must(err)
	if superseding != second {
		t.Fatalf("wrong active review after reapproval: %+v", superseding)
	}
	historical, err := reopened.Retirements().Get(ctx, intent.PlanID)
	must(err)
	if historical != intent {
		t.Fatalf("reapproval rewrote the original receipt: %+v", historical)
	}
	repo := reopened.Retirements()
	restore := createPlanOnReopened(t, reopened, clock, ids, candidate, second.PlanID, ref)
	if ok, err := repo.Reactivate(ctx, second.PlanID, restore.ID, restore.Hash, ref); ok || err != nil {
		t.Fatalf("reactivated a pending retirement: %v, %v", ok, err)
	}
	if finished, err := reopened.Retirements().Complete(ctx, intent.PlanID, intent.Hash, at.Add(time.Minute)); finished || err != nil {
		t.Fatalf("superseded completion: %v, %v", finished, err)
	}
	if finished, err := reopened.Retirements().Complete(ctx, second.PlanID, second.Hash, at.Add(time.Minute)); !finished || err != nil {
		t.Fatalf("completion: %v, %v", finished, err)
	}
	if finished, err := reopened.Retirements().Complete(ctx, second.PlanID, second.Hash, at.Add(2*time.Minute)); finished || err != nil {
		t.Fatalf("duplicate completion: %v, %v", finished, err)
	}
	active, err = reopened.Retirements().Active(ctx, ref)
	must(err)
	if !active.CompletedAt.Equal(at.Add(time.Minute)) {
		t.Fatalf("completion released the target fence or rewrote its first result: %+v", active)
	}
	assertFenced()

	if got, err := repo.Generation(ctx, ref); err != nil || got != "" {
		t.Fatalf("generation for a never-reactivated target = %q, %v", got, err)
	}
	if ok, err := repo.Reactivate(ctx, intent.PlanID, restore.ID, restore.Hash, ref); ok || err != nil {
		t.Fatalf("reactivated a superseded retirement: %v, %v", ok, err)
	}
	if ok, err := repo.Reactivate(ctx, second.PlanID, restore.ID, initial.Hash, ref); ok || err != nil {
		t.Fatalf("reactivated with mismatched hash: %v, %v", ok, err)
	}
	if err := reopened.WithinTransaction(ctx, func(ctx context.Context) error {
		if ok, err := repo.Reactivate(ctx, second.PlanID, restore.ID, restore.Hash, ref); !ok || err != nil {
			t.Fatalf("reactivation in transaction: %v, %v", ok, err)
		}
		return errors.New("abort deployment admission")
	}); err == nil {
		t.Fatal("transaction unexpectedly succeeded")
	}
	assertFenced()
	if ok, err := repo.Reactivate(ctx, second.PlanID, restore.ID, restore.Hash, ref); !ok || err != nil {
		t.Fatalf("reactivate completed retirement: %v, %v", ok, err)
	}
	if ok, err := repo.Reactivate(ctx, second.PlanID, restore.ID, restore.Hash, ref); ok || err != nil {
		t.Fatalf("duplicate reactivation: %v, %v", ok, err)
	}
	if err := eng.CheckTargetDeployable(ctx, ref); err != nil {
		t.Fatalf("reactivated target remains fenced: %v", err)
	}
	if got, err := repo.Generation(ctx, ref); err != nil || got != second.PlanID {
		t.Fatalf("generation = %q, %v", got, err)
	}
	if historic, err := repo.Get(ctx, second.PlanID); err != nil || historic != active {
		t.Fatalf("reactivation rewrote completed retirement: %+v, %v", historic, err)
	}
}

func createPlanOnReopened(t *testing.T, s *Store, clock identity.Clock, ids identity.Generator, previous plan.DeploymentPlan,
	retirement identity.PlanID, ref string) plan.DeploymentPlan {
	t.Helper()
	ctx := t.Context()
	p, err := plan.New(ids, clock, previous.CreatedBy, time.Hour, plan.DeploymentPlan{
		ProjectID: previous.ProjectID, EnvironmentID: previous.EnvironmentID, ReleaseID: previous.ReleaseID, BaseRevision: previous.BaseRevision,
		Strategy: deployment.StrategyDirect,
		Policy:   policy.Decision{Allowed: true, Risk: policy.RiskAssessment{Level: policy.RiskLow}, Requirements: []policy.Requirement{{Type: policy.RequireApproval, Count: 1}}},
		Operations: []plan.PlannedOperation{{ID: "apply", Target: "app", Kind: plan.OperationApply, Summary: "Restore service", Diff: plan.Diff{
			Changes: []plan.Change{{Path: plan.ReactivatesRetirementPath, From: string(retirement), To: "active"}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Plans().Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRollout(ctx, rollout.Rollout{ID: string(p.ID), TargetRef: ref, Phase: rollout.PhaseDeploying, CreatedAt: clock.Now()}); err != nil {
		t.Fatal(err)
	}
	return p
}
