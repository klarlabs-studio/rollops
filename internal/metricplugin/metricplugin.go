// Package metricplugin launches a metricprovider-capability plugin and adapts it
// to analysis.MetricsProvider, so rollout analysis can run against any metrics
// backend (Datadog, CloudWatch, a custom service) shipped as a sha256-pinned
// plugin — not only the built-in Prometheus provider. It lives apart from
// internal/analysis because internal/config depends on analysis; this package
// depends on both.
package metricplugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"go.klarlabs.de/rollops/internal/analysis"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/pluginhost"
	pub "go.klarlabs.de/rollops/pkg/plugin"
)

// provider drives a metricprovider plugin's query_metric tool. Satisfies
// analysis.MetricsProvider.
type provider struct {
	proc *pluginhost.Process
}

func (p *provider) Query(ctx context.Context, query string) (float64, error) {
	in, _ := json.Marshal(pub.MetricQuery{Query: query})
	out, err := p.proc.Client.Invoke(ctx, pub.CapabilityMetricProvider, pub.ToolQueryMetric, in)
	if err != nil {
		return 0, errors.New("analysis: metric query failed")
	}
	return decodeMetricValue(out)
}

func decodeMetricValue(out []byte) (float64, error) {
	var result struct {
		Value *float64 `json:"value"`
	}
	if err := json.Unmarshal(out, &result); err != nil || result.Value == nil {
		return 0, errors.New("analysis: expected a numeric metric result")
	}
	return *result.Value, nil
}

// Close tears the metric-provider plugin subprocess down.
func (p *provider) Close() error { return p.proc.Close() }

// Build launches the configured metricprovider plugin and returns a
// MetricsProvider backed by it. The caller must Close the returned provider when
// done. The binary is sha256-verified and its manifest validated against the
// plugin safety policy, and must declare the "metricprovider" capability.
func Build(ctx context.Context, cfg *config.Analysis) (analysis.MetricsProvider, error) {
	if cfg == nil {
		return nil, fmt.Errorf("analysis: nil config")
	}
	real, err := filepath.EvalSymlinks(cfg.Plugin)
	if err != nil {
		return nil, fmt.Errorf("analysis: resolve plugin: %w", err)
	}
	if err := pluginhost.VerifyArtifact(real, cfg.SHA256); err != nil {
		return nil, fmt.Errorf("analysis: %w", err)
	}
	policy := pluginhost.DefaultPolicy()
	proc, err := pluginhost.Launch(ctx, real, policy.AllowedEnvVars)
	if err != nil {
		return nil, fmt.Errorf("analysis: %w", err)
	}
	mctx, cancel := context.WithTimeout(ctx, pluginhost.ManifestTimeout)
	m, err := proc.Client.Manifest(mctx)
	cancel()
	if err != nil {
		_ = proc.Close()
		return nil, fmt.Errorf("analysis: %w", err)
	}
	if err := policy.Validate(m); err != nil {
		_ = proc.Close()
		return nil, fmt.Errorf("analysis: %w", err)
	}
	if !declaresMetricQuery(m) {
		_ = proc.Close()
		return nil, errors.New("analysis: metric plugin must declare one read-only query_metric tool")
	}
	return &provider{proc: proc}, nil
}

func declaresMetricQuery(manifest pub.Manifest) bool {
	queries := 0
	for _, capability := range manifest.Capabilities {
		if capability.Name != pub.CapabilityMetricProvider {
			continue
		}
		for _, tool := range capability.Tools {
			if tool.Name == pub.ToolQueryMetric {
				if tool.Mutating || (tool.RiskClass != "" && tool.RiskClass != pub.RiskPassive) {
					return false
				}
				queries++
			}
		}
	}
	return queries == 1
}
