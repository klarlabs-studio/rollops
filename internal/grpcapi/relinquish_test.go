package grpcapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"runtime"
	"slices"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/governance"
	"go.klarlabs.de/rollops/internal/rollout"
)

// #417: a person ends RollOps' responsibility for a target without deleting
// what runs there. Relinquishing is reviewed and approved like a retirement,
// but it writes nothing to the target.

type relinquishFixture struct {
	svc      deploy.DeploymentService
	target   *recordingDeploymentTarget
	eng      *engine.Engine
	ref      string
	active   identity.DeploymentID
	cmd      deploy.PlanCommand
	author   identity.Principal
	reviewer identity.Principal
}

// promotedTarget leaves one promoted deployment on the seeded target.
func promotedTarget(t *testing.T, opts ...engine.Option) *relinquishFixture {
	t.Helper()
	db, target, eng := deploymentEngine(t, opts...)
	ctx := t.Context()
	f := &relinquishFixture{target: target, eng: eng,
		author:   identity.Principal{ID: "release-operator", Type: identity.PrincipalHuman},
		reviewer: identity.Principal{ID: "second-pair-of-eyes", Type: identity.PrincipalHuman}}
	env, rel, _ := seedDeployment(t, db, f.author)
	f.ref, f.svc = "checkout/dev/app", deploy.New(eng, db)
	f.cmd = deploy.PlanCommand{EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyRolling, Actor: f.author, Lifetime: time.Hour}
	actor := rollout.Identity{Kind: string(f.author.Type), Name: f.author.ID}
	baseline, err := f.svc.PlanDeployment(ctx, f.cmd, nil)
	mustDeploy(t, err)
	_, err = f.svc.ApplyStoredPlan(ctx, baseline.ID, actor, allowAnyTarget)
	mustDeploy(t, err)
	_, err = eng.PromoteAdmitted(ctx, baseline.ID, actor, "")
	mustDeploy(t, err)
	f.active, err = identity.DeploymentIDForPlan(baseline.ID)
	mustDeploy(t, err)
	return f
}

func (f *relinquishFixture) plan(t *testing.T, by identity.Principal) plan.DeploymentPlan {
	t.Helper()
	p, err := f.svc.PlanRelinquishment(t.Context(), deploy.RetirementCommand{DeploymentID: f.active, Actor: by, Lifetime: time.Hour}, allowAnyTarget)
	mustDeploy(t, err)
	return p
}

func (f *relinquishFixture) approve(t *testing.T, p plan.DeploymentPlan, by identity.Principal) error {
	t.Helper()
	_, err := f.svc.RecordApproval(t.Context(), deploy.ApprovalCommand{PlanID: p.ID, Hash: p.Hash, Decision: policy.ApprovalGranted, Actor: by}, allowAnyTarget)
	return err
}

func (f *relinquishFixture) execute(t *testing.T, p plan.DeploymentPlan, by identity.Principal) (deployment.RetirementIntent, error) {
	t.Helper()
	return f.svc.ExecuteRelinquishment(t.Context(), deploy.RetirementAdmission{PlanID: p.ID, Hash: p.Hash, Actor: by}, allowAnyTarget)
}

func TestRelinquishingEndsManagementAndLeavesTheTargetAlone(t *testing.T) {
	f := promotedTarget(t)
	ctx := t.Context()
	writes := len(f.target.applied)
	p := f.plan(t, f.author)
	if len(p.Operations) != 1 || p.Operations[0].Kind != plan.OperationRelinquish {
		t.Fatalf("relinquishment plan operations = %+v", p.Operations)
	}
	if _, err := f.execute(t, p, f.author); !errors.Is(err, deploy.ErrPolicyRefused) {
		t.Fatalf("an unapproved relinquishment = %v, want refused", err)
	}
	mustDeploy(t, f.approve(t, p, f.reviewer))
	receipt, err := f.execute(t, p, f.author)
	mustDeploy(t, err)
	if receipt.CompletedAt.IsZero() || receipt.PlanID != p.ID || receipt.TargetRef != f.ref {
		t.Fatalf("receipt = %+v, want completed at once for %s", receipt, f.ref)
	}
	if len(f.target.applied) != writes {
		t.Fatalf("relinquishing wrote the target %d times", len(f.target.applied)-writes)
	}

	// The target is fenced: no deployment, and drift leaves it out.
	next, err := f.svc.PlanDeployment(ctx, f.cmd, nil)
	if err == nil {
		_, err = f.svc.ApplyStoredPlan(ctx, next.ID, rollout.Identity{Kind: "human", Name: f.author.ID}, allowAnyTarget)
	}
	if !errors.Is(err, engine.ErrTargetRetired) {
		t.Fatalf("a deployment onto a relinquished target = %v, want the fence", err)
	}
	drift, err := f.eng.DriftReport(ctx)
	mustDeploy(t, err)
	if slices.ContainsFunc(drift, func(d engine.DriftItem) bool { return d.TargetRef == f.ref }) {
		t.Fatal("a relinquished target is still reported by drift")
	}

	// Executing again changes nothing and returns the same receipt.
	again, err := f.execute(t, p, f.author)
	if err != nil || !again.CompletedAt.Equal(receipt.CompletedAt) {
		t.Fatalf("a second execute = %+v (%v), want the first receipt", again, err)
	}
}

func TestRelinquishmentAndRetirementPlansAreNotInterchangeable(t *testing.T) {
	f := promotedTarget(t)
	p := f.plan(t, f.author)
	mustDeploy(t, f.approve(t, p, f.reviewer))
	if _, err := f.svc.ExecuteRetirement(t.Context(), deploy.RetirementAdmission{PlanID: p.ID, Hash: p.Hash, Actor: f.author}, allowAnyTarget); !errors.Is(err, deploy.ErrUnsupportedPlan) {
		t.Fatalf("executing a relinquishment as a retirement = %v, want refused", err)
	}
	if len(f.target.applied) != 1 {
		t.Fatalf("the refused retirement touched the target")
	}
}

// An agent may propose ending management, but cannot end it on its own: the
// plan needs a person's approval, and an agent cannot give one.
func TestAnAgentCannotRelinquishATargetOnItsOwn(t *testing.T) {
	f := promotedTarget(t)
	agent := identity.Principal{ID: "release-agent", Type: identity.PrincipalAgent}
	p := f.plan(t, agent)
	if _, err := f.execute(t, p, agent); !errors.Is(err, deploy.ErrPolicyRefused) {
		t.Fatalf("an agent's unapproved relinquishment = %v, want refused", err)
	}
	if err := f.approve(t, p, identity.Principal{ID: "other-agent", Type: identity.PrincipalAgent}); !errors.Is(err, deploy.ErrPolicyRefused) {
		t.Fatalf("an agent's approval = %v, want refused", err)
	}
	if _, err := f.execute(t, p, agent); !errors.Is(err, deploy.ErrPolicyRefused) {
		t.Fatalf("after an agent's attempted approval = %v, want refused", err)
	}
	mustDeploy(t, f.approve(t, p, f.reviewer))
	if _, err := f.execute(t, p, agent); err != nil {
		t.Fatalf("an agent executing a plan a person approved = %v", err)
	}
}

// Relinquishing waits for a settled target: nothing in flight.
func TestRelinquishingWaitsForASettledTarget(t *testing.T) {
	f := promotedTarget(t)
	p := f.plan(t, f.author)
	mustDeploy(t, f.approve(t, p, f.reviewer))
	next, err := f.svc.PlanDeployment(t.Context(), f.cmd, nil)
	mustDeploy(t, err)
	f.target.afterApply = func() {
		_, err := f.execute(t, p, f.author)
		if !errors.Is(err, engine.ErrTargetBusy) && !errors.Is(err, plan.ErrPlanStale) {
			t.Errorf("relinquishing during a deployment = %v, want busy or stale", err)
		}
	}
	_, _ = f.svc.ApplyStoredPlan(t.Context(), next.ID, rollout.Identity{Kind: "human", Name: f.author.ID}, allowAnyTarget)
	f.target.afterApply = nil
	if _, err := f.execute(t, p, f.author); !errors.Is(err, plan.ErrPlanStale) {
		t.Fatalf("relinquishing a deployment that is no longer the active one = %v, want stale", err)
	}
}

// The policy sees which ending is asked for: a governance decision point
// can allow relinquishing where it forbids deletion, and the reverse.
type governOperations map[string]bool

func (g governOperations) Evaluate(_ context.Context, req governance.Request) (governance.Decision, error) {
	allowed, named := g[req.Action]
	return governance.Decision{Allowed: !named || allowed, Reason: "operation " + req.Action}, nil
}

func TestThePolicyTellsRelinquishingFromRetiring(t *testing.T) {
	for _, tt := range []struct {
		name    string
		policy  governOperations
		refused bool
	}{
		{name: "deletion forbidden, relinquishing allowed", policy: governOperations{"retire": false, "relinquish": true}},
		{name: "relinquishing forbidden", policy: governOperations{"retire": true, "relinquish": false}, refused: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := promotedTarget(t, engine.WithGovernance(tt.policy))
			p := f.plan(t, f.author)
			mustDeploy(t, f.approve(t, p, f.reviewer))
			_, err := f.execute(t, p, f.author)
			if refused := errors.Is(err, engine.ErrGovernanceDenied); refused != tt.refused || (!tt.refused && err != nil) {
				t.Fatalf("execute = %v, want refused=%v", err, tt.refused)
			}
		})
	}
}

// Relinquishing must not leave a database hook running without an owner:
// while one may still run on the target, nothing is recorded. Today the
// interrupted deployment is the target's latest and not promoted, and its
// apply moved the environment's revision, so the plan is refused as stale
// before the hook check (#423's, which execution also runs) is reached.
func TestRelinquishingWaitsForADatabaseHookThatMayStillRun(t *testing.T) {
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(10*time.Minute), false)
	author := identity.Principal{ID: h.actor.Name, Type: identity.PrincipalHuman}
	reviewer := identity.Principal{ID: "second-pair-of-eyes", Type: identity.PrincipalHuman}
	h.applied(t)
	running := make(chan struct{})
	h.hook = func(context.Context) error {
		close(running)
		runtime.Goexit() // the process stops in the middle of the hook
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.promoteAs(context.WithoutCancel(t.Context()), "engine-a", "")
	}()
	<-running
	<-done
	h.freeLease(t, "engine-a")

	active, err := identity.DeploymentIDForPlan(h.plan.ID)
	mustDeploy(t, err)
	svc := deploy.New(h.engine("engine-b"), h.db)
	p, err := svc.PlanRelinquishment(t.Context(), deploy.RetirementCommand{DeploymentID: active, Actor: author, Lifetime: time.Hour}, allowAnyTarget)
	if err == nil {
		if _, err = svc.RecordApproval(t.Context(), deploy.ApprovalCommand{PlanID: p.ID, Hash: p.Hash, Decision: policy.ApprovalGranted, Actor: reviewer}, allowAnyTarget); err == nil {
			_, err = svc.ExecuteRelinquishment(t.Context(), deploy.RetirementAdmission{PlanID: p.ID, Hash: p.Hash, Actor: author}, allowAnyTarget)
		}
	}
	if err == nil {
		t.Fatal("relinquished a target while its post-promote hook may still run")
	}
	if !errors.Is(err, engine.ErrTargetBusy) && !errors.Is(err, plan.ErrPlanStale) {
		t.Fatalf("relinquishing during a hook = %v, want busy or stale", err)
	}
	if _, err := h.db.Retirements().Active(t.Context(), hookTarget); !errors.Is(err, port.ErrNotFound) {
		t.Fatalf("a fence was recorded while the hook may still run: %v", err)
	}
}

// Taking a relinquished target back: its new owner may have changed it. The
// reactivation plan's diff starts from the live object, so the approver sees
// what RollOps would take over, and it needs its own approval.
func TestTakingARelinquishedTargetBackStartsFromItsLiveState(t *testing.T) {
	f := promotedTarget(t)
	p := f.plan(t, f.author)
	mustDeploy(t, f.approve(t, p, f.reviewer))
	_, err := f.execute(t, p, f.author)
	mustDeploy(t, err)

	f.target.fingerprint = "changed by its new owner"
	cmd := f.cmd
	cmd.ReactivatesRetirement = p.ID
	back, err := f.svc.PlanDeployment(t.Context(), cmd, nil)
	mustDeploy(t, err)
	live := sha256.Sum256([]byte(f.target.fingerprint))
	changes := back.Operations[0].Diff.Changes
	if changes[0].Path != "manifest.checksum" || changes[0].From != hex.EncodeToString(live[:]) {
		t.Fatalf("reactivation diff starts at %+v, want the live object's fingerprint", changes[0])
	}
	if back.ReactivatesRetirement() != p.ID || back.Policy.Satisfied() {
		t.Fatalf("reactivation = %s, satisfied=%v; want it bound to %s and needing its own approval",
			back.ReactivatesRetirement(), back.Policy.Satisfied(), p.ID)
	}
}
