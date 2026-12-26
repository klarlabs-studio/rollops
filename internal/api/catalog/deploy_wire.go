package catalog

import (
	"time"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var strategies = map[pb.Strategy]deployment.Strategy{
	pb.Strategy_STRATEGY_RECREATE:   deployment.StrategyRecreate,
	pb.Strategy_STRATEGY_DIRECT:     deployment.StrategyDirect,
	pb.Strategy_STRATEGY_ROLLING:    deployment.StrategyRolling,
	pb.Strategy_STRATEGY_CANARY:     deployment.StrategyCanary,
	pb.Strategy_STRATEGY_BLUE_GREEN: deployment.StrategyBlueGreen,
}

var risks = map[pb.RiskLevel]policy.RiskLevel{
	pb.RiskLevel_RISK_LEVEL_LOW:      policy.RiskLow,
	pb.RiskLevel_RISK_LEVEL_MEDIUM:   policy.RiskMedium,
	pb.RiskLevel_RISK_LEVEL_HIGH:     policy.RiskHigh,
	pb.RiskLevel_RISK_LEVEL_CRITICAL: policy.RiskCritical,
}

var requirements = map[pb.RequirementType]policy.RequirementType{
	pb.RequirementType_REQUIREMENT_TYPE_APPROVAL:        policy.RequireApproval,
	pb.RequirementType_REQUIREMENT_TYPE_SIGNED_ARTIFACT: "signed_artifact",
	pb.RequirementType_REQUIREMENT_TYPE_PROVENANCE:      "provenance",
	pb.RequirementType_REQUIREMENT_TYPE_STAGING_SUCCESS: "staging_success",
	pb.RequirementType_REQUIREMENT_TYPE_TIME_WINDOW:     "time_window",
	pb.RequirementType_REQUIREMENT_TYPE_CHANGE_TICKET:   "change_ticket",
}

var phases = map[rollout.Phase]pb.DeploymentStatus{
	rollout.PhasePending:          pb.DeploymentStatus_DEPLOYMENT_STATUS_QUEUED,
	rollout.PhaseValidating:       pb.DeploymentStatus_DEPLOYMENT_STATUS_QUEUED,
	rollout.PhaseAwaitingApproval: pb.DeploymentStatus_DEPLOYMENT_STATUS_AWAITING_APPROVAL,
	rollout.PhaseDeploying:        pb.DeploymentStatus_DEPLOYMENT_STATUS_APPLYING,
	rollout.PhasePaused:           pb.DeploymentStatus_DEPLOYMENT_STATUS_PAUSED,
	rollout.PhaseVerifying:        pb.DeploymentStatus_DEPLOYMENT_STATUS_VERIFYING,
	rollout.PhasePromoted:         pb.DeploymentStatus_DEPLOYMENT_STATUS_SUCCEEDED,
	rollout.PhaseRollingBack:      pb.DeploymentStatus_DEPLOYMENT_STATUS_ROLLING_BACK,
	rollout.PhaseRolledBack:       pb.DeploymentStatus_DEPLOYMENT_STATUS_ROLLED_BACK,
	rollout.PhaseFailed:           pb.DeploymentStatus_DEPLOYMENT_STATUS_FAILED,
	rollout.PhaseCancelled:        pb.DeploymentStatus_DEPLOYMENT_STATUS_CANCELLED,
}

var verdicts = map[verifyv1.Verdict]pb.Verdict{
	verifyv1.VerdictPass:         pb.Verdict_VERDICT_PASS,
	verifyv1.VerdictInconclusive: pb.Verdict_VERDICT_INCONCLUSIVE,
	verifyv1.VerdictCancelled:    pb.Verdict_VERDICT_CANCELLED,
	verifyv1.VerdictError:        pb.Verdict_VERDICT_ERROR,
	verifyv1.VerdictFail:         pb.Verdict_VERDICT_FAIL,
}

func planView(p plan.DeploymentPlan) *pb.Plan {
	view := &pb.Plan{Id: string(p.ID), ProjectId: string(p.ProjectID), EnvironmentId: string(p.EnvironmentID),
		ReleaseId: string(p.ReleaseID), BaseRevision: uint64(p.BaseRevision), Strategy: enumOf(strategies, p.Strategy),
		Operations: convert(p.Operations, operationView), Policy: policyView(p.Policy),
		Rollback: &pb.RollbackPlan{FromRelease: string(p.Rollback.FromRelease), ToRelease: string(p.Rollback.ToRelease),
			Operations: convert(p.Rollback.Operations, operationView), Automatic: p.Rollback.Automatic},
		CreatedBy: principalView(p.CreatedBy), CreatedAt: stamp(p.CreatedAt), ExpiresAt: stamp(p.ExpiresAt), Hash: p.Hash.String(),
		ScheduledFor: stamp(p.ScheduledFor)}
	if retirement := p.ReactivatesRetirement(); retirement != "" {
		id := string(retirement)
		view.ReactivatesRetirementPlanId = &id
	}
	return view
}

func operationView(o plan.PlannedOperation) *pb.PlannedOperation {
	return &pb.PlannedOperation{Id: string(o.ID), Target: o.Target, Kind: string(o.Kind), Summary: o.Summary,
		Changes: convert(o.Diff.Changes, func(c plan.Change) *pb.Change {
			out := &pb.Change{Path: c.Path, Sensitive: c.Sensitive}
			if !c.Sensitive {
				out.From, out.To = c.From, c.To
			}
			return out
		}),
		Dependencies: convert(o.Dependencies, func(d plan.OperationID) string { return string(d) }), Reversible: o.Reversible}
}

func policyView(p policy.Decision) *pb.Decision {
	return &pb.Decision{Allowed: p.Allowed,
		Requirements: convert(p.Requirements, func(r policy.Requirement) *pb.Requirement {
			return &pb.Requirement{Type: enumOf(requirements, r.Type), Role: r.Role, Count: int32(r.Count), Detail: r.Detail}
		}),
		Reasons: convert(p.Reasons, func(r policy.Reason) *pb.Reason {
			return &pb.Reason{Code: r.Code, Message: r.Message}
		}),
		Risk: &pb.RiskAssessment{Level: enumOf(risks, p.Risk.Level), Score: p.Risk.Score,
			Factors: convert(p.Risk.Factors, func(f policy.RiskFactor) *pb.RiskFactor {
				return &pb.RiskFactor{Code: f.Code, Message: f.Message}
			})}}
}

func approvalView(a policy.Approval) *pb.Approval {
	return &pb.Approval{Id: string(a.ID), PlanId: a.Subject.ID, PlanHash: a.Subject.Revision,
		Principal: principalView(a.Principal), Granted: a.Decision == policy.ApprovalGranted, CreatedAt: stamp(a.CreatedAt)}
}

type deploymentSource struct {
	trigger  pb.TriggerType
	queuedAt time.Time
}

func deploymentView(p plan.DeploymentPlan, r rollout.Rollout, source deploymentSource) *pb.Deployment {
	createdAt := source.queuedAt
	if createdAt.IsZero() {
		createdAt = r.CreatedAt
	}
	dep, _ := identity.DeploymentIDForPlan(p.ID)
	out := &pb.Deployment{Id: string(dep), PlanId: string(p.ID), ProjectId: string(p.ProjectID),
		EnvironmentId: string(p.EnvironmentID), ReleaseId: string(p.ReleaseID), Strategy: enumOf(strategies, p.Strategy),
		Status: phases[r.Phase], Actor: principalView(principal(r.Initiator)),
		CreatedAt: stamp(createdAt), StartedAt: stamp(r.CreatedAt),
		Trigger: &pb.Trigger{Type: source.trigger},
	}
	switch r.Phase {
	case rollout.PhasePromoted, rollout.PhaseRolledBack, rollout.PhaseCancelled, rollout.PhaseFailed:
		out.FinishedAt = stamp(r.UpdatedAt)
	}
	if hold, ok := engine.CanaryHoldOf(r); ok {
		out.CanaryHold = &pb.CanaryHold{Unclear: hold.Unclear, Summary: hold.Summary}
		if !hold.FailsAt.IsZero() {
			out.CanaryHold.FailsAt = timestamppb.New(hold.FailsAt)
		}
	}
	return out
}

func verificationView(run deploy.VerificationRun) *pb.VerificationRun {
	dep, _ := identity.DeploymentIDForPlan(run.PlanID)
	return &pb.VerificationRun{Id: string(run.ID), DeploymentId: string(dep), PlanId: string(run.PlanID),
		Verdict: verdicts[run.Verdict], StartedAt: stamp(run.StartedAt), FinishedAt: stamp(run.FinishedAt),
		Actor: principalView(run.Actor), Checks: convert(run.Gates, func(g engine.GateResult) *pb.Check {
			return &pb.Check{Verifier: &pb.Verifier{Kind: g.Gate, Name: g.Gate}, Verdict: verdicts[verifyv1.Verdict(g.Status)]}
		})}
}

func eventView(e event.Event) *pb.Event {
	// Payloads are operation-specific. The public envelope exposes approved
	// identifiers so callers can fetch the referenced run through RBAC.
	return &pb.Event{Id: string(e.ID), Type: string(e.Type), Version: int32(e.Version), AggregateType: string(e.AggregateType),
		AggregateId: e.AggregateID, Sequence: e.Sequence, Time: stamp(e.Time), Principal: principalView(e.Principal),
		CorrelationId: string(e.CorrelationID), CausationId: string(e.CausationID), Metadata: identity.RedactSecrets(e.Metadata)}
}
