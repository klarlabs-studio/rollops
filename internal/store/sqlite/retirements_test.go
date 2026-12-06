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
}
