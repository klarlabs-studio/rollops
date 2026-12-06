package migrate

import (
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/verification"
)

// MetricProviderRequirement supplies the registry fields known at migration time.
// The operator adds the local executable path and the created environment ID.
type MetricProviderRequirement struct {
	Name      string `json:"name"`
	SHA256    string `json:"sha256"`
	TargetRef string `json:"targetRef"`
}

func translateMetricPluginCheck(a *config.Analysis, alias, targetRef string) (*verification.MetricPluginCheck, *MetricProviderRequirement) {
	if a == nil || a.Plugin == "" || a.Address != "" {
		return nil, nil
	}
	if _, err := digest.Parse("sha256:" + a.SHA256); err != nil {
		return nil, nil
	}
	window := analysisWindow(a)
	if window == nil {
		return nil, nil
	}
	check := verification.MetricPluginCheck{Provider: alias, MetricWindow: *window}
	if config.ValidateMetricPluginCheck(check) != nil {
		return nil, nil
	}
	return &check, &MetricProviderRequirement{Name: alias, SHA256: a.SHA256, TargetRef: targetRef}
}
