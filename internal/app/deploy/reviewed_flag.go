package deploy

import (
	"encoding/json"
	"fmt"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/featureflags"
	"go.klarlabs.de/rollops/pkg/plugin"
)

const (
	featureFlagExposurePath     = "featureFlag.exposure"
	featureFlagRegistrationPath = "featureFlag.registration"
)

func featureFlagChanges(review featureflags.Review) ([]plan.Change, error) {
	baseline, err := json.Marshal(review.Baseline)
	if err != nil {
		return nil, err
	}
	return []plan.Change{
		{Path: "featureFlag.provider", To: review.Control.Provider},
		{Path: "featureFlag.key", To: review.Control.Key},
		{Path: "featureFlag.environment", To: review.Control.Environment},
		{Path: featureFlagRegistrationPath, To: review.Registration},
		{Path: featureFlagExposurePath, From: string(baseline), To: string(review.Control.At)},
	}, nil
}

func readReviewedFlag(changes []plan.Change, env environment.Environment, targetRef string) (*featureflags.Review, []plan.Change, error) {
	flag := env.Targets[0].FeatureFlag
	if flag == (deployment.FeatureFlag{}) {
		return nil, nil, nil
	}
	var baseline plugin.FlagSnapshot
	var registration string
	for _, change := range changes {
		switch change.Path {
		case featureFlagExposurePath:
			if json.Unmarshal([]byte(change.From), &baseline) != nil {
				return nil, nil, plan.ErrPlanStale
			}
		case featureFlagRegistrationPath:
			registration = change.To
		}
	}
	if err := baseline.Validate(); err != nil {
		return nil, nil, plan.ErrPlanStale
	}
	_, d, err := config.ResolveReviewedFlag(flag, env.ID, targetRef)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", plan.ErrPlanStale, err)
	}
	if registration != d.String() {
		return nil, nil, plan.ErrPlanStale
	}
	review := &featureflags.Review{Control: flag, EnvironmentID: env.ID, Registration: d.String(), Baseline: baseline}
	expected, err := featureFlagChanges(*review)
	return review, expected, err
}
