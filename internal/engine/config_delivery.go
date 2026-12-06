package engine

import (
	"fmt"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/rollout"
)

var errUnreviewedTraffic = fmt.Errorf("%w: traffic routing requires a reviewed v1 deployment; run rollops migrate config", ErrDeploymentState)

func requireReviewedDelivery(r rollout.Rollout, cfg *config.Config) error {
	if len(r.DeliveryFlag) > 0 || cfg != nil && cfg.Spec.FeatureFlags != nil {
		return errUnreviewedFeatureFlag
	}
	if len(r.DeliveryTraffic) > 0 || cfg != nil && cfg.Spec.TrafficRouting != nil {
		return errUnreviewedTraffic
	}
	return nil
}

// configDeliveryRecovery reports historical exposure that workload recovery cannot restore.
func configDeliveryRecovery(r rollout.Rollout) string {
	var note string
	if len(r.DeliveryFlag) > 0 {
		note = "feature flag requires separate recovery because the rollout has no reviewed flag baseline"
	}
	if len(r.DeliveryTraffic) > 0 {
		note = appendNote(note, "traffic route requires separate recovery because the rollout has no reviewed route baseline")
	}
	return note
}
