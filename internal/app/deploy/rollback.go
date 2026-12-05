package deploy

import (
	"context"

	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

// RollbackDeployment restores the reviewed snapshot of the previous promoted
// deployment in the same project and environment.
func (s DeploymentService) RollbackDeployment(ctx context.Context, id identity.PlanID, actor rollout.Identity, reason string) (rollout.Rollout, error) {
	if actor.Kind == "" || actor.Name == "" {
		return rollout.Rollout{}, identity.ErrInvalidPrincipal
	}
	current, err := s.repos.Plans().Get(ctx, id)
	if err != nil {
		return rollout.Rollout{}, err
	}
	if err := current.VerifyHash(); err != nil {
		return rollout.Rollout{}, err
	}
	return s.Engine.RollbackAdmitted(ctx, id, actor, reason, func(previous identity.PlanID, checksum string) error {
		baseline, err := s.repos.Plans().Get(ctx, previous)
		if err != nil {
			return err
		}
		if baseline.ProjectID != current.ProjectID || baseline.EnvironmentID != current.EnvironmentID {
			return engine.ErrDeploymentState
		}
		if err := baseline.VerifyHash(); err != nil {
			return err
		}
		if len(baseline.Operations) != 1 {
			return engine.ErrDeploymentState
		}
		op := baseline.Operations[0]
		changes := op.Diff.Changes
		if op.Kind != plan.OperationApply || len(changes) == 0 || changes[0].Path != manifestChecksumPath ||
			changes[0].Sensitive || changes[0].To != checksum {
			return engine.ErrDeploymentState
		}
		return nil
	})
}
