package deploy

import (
	"context"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
)

// PreflightDesiredRelease checks target admission for the bound immutable release without changing the target.
func (s DeploymentService) PreflightDesiredRelease(ctx context.Context, envID identity.EnvironmentID, desired config.DesiredRelease,
	authorize func(config.Target) error) error {
	if authorize == nil {
		return ErrPolicyRefused
	}
	env, err := s.repos.Environments().Get(ctx, envID)
	if err != nil {
		return err
	}
	rel, err := s.repos.Releases().Get(ctx, desired.ReleaseID)
	if err != nil {
		return err
	}
	strategy := desired.Strategy
	if strategy == "" {
		strategy = deployment.StrategyRolling
	}
	cfg, artifact, err := s.releaseConfig(ctx, env, rel, strategy)
	if err != nil {
		return err
	}
	if err := authorize(cfg.Spec.Target); err != nil {
		return err
	}
	if _, _, err := bindDatabaseHooks(cfg, rel.Database); err != nil {
		return err
	}
	if desired.ActivateAfterDeployment != "" {
		ready, err := s.watchSchedulePromoted(ctx, env.ID, desired, cfg.Spec.Target.Ref)
		if err != nil || !ready {
			return err
		}
	}
	staged, err := s.loadStagedArtifact(ctx, artifact)
	if err != nil {
		return err
	}
	return s.Engine.PreflightRelease(ctx, cfg, staged)
}
