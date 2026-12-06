package engine

import (
	"context"
	"errors"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/rollout"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// ReviewReleaseRetirement verifies the saved manifest against its digest and
// destination before passing its inventory to Kubernetes. The caller holds the
// target lease and has checked scope and the active deployment.
func (e *Engine) ReviewReleaseRetirement(ctx context.Context, cfg *config.Config, active rollout.Rollout) (targetv1.RetirementReview, error) {
	if err := validateRetirementRelease(cfg, active); err != nil {
		return targetv1.RetirementReview{}, err
	}
	bound, err := e.build(ctx, cfg.Spec.Target)
	if err != nil {
		return targetv1.RetirementReview{}, retirementFailure(ctx, err)
	}
	defer closeTarget(bound)
	review, err := bound.ReviewRetirement(ctx, desiredOf(active.Desired))
	return review, retirementFailure(ctx, err)
}

// WithRetirementLease bounds review and removal to a single lease interval.
func (e *Engine) WithRetirementLease(ctx context.Context, ref string, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, e.leaseTTL/2)
	defer cancel()
	return e.WithTargetLease(ctx, ref, func() error { return fn(ctx) })
}

// ApplyReleaseRetirement uses the original binding and rendered snapshot. Its
// caller has already authorized the exact plan, persisted intent and acquired
// the retirement lease.
func (e *Engine) ApplyReleaseRetirement(ctx context.Context, cfg *config.Config, active rollout.Rollout,
	approved targetv1.RetirementReview) error {
	if err := validateRetirementRelease(cfg, active); err != nil {
		return err
	}
	bound, err := e.build(ctx, cfg.Spec.Target)
	if err != nil {
		return retirementFailure(ctx, err)
	}
	defer closeTarget(bound)
	return retirementFailure(ctx, bound.Retire(ctx, targetv1.RetirementRequest{
		Desired: desiredOf(active.Desired), Approved: approved,
	}))
}

func retirementFailure(ctx context.Context, err error) error {
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err == nil:
		return nil
	}
	switch targetv1.KindOf(err) {
	case targetv1.KindUnsupported:
		return ErrUnsupported
	case targetv1.KindConflict, targetv1.KindInvalid:
		return ErrDeploymentState
	default:
		return errors.Join(ErrTargetUnavailable, errors.New("could not confirm workload retirement"))
	}
}

func validateRetirementRelease(cfg *config.Config, active rollout.Rollout) error {
	target := cfg.Spec.Target
	namespaceUID, _ := target.Spec["clusterNamespaceUID"].(string)
	if !active.Desired.ManifestArtifact || active.TargetRef != target.Ref || namespaceUID == "" {
		return ErrUnsupported
	}
	current, err := manifestFromConfig(cfg, "")
	if err != nil {
		return err
	}
	current.ManifestArtifact = true
	if err := validateArtifactRollback(current, active.Desired); err != nil {
		return err
	}
	return nil
}
