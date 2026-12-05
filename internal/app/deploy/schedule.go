package deploy

import (
	"context"
	"errors"
	"time"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

// QueueScheduledPlan reserves the deployment ID for a reviewed future start.
// Live approvals, policy, content, and fingerprints are checked on admission.
func (s DeploymentService) QueueScheduledPlan(ctx context.Context, p plan.DeploymentPlan, actor rollout.Identity,
	principal identity.Principal, authorize func(config.Target) error) (plan.Schedule, error) {
	if p.ScheduledFor.IsZero() {
		return plan.Schedule{}, plan.ErrInvalidSchedule
	}
	if err := p.VerifyHash(); err != nil {
		return plan.Schedule{}, err
	}
	if prior, err := s.repos.PlanSchedules().Get(ctx, p.ID); !errors.Is(err, port.ErrNotFound) {
		return prior, err
	}
	env, err := s.repos.Environments().Get(ctx, p.EnvironmentID)
	if err != nil {
		return plan.Schedule{}, err
	}
	now := s.clock.Now()
	if err := p.CheckApplicable(now, env.Revision); err != nil {
		return plan.Schedule{}, err
	}
	if !p.Policy.Allowed || authorize == nil {
		return plan.Schedule{}, ErrPolicyRefused
	}
	rel, err := s.repos.Releases().Get(ctx, p.ReleaseID)
	if err != nil {
		return plan.Schedule{}, err
	}
	cfg, _, err := s.releaseConfig(ctx, env, rel, p.Strategy)
	if err != nil {
		return plan.Schedule{}, err
	}
	if err := authorize(cfg.Spec.Target); err != nil {
		return plan.Schedule{}, err
	}
	schedule := plan.Schedule{PlanID: p.ID, TargetRef: cfg.Spec.Target.Ref, ActorID: actor.Name, ActorKind: actor.Kind, QueuedAt: now}
	err = s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		inserted, err := s.repos.PlanSchedules().Enqueue(ctx, schedule, p.ScheduledFor)
		if err != nil || !inserted {
			return err
		}
		current, err := s.repos.Environments().Get(ctx, env.ID)
		if err != nil {
			return err
		}
		if err := p.CheckApplicable(s.clock.Now(), current.Revision); err != nil {
			return err
		}
		return s.recordScheduleEvent(ctx, schedule.PlanID, principal, event.DeploymentQueued,
			map[string]string{"scheduledFor": p.ScheduledFor.Format(time.RFC3339Nano)})
	})
	if err != nil {
		return plan.Schedule{}, err
	}
	return s.repos.PlanSchedules().Get(ctx, p.ID)
}

// FinishScheduledPlan records a terminal failure for a plan that was never admitted.
func (s DeploymentService) FinishScheduledPlan(ctx context.Context, id identity.PlanID, reason string) error {
	return s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		finished, err := s.repos.PlanSchedules().FinishWithoutAdmission(ctx, id, s.clock.Now(), false)
		if err != nil || !finished {
			return err
		}
		worker := identity.Principal{ID: "deployment-scheduler", Type: identity.PrincipalSystem}
		return s.recordScheduleEvent(ctx, id, worker, event.DeploymentFailed, map[string]string{"reason": reason})
	})
}

// CancelScheduledPlan cancels a queued plan before its first target admission.
func (s DeploymentService) CancelScheduledPlan(ctx context.Context, id identity.PlanID, actor identity.Principal, reason string) (plan.Schedule, error) {
	err := s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		finished, err := s.repos.PlanSchedules().FinishWithoutAdmission(ctx, id, s.clock.Now(), true)
		if err != nil {
			return err
		}
		if !finished {
			current, err := s.repos.PlanSchedules().Get(ctx, id)
			if err != nil || current.Cancelled {
				return err
			}
			return engine.ErrDeploymentState
		}
		return s.recordScheduleEvent(ctx, id, actor, event.DeploymentCancelled, map[string]string{"reason": reason})
	})
	if err != nil {
		return plan.Schedule{}, err
	}
	return s.repos.PlanSchedules().Get(ctx, id)
}

func (s DeploymentService) checkSchedule(ctx context.Context, p plan.DeploymentPlan, actor rollout.Identity, now time.Time) error {
	if p.ScheduledFor.IsZero() {
		return nil
	}
	if p.ScheduledFor.After(now) {
		return plan.ErrPlanNotDue
	}
	schedule, err := s.repos.PlanSchedules().Get(ctx, p.ID)
	if err != nil {
		return err
	}
	if !schedule.FinishedAt.IsZero() || schedule.ActorID != actor.Name || schedule.ActorKind != actor.Kind {
		return engine.ErrDeploymentState
	}
	return nil
}

func (s DeploymentService) recordScheduleEvent(ctx context.Context, id identity.PlanID, actor identity.Principal, kind event.Type, metadata map[string]string) error {
	deploymentID, err := identity.DeploymentIDForPlan(id)
	if err != nil {
		return err
	}
	log := s.repos.Events()
	previous, err := log.LatestForAggregate(ctx, event.AggregateDeployment, string(deploymentID))
	if errors.Is(err, port.ErrNotFound) {
		previous, err = log.LatestForAggregate(ctx, event.AggregatePlan, string(id))
	}
	if err != nil {
		return err
	}
	record, err := event.New(s.ids, s.clock, actor, event.Event{
		Type: kind, AggregateType: event.AggregateDeployment, AggregateID: string(deploymentID),
		CorrelationID: previous.CorrelationID, CausationID: previous.ID, Metadata: metadata,
	})
	if err != nil {
		return err
	}
	_, err = log.Append(ctx, record)
	return err
}
