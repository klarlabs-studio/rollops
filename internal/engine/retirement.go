package engine

import (
	"context"
	"errors"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

// ReviewReleaseRetirement verifies the saved manifest against its digest and
// destination before passing its inventory to Kubernetes. The caller holds the
// target lease and has checked scope and the active deployment.
func (e *Engine) ReviewReleaseRetirement(ctx context.Context, cfg *config.Config, active rollout.Rollout) (kubernetes.ManifestRetirement, error) {
	if err := validateRetirementRelease(cfg, active); err != nil {
		return kubernetes.ManifestRetirement{}, err
	}
	review, err := kubernetes.ReviewManifestRetirement(ctx, cfg.Spec.Target, active.Desired.Rendered)
	if ctx.Err() != nil {
		return kubernetes.ManifestRetirement{}, ctx.Err()
	}
	switch {
	case errors.Is(err, kubernetes.ErrPruneChanged), errors.Is(err, kubernetes.ErrPrunePending):
		return kubernetes.ManifestRetirement{}, errors.Join(ErrDeploymentState, err)
	case err != nil:
		return kubernetes.ManifestRetirement{}, errors.Join(ErrTargetUnavailable, errors.New("could not review Kubernetes workload retirement"))
	default:
		return review, nil
	}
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
	approved kubernetes.ManifestRetirement) error {
	if err := validateRetirementRelease(cfg, active); err != nil {
		return err
	}
	err := kubernetes.ApplyManifestRetirement(ctx, cfg.Spec.Target, active.Desired.Rendered, approved)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, kubernetes.ErrPruneChanged):
		return errors.Join(ErrDeploymentState, kubernetes.ErrPruneChanged)
	case errors.Is(err, kubernetes.ErrPrunePending):
		return errors.Join(ErrTargetUnavailable, kubernetes.ErrPrunePending)
	case err != nil:
		return errors.Join(ErrTargetUnavailable, errors.New("could not confirm Kubernetes workload retirement"))
	default:
		return nil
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
