package config

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
)

func TestReviewedFlagRegistrationPinsProviderWithoutPersistingItsPath(t *testing.T) {
	control := deployment.FeatureFlag{Provider: "flags", Key: "checkout_v2", Environment: "prod", At: deployment.FlagAtBoth}
	const target = "shop/prod/app"
	const environmentID identity.EnvironmentID = "env_01907653-9200-709b-9163-a929465f14e6"
	registration := FlagProviderRegistration{
		Path: filepath.Join(t.TempDir(), "private-path", "flag-plugin"), SHA256: strings.Repeat("a", 64),
		EnvironmentID: environmentID, TargetRef: target, Flag: control.Key, Environment: control.Environment,
	}
	setRegistry := func() {
		t.Helper()
		value, err := json.Marshal(map[string]FlagProviderRegistration{"flags": registration})
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(FlagProvidersEnv, string(value))
	}
	setRegistry()
	cfg, firstDigest, err := ResolveReviewedFlag(control, environmentID, target)
	if err != nil || cfg.Plugin != registration.Path || cfg.SHA256 != registration.SHA256 || cfg.Flag != control.Key || firstDigest.IsZero() {
		t.Fatalf("resolved configuration = %+v, digest = %s, error = %v", cfg, firstDigest, err)
	}
	registration.Path = filepath.Join(t.TempDir(), "moved-plugin")
	setRegistry()
	if _, next, err := ResolveReviewedFlag(control, environmentID, target); err != nil || firstDigest != next {
		t.Fatalf("moving the pinned binary changed intent: digest = %s, error = %v", next, err)
	}
	registration.SHA256 = strings.Repeat("b", 64)
	setRegistry()
	if _, next, err := ResolveReviewedFlag(control, environmentID, target); err != nil || firstDigest == next {
		t.Fatalf("replacing the pinned binary kept the review: digest = %s, error = %v", next, err)
	}
	if _, _, err := ResolveReviewedFlag(control, environmentID, "other/prod/app"); err == nil {
		t.Fatal("a different target could use the operator's flag registration")
	}
	if _, _, err := ResolveReviewedFlag(control, "env_01907653-9200-709b-9163-a929465f14e7", target); err == nil {
		t.Fatal("a different rollout environment could borrow a registered target reference")
	}
	crossEnvironment := control
	crossEnvironment.Environment = "staging"
	if _, _, err := ResolveReviewedFlag(crossEnvironment, environmentID, target); err == nil {
		t.Fatal("a target could use the registration to change an unapproved flag environment")
	}
	registration.Path = "flag-plugin"
	setRegistry()
	if _, _, err := ResolveReviewedFlag(control, environmentID, target); err == nil {
		t.Fatal("provider executable was allowed to resolve against the working directory")
	}
}
