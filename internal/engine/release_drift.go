package engine

import (
	"context"
	"fmt"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/rollout"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// ReleaseDrift is a point-in-time comparison using provider-safe fingerprints.
type ReleaseDrift struct {
	Expected string
	Observed string
	Drifted  bool
}

// ObserveReleaseDrift compares live state against the declared release without
// saving a plan, updating the observation cache or mutating the target. Marker-only checks
// skip payload comparison even when the target supports it.
func (e *Engine) ObserveReleaseDrift(ctx context.Context, cfg *config.Config, staged *StagedArtifact, markerOnly bool) (ReleaseDrift, error) {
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
	if !result.Drifted && !markerOnly {
		result.Drifted, err = compareReleasePayload(ctx, tgt, desired)
		if err != nil {
			return ReleaseDrift{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return ReleaseDrift{}, err
	}
	return result, nil
}

// checkReviewedTarget runs under the target lease before admission.
func (e *Engine) checkReviewedTarget(ctx context.Context, target config.Target, desired rollout.Manifest, expected *Plan, catalog bool) (rollout.Fingerprint, error) {
	tgt, err := e.build(ctx, target)
	if err != nil {
		return rollout.Fingerprint{}, err
	}
	defer closeTarget(tgt)
	current, err := e.observeTarget(ctx, target.Ref, tgt)
	if err != nil {
		return rollout.Fingerprint{}, err
	}
	actual := current.Value
	if catalog {
		actual = observedDigest(actual)
	}
	if actual != expected.Current.Value {
		return rollout.Fingerprint{}, ErrPlanChanged
	}
	if catalog && current.Value == desired.Checksum {
		drifted, err := compareReleasePayload(ctx, tgt, desired)
		if err != nil {
			return rollout.Fingerprint{}, err
		}
		if drifted != expected.DriftAlert {
			return rollout.Fingerprint{}, ErrPlanChanged
		}
	}
	return current, nil
}

func compareReleasePayload(ctx context.Context, tgt *targetv1.Bound, desired rollout.Manifest) (bool, error) {
	if !tgt.Can(targetv1.CapabilityDriftDetection) {
		return false, nil
	}
	drift, err := tgt.DetectDrift(WithRoot(ctx, desired.Root), targetv1.DriftRequest{Desired: desiredOf(desired)})
	if err != nil {
		return false, releaseObservationError(ctx, "compare live state")
	}
	return drift.Drifted, ctx.Err()
}

func releaseObservationError(ctx context.Context, operation string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// The driver may include raw fingerprints or configuration in its diagnostics.
	return fmt.Errorf("release observation: %s: %w", operation, ErrTargetUnavailable)
}
