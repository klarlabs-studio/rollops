package engine

import (
	"context"
	"fmt"

	"go.klarlabs.de/rollops/internal/config"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// ReleaseDrift is a point-in-time comparison using provider-safe fingerprints.
type ReleaseDrift struct {
	Expected string
	Observed string
	Drifted  bool
}

// ObserveReleaseDrift compares live state against the declared release without
// saving a plan, updating the observation cache or mutating the target.
func (e *Engine) ObserveReleaseDrift(ctx context.Context, cfg *config.Config, staged *StagedArtifact) (ReleaseDrift, error) {
	desired, err := e.releaseManifest(cfg, rootFromContext(ctx), staged)
	if err != nil {
		return ReleaseDrift{}, err
	}
	tgt, err := e.build(ctx, cfg.Spec.Target)
	if err != nil {
		return ReleaseDrift{}, releaseObservationError(ctx, "bind target")
	}
	defer closeTarget(tgt)
	if err := e.stampReferencedChecksum(ctx, tgt, &desired, staged.isChart()); err != nil {
		return ReleaseDrift{}, releaseObservationError(ctx, "render desired release")
	}
	live, err := tgt.Inspect(ctx, targetv1.InspectRequest{FingerprintOnly: true})
	if err != nil {
		return ReleaseDrift{}, releaseObservationError(ctx, "inspect target")
	}
	result := ReleaseDrift{
		Expected: observedDigest(desired.Checksum),
		Observed: observedDigest(live.Fingerprint),
		Drifted:  live.Fingerprint != desired.Checksum,
	}
	if !result.Drifted && tgt.Can(targetv1.CapabilityDriftDetection) {
		drift, err := tgt.DetectDrift(WithRoot(ctx, desired.Root), targetv1.DriftRequest{Desired: desiredOf(desired)})
		if err != nil {
			return ReleaseDrift{}, releaseObservationError(ctx, "compare live state")
		}
		result.Drifted = drift.Drifted
	}
	if err := ctx.Err(); err != nil {
		return ReleaseDrift{}, err
	}
	return result, nil
}

func releaseObservationError(ctx context.Context, operation string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// The driver may include raw fingerprints or configuration in its diagnostics.
	return fmt.Errorf("release observation: %s: %w", operation, ErrTargetUnavailable)
}
