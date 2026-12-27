package engine

import (
	"context"
	"errors"
	"fmt"

	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/governance"
	"go.klarlabs.de/rollops/internal/risk"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

// ErrGovernanceDenied reports a refusal from the external governance gate.
var ErrGovernanceDenied = errors.New("blocked by governance")

// PlanPolicy previews the admission conditions for a stored plan. Runtime
// controls that change or consume state are evaluated only on apply.
func (e *Engine) PlanPolicy(ctx context.Context, req ApplyRequest) (policy.Decision, error) {
	floor := e.guardrails != nil && e.guardrails.Floor.MustApprove(floorInput(req))
	return e.deploymentPolicy(ctx, req, floor, true)
}

func (e *Engine) applyPolicy(ctx context.Context, req ApplyRequest) (policy.Decision, error) {
	return e.runtimeDeploymentPolicy(ctx, req, audit.ActionApply)
}

// RetirementPolicy evaluates the current guardrails, risk and governance for
// removal. The stored plan's approval is evaluated by the application.
func (e *Engine) RetirementPolicy(ctx context.Context, req ApplyRequest) (policy.Decision, error) {
	req.NeedsApproval = true
	return e.runtimeDeploymentPolicy(ctx, req, audit.ActionRetire)
}

// RelinquishmentPolicy is RetirementPolicy for ending management without
// deleting anything. Guardrails and governance see the action
// "relinquish", so a policy can allow it where it forbids "retire".
func (e *Engine) RelinquishmentPolicy(ctx context.Context, req ApplyRequest) (policy.Decision, error) {
	req.NeedsApproval = true
	return e.runtimeDeploymentPolicy(ctx, req, audit.ActionRelinquish)
}

func (e *Engine) runtimeDeploymentPolicy(ctx context.Context, req ApplyRequest, action audit.Action) (policy.Decision, error) {
	floor := false
	if e.guardrails != nil {
		var err error
		floor, err = e.guardrails.CheckApply(ctx, req.Initiator, floorInput(req))
		if err != nil {
			e.record(audit.Entry{Action: action, TargetRef: req.Config.Spec.Target.Ref,
				Actor: req.Initiator, Detail: "blocked: " + err.Error()})
			return policy.Decision{}, err
		}
	}
	decision, err := e.deploymentPolicy(ctx, req, floor, req.StoredPlanID != "")
	if err != nil {
		return policy.Decision{}, err
	}
	err = e.checkGovernance(ctx, governance.Request{
		Action: string(action), TargetRef: req.Config.Spec.Target.Ref, Actor: req.Initiator,
		Environment: governanceEnvironment(req.Config, req), Version: req.Config.Metadata.Labels[LabelVersion],
	}, audit.Entry{Action: action, TargetRef: req.Config.Spec.Target.Ref, Actor: req.Initiator})
	if err != nil {
		return policy.Decision{}, err
	}
	return decision, nil
}

func (e *Engine) deploymentPolicy(ctx context.Context, req ApplyRequest, floor, assess bool) (policy.Decision, error) {
	d := policy.Decision{Allowed: true, Risk: policy.RiskAssessment{Level: policy.RiskLow}}
	configured := riskConfigured(req.Config)
	var riskApproval bool
	if configured || assess {
		reading, err := e.EvaluateRisk(ctx, req.Config, req.Risk)
		if err != nil {
			return policy.Decision{}, err
		}
		d.Risk = assessRisk(reading)
		riskApproval = configured && reading.NeedsApproval
	}
	if req.NeedsApproval || floor || riskApproval {
		d.Requirements = []policy.Requirement{{Type: policy.RequireApproval, Count: 1}}
	}
	if req.NeedsApproval {
		d.Reasons = append(d.Reasons, policy.Reason{Code: "approval_requested", Message: "request requires approval"})
	}
	if floor {
		d.Reasons = append(d.Reasons, policy.Reason{Code: "policy_floor", Message: "target policy requires approval"})
	}
	if riskApproval {
		d.Reasons = append(d.Reasons, policy.Reason{Code: "rollout_risk", Message: "rollout risk requires approval"})
	}
	return d, d.Validate()
}

func riskConfigured(cfg *config.Config) bool {
	return cfg.Spec.Risk.Threshold > 0 || cfg.Spec.Risk.Sensitive != "" || cfg.Spec.Risk.BoundSensitivity != ""
}

func assessRisk(reading risk.Decision) policy.RiskAssessment {
	level := policy.RiskLow
	switch {
	case reading.Score >= 0.85:
		level = policy.RiskCritical
	case reading.Sensitive || reading.Score >= 0.65:
		level = policy.RiskHigh
	case reading.Score >= 0.35:
		level = policy.RiskMedium
	}
	r := policy.RiskAssessment{Level: level, Score: reading.Score}
	if reading.Score > 0 {
		r.Factors = append(r.Factors, policy.RiskFactor{Code: "blast_radius_score", Message: "weighted rollout exposure"})
	}
	if reading.Sensitive {
		r.Factors = append(r.Factors, policy.RiskFactor{Code: "sensitive_rollout", Message: "matched configured sensitivity policy"})
	}
	if reading.RecentFailures > 0 {
		r.Factors = append(r.Factors, policy.RiskFactor{Code: "recent_rollbacks", Message: "recent rollback history contributes to risk"})
	}
	return r
}

func floorInput(req ApplyRequest) security.FloorInput {
	return security.FloorInput{TargetRef: req.Config.Spec.Target.Ref, Environment: req.Risk.Environment,
		ChangeType: req.Risk.ChangeType, Criticality: req.Config.Spec.Target.Criticality}
}

func (e *Engine) checkGovernance(ctx context.Context, req governance.Request, auditEntry audit.Entry) error {
	decision, err := e.governance.Evaluate(ctx, req)
	if err == nil && decision.Allowed {
		return nil
	}
	reason := decision.Reason
	if err != nil {
		reason = "governance is unavailable"
	}
	auditEntry.Detail = "blocked by governance: " + reason
	e.record(auditEntry)
	return fmt.Errorf("engine: %s: %w: %s", req.Action, ErrGovernanceDenied, reason)
}

func (e *Engine) checkRolloutGovernance(ctx context.Context, action audit.Action, r rollout.Rollout, actor rollout.Identity) error {
	return e.checkGovernance(ctx, governance.Request{
		Action: string(action), TargetRef: r.TargetRef, Actor: actor,
	}, audit.Entry{Action: action, RolloutID: r.ID, TargetRef: r.TargetRef, Actor: actor})
}
