package deploy

import (
	"context"
	"errors"
	"slices"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/environment"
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
	return s.executeReviewedRollback(ctx, current, func(checksum string, validate func(identity.PlanID, string) error) (rollout.Rollout, error) {
		return s.Engine.RollbackAdmitted(ctx, id, checksum, actor, reason, validate)
	})
}

func (s DeploymentService) executeReviewedRollback(ctx context.Context, current plan.DeploymentPlan,
	execute func(string, func(identity.PlanID, string) error) (rollout.Rollout, error)) (rollout.Rollout, error) {
	if err := current.VerifyHash(); err != nil {
		return rollout.Rollout{}, err
	}
	if len(current.Operations) != 1 || len(current.Operations[0].Diff.Changes) == 0 ||
		current.Rollback.ToRelease == "" || len(current.Rollback.Operations) != 1 {
		return rollout.Rollout{}, engine.ErrDeploymentState
	}
	op := current.Operations[0]
	deployedChecksum := op.Diff.Changes[0].To
	return execute(deployedChecksum, func(previous identity.PlanID, checksum string) error {
		baseline, err := s.reviewedBaseline(ctx, previous, current.ProjectID, current.EnvironmentID, checksum)
		if err != nil {
			return err
		}
		expected := restorePlan(current.ReleaseID, baseline, op.Target, deployedChecksum, checksum)
		expected.Automatic = current.Rollback.Automatic
		if !sameRollbackPlan(current.Rollback, expected) {
			return engine.ErrDeploymentState
		}
		return nil
	})
}

func (s DeploymentService) reviewRollbackBaseline(ctx context.Context, env environment.Environment, releaseID identity.ReleaseID, proposal engine.Plan) (plan.RollbackPlan, error) {
	prior, ok, err := s.Engine.StoredRollbackBaseline(ctx, proposal)
	if err != nil || !ok {
		return plan.RollbackPlan{}, err
	}
	if env.Targets[0].GatewayTraffic != (deployment.GatewayTraffic{}) && !engine.SameGatewayWorkload(proposal.Desired, prior.Desired) {
		return plan.RollbackPlan{}, nil
	}
	baseline, err := s.reviewedBaseline(ctx, identity.PlanID(prior.ID), env.ProjectID, env.ID, prior.Desired.Checksum)
	if errors.Is(err, port.ErrNotFound) || errors.Is(err, engine.ErrDeploymentState) {
		return plan.RollbackPlan{}, nil
	}
	if err != nil || baseline.ReleaseID == releaseID {
		return plan.RollbackPlan{}, err
	}
	return restorePlan(releaseID, baseline, env.Targets[0].Name, proposal.Desired.Checksum, prior.Desired.Checksum), nil
}

func (s DeploymentService) reviewedBaseline(ctx context.Context, id identity.PlanID, projectID identity.ProjectID, envID identity.EnvironmentID, checksum string) (plan.DeploymentPlan, error) {
	baseline, err := s.repos.Plans().Get(ctx, id)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	if baseline.ProjectID != projectID || baseline.EnvironmentID != envID {
		return plan.DeploymentPlan{}, engine.ErrDeploymentState
	}
	if err := baseline.VerifyHash(); err != nil {
		return plan.DeploymentPlan{}, err
	}
	if len(baseline.Operations) != 1 {
		return plan.DeploymentPlan{}, engine.ErrDeploymentState
	}
	op := baseline.Operations[0]
	changes := op.Diff.Changes
	if op.Kind != plan.OperationApply || len(changes) == 0 || changes[0].Path != manifestChecksumPath ||
		changes[0].Sensitive || changes[0].To != checksum {
		return plan.DeploymentPlan{}, engine.ErrDeploymentState
	}
	return baseline, nil
}

func restorePlan(from identity.ReleaseID, baseline plan.DeploymentPlan, target, fromChecksum, toChecksum string) plan.RollbackPlan {
	return plan.RollbackPlan{
		FromRelease: from, ToRelease: baseline.ReleaseID,
		Operations: []plan.PlannedOperation{{
			ID: plan.OperationID("restore-" + string(baseline.ID)), Target: target, Kind: plan.OperationRollback,
			Summary: "Restore the reviewed release snapshot",
			Diff: plan.Diff{Changes: []plan.Change{{
				Path: manifestChecksumPath, From: fromChecksum, To: toChecksum,
			}}},
		}},
	}
}

func sameRollbackPlan(reviewed, candidate plan.RollbackPlan) bool {
	if reviewed.FromRelease != candidate.FromRelease || reviewed.ToRelease != candidate.ToRelease ||
		reviewed.Automatic != candidate.Automatic || len(reviewed.Operations) != 1 || len(candidate.Operations) != 1 {
		return false
	}
	op, expected := reviewed.Operations[0], candidate.Operations[0]
	return op.ID == expected.ID && op.Target == expected.Target && op.Kind == expected.Kind &&
		op.Summary == expected.Summary && op.Reversible == expected.Reversible &&
		slices.Equal(op.Dependencies, expected.Dependencies) && slices.Equal(op.Diff.Changes, expected.Diff.Changes)
}
