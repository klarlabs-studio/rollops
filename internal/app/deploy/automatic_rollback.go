package deploy

import (
	"context"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/rollout"
)

// AutoRollbackDeployment evaluates a deployment's reviewed automatic restore. It
// checks the original environment binding and authorizes the system caller
// before restoring the pinned baseline.
func (s DeploymentService) AutoRollbackDeployment(ctx context.Context, id identity.PlanID,
	actor rollout.Identity, authorize func(config.Target) error) error {
	if actor.Kind == "" || actor.Name == "" {
		return identity.ErrInvalidPrincipal
	}
	if authorize == nil {
		return ErrPolicyRefused
	}
	current, err := s.repos.Plans().Get(ctx, id)
	if err != nil {
		return err
	}
	if !current.Rollback.Automatic {
		return nil
	}
	if !supportsAutomaticRollback(current.Strategy) {
		return ErrUnsupportedPlan
	}
	_, err = s.executeReviewedRollback(ctx, current, func(checksum string, validate func(identity.PlanID, string) error) (rollout.Rollout, error) {
		return s.Engine.AutoRollbackAdmitted(ctx, id, checksum, actor, func(r rollout.Rollout) error {
			env, err := s.repos.Environments().Get(ctx, current.EnvironmentID)
			if err != nil {
				return err
			}
			if env.ProjectID != current.ProjectID || env.Revision != current.BaseRevision {
				return plan.ErrPlanStale
			}
			return authorize(config.Target{Ref: r.TargetRef, Env: EnvironmentStage(env)})
		}, validate)
	})
	return err
}

func supportsAutomaticRollback(strategy deployment.Strategy) bool {
	return strategy == deployment.StrategyCanary || strategy == deployment.StrategyRolling ||
		strategy == deployment.StrategyDirect || strategy == deployment.StrategyBlueGreen
}
