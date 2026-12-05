package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
)

// FlagProvidersEnv names the operator's registry of pinned flag plugins.
const FlagProvidersEnv = "ROLLOPS_FLAG_PROVIDERS"

// FlagProviderRegistration is a local executable and its required SHA-256 pin.
type FlagProviderRegistration struct {
	Path          string                 `json:"path"`
	SHA256        string                 `json:"sha256"`
	EnvironmentID identity.EnvironmentID `json:"environmentId"`
	TargetRef     string                 `json:"targetRef"`
	Flag          string                 `json:"flag"`
	Environment   string                 `json:"environment"`
}

// ResolveReviewedFlag resolves a flag without contacting its provider. Its
// digest binds a review to the flag coordinates, timing and executable pin.
func ResolveReviewedFlag(control deployment.FeatureFlag, environmentID identity.EnvironmentID, targetRef string) (FeatureFlags, digest.Digest, error) {
	if err := control.Validate(); err != nil {
		return FeatureFlags{}, digest.Digest{}, err
	}
	var registrations map[string]FlagProviderRegistration
	raw := os.Getenv(FlagProvidersEnv)
	if raw != "" && json.Unmarshal([]byte(raw), &registrations) != nil {
		return FeatureFlags{}, digest.Digest{}, errors.New("config: invalid flag provider registration")
	}
	entry, ok := registrations[control.Provider]
	if !ok {
		return FeatureFlags{}, digest.Digest{}, errors.New("config: flag provider is not registered")
	}
	if _, err := identity.ParseEnvironmentID(string(environmentID)); err != nil ||
		targetRef == "" || entry.EnvironmentID != environmentID || entry.TargetRef != targetRef ||
		entry.Flag != control.Key || entry.Environment != control.Environment {
		return FeatureFlags{}, digest.Digest{}, errors.New("config: flag provider registration does not authorize this binding")
	}
	if _, err := digest.Parse("sha256:" + entry.SHA256); err != nil || !filepath.IsAbs(entry.Path) {
		return FeatureFlags{}, digest.Digest{}, errors.New("config: flag provider requires an absolute path and SHA-256 pin")
	}
	reviewed, err := json.Marshal(struct {
		Control       deployment.FeatureFlag
		SHA256        string
		EnvironmentID identity.EnvironmentID
		TargetRef     string
	}{control, entry.SHA256, environmentID, targetRef})
	if err != nil {
		return FeatureFlags{}, digest.Digest{}, err
	}
	return FeatureFlags{
		Plugin: entry.Path, SHA256: entry.SHA256, Flag: control.Key,
		Environment: control.Environment, When: string(control.At),
	}, digest.Of(reviewed), nil
}
