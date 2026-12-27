package plan_test

import (
	"errors"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
)

func TestRetirementPlanRequiresAnIndependentReview(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*plan.DeploymentPlan)
	}{
		{name: "immediate reviewed retirement"},
		{name: "missing approval requirement", change: func(p *plan.DeploymentPlan) { p.Policy.Requirements = nil }},
		{name: "scheduled", change: func(p *plan.DeploymentPlan) { p.ScheduledFor = at.Add(time.Hour) }},
		{name: "canary", change: func(p *plan.DeploymentPlan) { p.Strategy = deployment.StrategyCanary }},
		{name: "reversible", change: func(p *plan.DeploymentPlan) { p.Operations[0].Reversible = true }},
		{name: "mixed operations", change: func(p *plan.DeploymentPlan) {
			p.Operations = append(p.Operations, plan.PlannedOperation{ID: "apply", Target: "k8s-production", Kind: plan.OperationApply, Summary: "Deploy image"})
		}},
		{name: "rollback", change: func(p *plan.DeploymentPlan) {
			p.Rollback = plan.RollbackPlan{FromRelease: p.ReleaseID, ToRelease: "rel_0", Operations: []plan.PlannedOperation{
				{ID: "restore", Target: "k8s-production", Kind: plan.OperationRollback, Summary: "Restore previous state"},
			}}
		}},
		{name: "retirement nested in a rollback", change: func(p *plan.DeploymentPlan) {
			p.Rollback = plan.RollbackPlan{FromRelease: p.ReleaseID, ToRelease: "rel_0", Operations: p.Operations}
			p.Operations = draft().Operations
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := draft()
			p.Strategy = deployment.StrategyDirect
			p.Rollback = plan.RollbackPlan{}
			p.Policy.Requirements = []policy.Requirement{{Type: policy.RequireApproval, Count: 1}}
			p.Operations = []plan.PlannedOperation{{ID: "retire", Target: "k8s-production", Kind: plan.OperationRetire, Summary: "Retire the current workload"}}
			if tt.change != nil {
				tt.change(&p)
			}
			if _, err := plan.New(newGen(), newClock(), author(), time.Hour, p); (err != nil) != (tt.change != nil) {
				t.Fatalf("plan.New returned %v", err)
			}
		})
	}
}

// A relinquishment ends management without touching the target (#417). It
// is reviewed like a retirement: one immediate, irreversible operation that
// needs approval.
func TestRelinquishmentPlanRequiresAnIndependentReview(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*plan.DeploymentPlan)
	}{
		{name: "immediate reviewed relinquishment"},
		{name: "missing approval requirement", change: func(p *plan.DeploymentPlan) { p.Policy.Requirements = nil }},
		{name: "scheduled", change: func(p *plan.DeploymentPlan) { p.ScheduledFor = at.Add(time.Hour) }},
		{name: "reversible", change: func(p *plan.DeploymentPlan) { p.Operations[0].Reversible = true }},
		{name: "together with a retirement", change: func(p *plan.DeploymentPlan) {
			p.Operations = append(p.Operations, plan.PlannedOperation{ID: "retire", Target: "k8s-production", Kind: plan.OperationRetire, Summary: "Retire"})
		}},
		{name: "together with an apply", change: func(p *plan.DeploymentPlan) {
			p.Operations = append(p.Operations, plan.PlannedOperation{ID: "apply", Target: "k8s-production", Kind: plan.OperationApply, Summary: "Deploy image"})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := relinquishment()
			if tt.change != nil {
				tt.change(&p)
			}
			if _, err := plan.New(newGen(), newClock(), author(), time.Hour, p); (err != nil) != (tt.change != nil) {
				t.Fatalf("plan.New returned %v", err)
			}
		})
	}
}

// What the approver confirms includes how management ends: turning an
// approved relinquishment into a retirement is tampering.
func TestTheEndingIsPartOfThePlanHash(t *testing.T) {
	keep, err := plan.New(newGen(), newClock(), author(), time.Hour, relinquishment())
	if err != nil {
		t.Fatal(err)
	}
	asRetirement := keep
	asRetirement.Operations = []plan.PlannedOperation{keep.Operations[0]}
	asRetirement.Operations[0].Kind = plan.OperationRetire
	if err := asRetirement.VerifyHash(); !errors.Is(err, plan.ErrPlanTampered) {
		t.Fatalf("a relinquishment turned into a retirement verified: %v", err)
	}
}

func relinquishment() plan.DeploymentPlan {
	p := draft()
	p.Strategy = deployment.StrategyDirect
	p.Rollback = plan.RollbackPlan{}
	p.Policy.Requirements = []policy.Requirement{{Type: policy.RequireApproval, Count: 1}}
	p.Operations = []plan.PlannedOperation{{ID: "relinquish", Target: "k8s-production", Kind: plan.OperationRelinquish,
		Summary: "Stop managing the target; leave it running"}}
	return p
}
