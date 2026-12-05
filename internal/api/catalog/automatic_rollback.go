package catalog

import (
	"context"
	"errors"
	"log/slog"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

// RecoverAutomaticRollbacks evaluates restores that may have been interrupted
// during candidate verification or after a definitive failure.
func (s *Service) RecoverAutomaticRollbacks(ctx context.Context) {
	rs, err := s.engine.List(ctx, 0)
	if err != nil && ctx.Err() == nil {
		slog.Warn("could not load deployments for automatic rollback")
	}
	for _, r := range rs {
		if ctx.Err() != nil {
			return
		}
		if automaticRollbackActor(r) != "" {
			if id, err := identity.ParsePlanID(r.ID); err == nil {
				s.tryAutomaticRollback(ctx, id)
			}
		}
	}
}

// automaticRollbackActor identifies runnable work by stage and strategy.
func automaticRollbackActor(r rollout.Rollout) string {
	switch {
	case (r.Strategy == rollout.StrategyRolling || r.Strategy == rollout.StrategyDirect) && (r.Phase == rollout.PhaseVerifying || r.Phase == rollout.PhaseFailed):
		return "rolling-rollback"
	case r.Strategy == rollout.StrategyBlueGreen && (r.Phase == rollout.PhaseVerifying || r.Phase == rollout.PhaseFailed):
		return "blue-green-rollback"
	case r.Strategy == rollout.StrategyCanary && r.Phase == rollout.PhaseFailed:
		return "canary-rollback"
	default:
		return ""
	}
}

func (s *Service) tryAutomaticRollback(ctx context.Context, id identity.PlanID) {
	if ctx.Err() != nil {
		return
	}
	r, err := s.engine.Status(ctx, string(id))
	if err != nil {
		return
	}
	name := automaticRollbackActor(r)
	if name == "" {
		return
	}
	actor := rollout.Identity{Kind: string(identity.PrincipalSystem), Name: name}
	err = s.deploy.AutoRollbackDeployment(ctx, id, actor, s.targetAuthorization(WithCaller(ctx, actor), security.PermRollback))
	var forbidden security.ErrForbidden
	if err != nil && ctx.Err() == nil && !errors.As(err, &forbidden) &&
		!errors.Is(err, engine.ErrDeploymentState) && !errors.Is(err, engine.ErrTargetBusy) &&
		!errors.Is(err, plan.ErrPlanStale) && !errors.Is(err, port.ErrNotFound) {
		slog.Warn("automatic rollback did not complete", "plan_id", id)
	}
}
