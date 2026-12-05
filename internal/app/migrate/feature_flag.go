package migrate

import (
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
)

// FlagProviderRequirement supplies the safe registry fields known before an
// environment is created. The operator adds the local path and environment ID.
type FlagProviderRequirement struct {
	Name        string `json:"name"`
	SHA256      string `json:"sha256"`
	TargetRef   string `json:"targetRef"`
	Flag        string `json:"flag"`
	Environment string `json:"environment"`
}

func translateFeatureFlag(flag *config.FeatureFlags, provider, targetRef string, strategy deployment.Strategy) (deployment.FeatureFlag, *FlagProviderRequirement) {
	if flag == nil || flag.Plugin == "" {
		return deployment.FeatureFlag{}, nil
	}
	control := deployment.FeatureFlag{Provider: provider, Key: flag.Flag, Environment: flag.Environment, At: deployment.FlagTiming(flag.When)}
	if control.At == "" {
		control.At = deployment.FlagAtBoth
	}
	if _, err := digest.Parse("sha256:" + flag.SHA256); err != nil || control.Validate() != nil ||
		(control.At != deployment.FlagAtPromote && strategy != deployment.StrategyCanary) {
		return deployment.FeatureFlag{}, nil
	}
	return control, &FlagProviderRequirement{
		Name: provider, SHA256: flag.SHA256, TargetRef: targetRef, Flag: flag.Flag, Environment: flag.Environment,
	}
}
