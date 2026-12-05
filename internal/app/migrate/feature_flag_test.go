package migrate_test

import (
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/app/migrate"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
)

func TestTranslateFeatureFlagRequiresExplicitReviewedProvider(t *testing.T) {
	cfg, opts := minimal(), options()
	cfg.Spec.Strategy.Type = "canary"
	cfg.Spec.FeatureFlags = &config.FeatureFlags{
		Plugin: "/private/flag-provider", SHA256: strings.Repeat("a", 64),
		Flag: "payments_v2", Environment: "prod",
	}
	unresolved, err := migrate.TranslateRolloutConfig(cfg, opts)
	if err != nil || len(unresolved.Losses) != 1 || unresolved.Losses[0].Field != "spec.featureFlags" || unresolved.Artifact != nil {
		t.Fatalf("unmapped feature flag: %+v, %v", unresolved, err)
	}

	opts.FeatureFlagProvider = "payments-prod"
	mapped, err := migrate.TranslateRolloutConfig(cfg, opts)
	if err != nil || len(mapped.Losses) != 0 || mapped.Artifact == nil {
		t.Fatalf("feature flag did not translate: %+v, %v", mapped, err)
	}
	requirement := mapped.FlagProvider
	if requirement == nil || requirement.Name != opts.FeatureFlagProvider || requirement.SHA256 != cfg.Spec.FeatureFlags.SHA256 ||
		requirement.TargetRef != cfg.Spec.Target.Ref || requirement.Flag != cfg.Spec.FeatureFlags.Flag || requirement.Environment != cfg.Spec.FeatureFlags.Environment {
		t.Fatalf("registration requirements: %+v", requirement)
	}
	if got := mapped.Environments[0].Targets[0].FeatureFlag; got != (deployment.FeatureFlag{
		Provider: opts.FeatureFlagProvider, Key: "payments_v2", Environment: "prod", At: deployment.FlagAtBoth,
	}) {
		t.Fatalf("feature flag intent: %+v", got)
	}
}
