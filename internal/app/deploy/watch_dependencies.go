package deploy

import (
	"context"
	"errors"
	"slices"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

// WithPromotedDependencies lets a watch operate only while its prerequisite
// targets are occupied by promoted v1 deployments. The usual target leases
// keep each prerequisite stable while the dependent is observed or repaired.
func (s DeploymentService) WithPromotedDependencies(ctx context.Context, envID identity.EnvironmentID, refs []string,
	authorize func(config.Target) error, observe func() error) (waitingOn string, err error) {
	if len(refs) == 0 {
		return "", observe()
	}
	if authorize == nil {
		return "", ErrPolicyRefused
	}
	env, err := s.repos.Environments().Get(ctx, envID)
	if err != nil {
		return "", err
	}
	if len(env.Targets) != 1 {
		return "", ErrUnsupportedPlan
	}
	ref, err := env.Targets[0].Config["ref"].Resolve(nil)
	if err != nil {
		return "", ErrUnsupportedPlan
	}
	if err := config.ValidateDependencies(ref, refs); err != nil {
		return "", err
	}
	refs = slices.Clone(refs)
	slices.Sort(refs)
	refs = slices.Compact(refs)
	var hold func([]string) error
	hold = func(pending []string) error {
		if len(pending) == 0 {
			return observe()
		}
		ref := pending[0]
		ready, err := s.promotedDependency(ctx, ref, authorize)
		if err != nil {
			return err
		}
		if !ready {
			waitingOn = ref
			return nil
		}
		locked := false
		err = s.Engine.WithTargetLease(ctx, ref, func() error {
			locked = true
			ready, err := s.promotedDependency(ctx, ref, authorize)
			if err != nil {
				return err
			}
			if !ready {
				waitingOn = ref
				return nil
			}
			return hold(pending[1:])
		})
		if !locked && errors.Is(err, engine.ErrTargetBusy) {
			waitingOn = ref
			return nil
		}
		return err
	}
	err = hold(refs)
	return waitingOn, err
}

func (s DeploymentService) promotedDependency(ctx context.Context, ref string, authorize func(config.Target) error) (bool, error) {
	current, present, err := s.Engine.LatestTargetRollout(ctx, ref)
	if err != nil || !present {
		return false, err
	}
	id, err := identity.ParsePlanID(current.ID)
	if err != nil {
		return false, nil
	}
	p, err := s.repos.Plans().Get(ctx, id)
	if err != nil {
		return false, err
	}
	if err := p.VerifyHash(); err != nil {
		return false, err
	}
	env, err := s.repos.Environments().Get(ctx, p.EnvironmentID)
	if err != nil {
		return false, err
	}
	target := config.Target{Ref: ref}
	bound := false
	if env.Revision == p.BaseRevision && len(env.Targets) == 1 {
		binding, err := env.Targets[0].Config["ref"].Resolve(nil)
		if err == nil && binding == ref {
			target.Env = EnvironmentStage(env)
			bound = true
		}
	}
	if err := authorize(target); err != nil {
		return false, err
	}
	if err := s.Engine.CheckTargetDeployable(ctx, ref); err != nil {
		if errors.Is(err, engine.ErrTargetRetired) {
			return false, nil
		}
		return false, err
	}
	return bound && current.Phase == rollout.PhasePromoted, nil
}
