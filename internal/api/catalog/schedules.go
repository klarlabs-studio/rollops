package catalog

import (
	"context"
	"errors"
	"log/slog"
	"time"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store"
)

func (s *Service) applyScheduledPlan(ctx context.Context, p plan.DeploymentPlan, req *pb.ApplyPlanRequest) (*pb.Deployment, error) {
	if _, err := s.authorizedPlan(ctx, p.ID, security.PermSchedule); err != nil {
		return nil, err
	}
	actor := caller(ctx)
	queued, err := replay(ctx, s, "ApplyPlan", req.GetIdempotencyKey(), fingerprint(string(p.ID), p.Hash.String(), req.GetDetail()), true,
		func(ctx context.Context) (keyedResult[plan.Schedule], error) {
			queued, err := s.deploy.QueueScheduledPlan(ctx, p, actor, principal(actor), s.scheduleAuthorization(ctx))
			return keyedResult[plan.Schedule]{string(p.ID), queued}, err
		}, func(ctx context.Context, _ string) (plan.Schedule, error) {
			return s.repos.PlanSchedules().Get(ctx, p.ID)
		})
	if err != nil {
		return nil, err
	}
	if r, err := s.engine.Status(ctx, string(p.ID)); !errors.Is(err, store.ErrNotFound) {
		return scheduledDeploymentView(p, r, queued.QueuedAt), err
	}
	if now := time.Now(); !p.ScheduledFor.After(now) && queued.FinishedAt.IsZero() {
		if err := s.fireScheduledPlan(ctx, p, queued, now); err != nil {
			return nil, err
		}
		if r, err := s.engine.Status(ctx, string(p.ID)); !errors.Is(err, store.ErrNotFound) {
			return scheduledDeploymentView(p, r, queued.QueuedAt), err
		}
		queued, err = s.repos.PlanSchedules().Get(ctx, p.ID)
		if err != nil {
			return nil, err
		}
	}
	return queuedDeploymentView(p, queued), nil
}

// FireDueSchedules uses the original actor's current authorization and the
// normal admission path. A worker restart can resume from the same plan ID.
func (s *Service) FireDueSchedules(ctx context.Context, now time.Time) error {
	schedules, err := s.repos.PlanSchedules().Due(ctx, now)
	if err != nil {
		return err
	}
	var failures []error
	for _, queued := range schedules {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p, err := s.repos.Plans().Get(ctx, queued.PlanID)
		if err == nil {
			err = s.fireScheduledPlan(ctx, p, queued, now)
		}
		if err != nil {
			code, _ := ErrorDetails(err)
			slog.Warn("scheduled plan is still pending", "plan_id", queued.PlanID, "code", code)
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s *Service) fireScheduledPlan(ctx context.Context, p plan.DeploymentPlan, queued plan.Schedule, now time.Time) error {
	if err := p.VerifyHash(); err != nil {
		return s.deploy.FinishScheduledPlan(ctx, p.ID, "the reviewed plan no longer matches")
	}
	if !now.Before(p.ExpiresAt) {
		return s.deploy.FinishScheduledPlan(ctx, p.ID, "the reviewed plan expired before admission")
	}
	actor := rollout.Identity{Kind: queued.ActorKind, Name: queued.ActorID}
	ctx = WithCaller(ctx, actor)
	_, err := s.startApplyAuthorized(ctx, p.ID, s.scheduleAuthorization(ctx))
	if errors.Is(err, plan.ErrPlanStale) || errors.Is(err, engine.ErrPlanChanged) {
		return s.deploy.FinishScheduledPlan(ctx, p.ID, "the reviewed plan no longer matches")
	}
	if errors.Is(err, engine.ErrTargetRetired) {
		return s.deploy.FinishScheduledPlan(ctx, p.ID, "the target is fenced by a workload retirement")
	}
	return err
}

func (s *Service) scheduleAuthorization(ctx context.Context) func(config.Target) error {
	return func(t config.Target) error {
		scope := security.Scope{Env: t.Env, TargetRef: t.Ref}
		if err := s.permit(ctx, security.PermSchedule, scope); err != nil {
			return err
		}
		return s.permit(ctx, security.PermApply, scope)
	}
}

func (s *Service) cancelScheduledDeployment(ctx context.Context, req *pb.CancelDeploymentRequest, reason string) (*pb.Deployment, error) {
	id, err := identity.PlanIDForDeployment(identity.DeploymentID(req.GetDeploymentId()))
	if err != nil {
		return nil, errInvalid
	}
	p, err := s.repos.Plans().Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := s.queuedDeployment(ctx, p, security.PermApply); err != nil {
		return nil, err
	}
	return replay(ctx, s, "CancelDeployment", req.GetIdempotencyKey(), fingerprint(req.GetDeploymentId(), reason), true,
		func(ctx context.Context) (keyedResult[*pb.Deployment], error) {
			cancelled, err := s.deploy.CancelScheduledPlan(ctx, id, principal(caller(ctx)), reason)
			return keyedResult[*pb.Deployment]{req.GetDeploymentId(), queuedDeploymentView(p, cancelled)}, err
		}, func(ctx context.Context, _ string) (*pb.Deployment, error) {
			return s.queuedDeployment(ctx, p, security.PermApply)
		})
}

func (s *Service) queuedDeployment(ctx context.Context, p plan.DeploymentPlan, perm security.Permission) (*pb.Deployment, error) {
	queued, err := s.repos.PlanSchedules().Get(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	scope, err := s.planScope(ctx, p, queued.TargetRef)
	if err != nil {
		return nil, err
	}
	if err := s.permit(ctx, perm, scope); err != nil {
		return nil, err
	}
	return queuedDeploymentView(p, queued), nil
}

func (s *Service) scheduleQueuedAt(ctx context.Context, p plan.DeploymentPlan) (time.Time, error) {
	if p.ScheduledFor.IsZero() {
		return time.Time{}, nil
	}
	queued, err := s.repos.PlanSchedules().Get(ctx, p.ID)
	if errors.Is(err, store.ErrNotFound) {
		return time.Time{}, nil
	}
	return queued.QueuedAt, err
}

func scheduledDeploymentView(p plan.DeploymentPlan, r rollout.Rollout, queuedAt time.Time) *pb.Deployment {
	return deploymentView(p, r, deploymentSource{trigger: pb.TriggerType_TRIGGER_TYPE_SCHEDULE, queuedAt: queuedAt})
}

func queuedDeploymentView(p plan.DeploymentPlan, queued plan.Schedule) *pb.Deployment {
	view := scheduledDeploymentView(p, rollout.Rollout{Initiator: rollout.Identity{Kind: queued.ActorKind, Name: queued.ActorID}}, queued.QueuedAt)
	view.Status = pb.DeploymentStatus_DEPLOYMENT_STATUS_QUEUED
	if !queued.FinishedAt.IsZero() {
		view.Status = pb.DeploymentStatus_DEPLOYMENT_STATUS_FAILED
		view.FinishedAt = stamp(queued.FinishedAt)
	}
	if queued.Cancelled {
		view.Status = pb.DeploymentStatus_DEPLOYMENT_STATUS_CANCELLED
	}
	return view
}

// PendingSchedule is the caller-visible summary of a reviewed queued deployment.
type PendingSchedule struct {
	DeploymentID identity.DeploymentID
	TargetRef    string
	ScheduledFor time.Time
	CanCancel    bool
}

// ListPendingSchedules returns queued deployments the caller can see. Scope
// and permission match GetDeployment and CancelDeployment.
func (s *Service) ListPendingSchedules(ctx context.Context) ([]PendingSchedule, error) {
	if principal(caller(ctx)).Validate() != nil {
		return nil, ErrUnauthenticated
	}
	queued, err := s.repos.PlanSchedules().Pending(ctx)
	if err != nil {
		return nil, err
	}
	var out []PendingSchedule
	for _, schedule := range queued {
		p, err := s.repos.Plans().Get(ctx, schedule.PlanID)
		if err != nil {
			return nil, err
		}
		scope, err := s.planScope(ctx, p, schedule.TargetRef)
		if err != nil {
			return nil, err
		}
		if s.permit(ctx, security.PermStatus, scope) != nil {
			continue
		}
		id, err := identity.DeploymentIDForPlan(p.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, PendingSchedule{
			DeploymentID: id, TargetRef: schedule.TargetRef, ScheduledFor: p.ScheduledFor,
			CanCancel: s.permit(ctx, security.PermApply, scope) == nil,
		})
	}
	return out, nil
}
