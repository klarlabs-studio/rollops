package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"go.klarlabs.de/rollops/internal/analysis"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/verification"
)

// MetricProvidersEnv names the operator's registry of pinned metrics plugins.
const MetricProvidersEnv = "ROLLOPS_METRIC_PROVIDERS"

type metricProviderRegistration struct {
	Path          string                 `json:"path"`
	SHA256        string                 `json:"sha256"`
	EnvironmentID identity.EnvironmentID `json:"environmentId"`
	TargetRef     string                 `json:"targetRef"`
}

// ValidateMetricPluginCheck checks the sampling window and compiles its CEL condition.
func ValidateMetricPluginCheck(check verification.MetricPluginCheck) error {
	if err := check.Validate(); err != nil {
		return err
	}
	if _, err := analysis.New(nil, windowAnalysis(check.MetricWindow).Template()); err != nil {
		return errors.New("verification: invalid metric plugin condition")
	}
	return nil
}

// ResolveMetricPluginCheck pins a check to its operator registration without launching the provider.
func ResolveMetricPluginCheck(check verification.MetricPluginCheck, envID identity.EnvironmentID, targetRef string) (*Analysis, digest.Digest, error) {
	var registrations map[string]metricProviderRegistration
	raw := os.Getenv(MetricProvidersEnv)
	if raw != "" && json.Unmarshal([]byte(raw), &registrations) != nil {
		return nil, digest.Digest{}, errors.New("config: invalid metric provider registration")
	}
	entry, ok := registrations[check.Provider]
	if !ok {
		return nil, digest.Digest{}, errors.New("config: metric provider is not registered")
	}
	if _, err := identity.ParseEnvironmentID(string(envID)); err != nil || targetRef == "" ||
		entry.EnvironmentID != envID || entry.TargetRef != targetRef {
		return nil, digest.Digest{}, errors.New("config: metric provider registration does not authorize this binding")
	}
	if _, err := digest.Parse("sha256:" + entry.SHA256); err != nil || !filepath.IsAbs(entry.Path) {
		return nil, digest.Digest{}, errors.New("config: metric provider requires an absolute path and SHA-256 pin")
	}
	a := windowAnalysis(check.MetricWindow)
	a.Provider, a.Plugin, a.SHA256 = check.Provider, entry.Path, entry.SHA256
	reviewed, err := json.Marshal(struct {
		Analysis    *Analysis
		Environment identity.EnvironmentID
		TargetRef   string
	}{a, envID, targetRef})
	if err != nil {
		return nil, digest.Digest{}, err
	}
	return a, digest.Of(reviewed), nil
}
