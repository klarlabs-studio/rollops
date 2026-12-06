package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/store"
)

var (
	// ErrApprovalConflict reports a second, different answer by the same reviewer.
	ErrApprovalConflict = errors.New("deploy: reviewer already answered for this plan revision")
	// ErrApprovalClosed reports a plan whose deployment has already started.
	ErrApprovalClosed = errors.New("deploy: plan approval is closed after deployment starts")
)

// ApprovalCommand records a review of the exact hash the reviewer inspected.
// Reason is an optional non-sensitive review reason. Actor must come from the
// authenticated caller, including any trusted role claim.
type ApprovalCommand struct {
	PlanID    identity.PlanID
	Hash      digest.Digest
	Decision  policy.ApprovalDecision
	Reason    string
	Actor     identity.Principal
	ExpiresAt time.Time
}

func planSubject(p plan.DeploymentPlan) policy.SubjectRef {
	return policy.SubjectRef{Kind: policy.PlanSubject, ID: string(p.ID), Revision: p.Hash.String()}
}

// RecordApproval saves the reviewer answer and its audit event together. An
// identical retry returns the saved record, including after deployment starts.
func (s DeploymentService) RecordApproval(ctx context.Context, cmd ApprovalCommand, authorize func(config.Target) error) (policy.Approval, error) {
	p, err := s.repos.Plans().Get(ctx, cmd.PlanID)
	if err != nil {
		return policy.Approval{}, err
	}
	if err := p.VerifyHash(); err != nil {
		return policy.Approval{}, err
	}
	if cmd.Hash != p.Hash {
		return policy.Approval{}, plan.ErrPlanStale
	}
	if cmd.Actor.Type != identity.PrincipalHuman || cmd.Actor.ID == p.CreatedBy.ID || authorize == nil {
		return policy.Approval{}, ErrPolicyRefused
	}
	env, err := s.repos.Environments().Get(ctx, p.EnvironmentID)
	if err != nil {
		return policy.Approval{}, err
	}
	rel, err := s.repos.Releases().Get(ctx, p.ReleaseID)
	if err != nil {
		return policy.Approval{}, err
	}
	cfg, _, err := s.releaseConfig(ctx, env, rel, p.Strategy)
	if err != nil {
		return policy.Approval{}, err
	}
	if err := authorize(cfg.Spec.Target); err != nil {
		return policy.Approval{}, err
	}
	var saved policy.Approval
	err = s.Engine.WithTargetLease(ctx, cfg.Spec.Target.Ref, func() error {
		return s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
			var err error
			saved, err = s.recordPlanAnswer(ctx, p, cfg.Spec.Target.Ref, cmd)
			return err
		})
	})
	if err != nil {
		return policy.Approval{}, err
	}
	return saved, nil
}

func (s DeploymentService) recordPlanAnswer(ctx context.Context, p plan.DeploymentPlan, targetRef string, cmd ApprovalCommand) (policy.Approval, error) {
	subject := planSubject(p)
	prior, err := s.repos.Approvals().ListForPlan(ctx, p.ID)
	if err != nil {
		return policy.Approval{}, err
	}
	for _, a := range prior {
		if a.Subject != subject || a.Principal.ID != cmd.Actor.ID {
			continue
		}
		if a.Decision != cmd.Decision || a.Reason != cmd.Reason || !a.ExpiresAt.Equal(cmd.ExpiresAt) {
			return policy.Approval{}, ErrApprovalConflict
		}
		return a, nil
	}
	env, err := s.repos.Environments().Get(ctx, p.EnvironmentID)
	if err != nil {
		return policy.Approval{}, err
	}
	now := s.clock.Now()
	if err := p.CheckApplicable(now, env.Revision); err != nil {
		return policy.Approval{}, err
	}
	if !p.Policy.Allowed {
		return policy.Approval{}, ErrPolicyRefused
	}
	if _, err := s.Engine.Status(ctx, string(p.ID)); !errors.Is(err, store.ErrNotFound) {
		if err == nil {
			err = ErrApprovalClosed
		}
		return policy.Approval{}, err
	}
	if len(p.Operations) == 1 && p.Operations[0].Kind == plan.OperationRetire {
		if err := s.Engine.CheckTargetDeployable(ctx, targetRef); err != nil {
			if errors.Is(err, engine.ErrTargetRetired) {
				return policy.Approval{}, ErrApprovalClosed
			}
			return policy.Approval{}, err
		}
	}
	id, err := identity.NewApprovalID(s.ids)
	if err != nil {
		return policy.Approval{}, err
	}
	a := policy.Approval{
		ID: id, Subject: subject, Principal: cmd.Actor.Redacted(), Decision: cmd.Decision,
		Reason: cmd.Reason, CreatedAt: now, ExpiresAt: cmd.ExpiresAt,
	}
	if err := s.repos.Approvals().Create(ctx, a); err != nil {
		return policy.Approval{}, err
	}
	if err := s.appendPlanApproval(ctx, p.ID, a); err != nil {
		return policy.Approval{}, err
	}
	return a, nil
}

func (s DeploymentService) appendPlanApproval(ctx context.Context, id identity.PlanID, a policy.Approval) error {
	log := s.repos.Events()
	previous, err := log.LatestForAggregate(ctx, event.AggregatePlan, string(id))
	if err != nil && !errors.Is(err, port.ErrNotFound) {
		return err
	}
	kind := event.DeploymentApproved
	if a.Decision == policy.ApprovalDenied {
		kind = event.DeploymentApprovalRejected
	}
	payload, err := json.Marshal(struct {
		ID   identity.ApprovalID `json:"approval_id"`
		Hash string              `json:"plan_hash"`
	}{a.ID, a.Subject.Revision})
	if err != nil {
		return err
	}
	record, err := event.New(s.ids, s.clock, a.Principal, event.Event{
		Type: kind, AggregateID: string(id), AggregateType: event.AggregatePlan,
		CorrelationID: previous.CorrelationID, CausationID: previous.ID, Payload: payload,
	})
	if err != nil {
		return err
	}
	_, err = log.Append(ctx, record)
	return err
}

func (s DeploymentService) checkPlanPolicy(ctx context.Context, p plan.DeploymentPlan, current policy.Decision) error {
	if !p.Policy.Allowed {
		return ErrPolicyRefused
	}
	approvals, err := s.repos.Approvals().ListForPlan(ctx, p.ID)
	if err != nil {
		return err
	}
	for _, d := range []policy.Decision{p.Policy, current} {
		if err := d.SatisfiedBy(planSubject(p), approvals, s.clock.Now()); err != nil {
			return fmt.Errorf("%w: %w", ErrPolicyRefused, err)
		}
	}
	return nil
}
