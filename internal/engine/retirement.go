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
	target := cfg.Spec.Target
	namespaceUID, _ := target.Spec["clusterNamespaceUID"].(string)
	if !active.Desired.ManifestArtifact || active.TargetRef != target.Ref || namespaceUID == "" {
		return kubernetes.ManifestRetirement{}, ErrUnsupported
	}
	current, err := manifestFromConfig(cfg, "")
	if err != nil {
		return kubernetes.ManifestRetirement{}, err
	}
	current.ManifestArtifact = true
	if err := validateArtifactRollback(current, active.Desired); err != nil {
		return kubernetes.ManifestRetirement{}, err
	}
	review, err := kubernetes.ReviewManifestRetirement(ctx, target, active.Desired.Rendered)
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
