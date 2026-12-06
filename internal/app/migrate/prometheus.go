package migrate

import (
	"time"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/verification"
)

func translatePrometheusCheck(a *config.Analysis, operatorEndpoint string) *verification.PrometheusCheck {
	if a == nil || a.Provider != "prometheus" || a.Plugin != "" || a.SHA256 != "" {
		return nil
	}
	old, err := config.PrometheusEndpoint(a.Address)
	if err != nil {
		return nil
	}
	configured, err := config.PrometheusEndpoint(operatorEndpoint)
	if err != nil || old != configured {
		return nil
	}
	check := analysisWindow(a)
	if check == nil || config.ValidatePrometheusCheck(*check) != nil {
		return nil
	}
	return check
}

func analysisWindow(a *config.Analysis) *verification.MetricWindow {
	interval, err := time.ParseDuration(a.Interval)
	if err != nil && a.Interval != "" {
		return nil
	}
	check := verification.MetricWindow{
		Condition: a.Condition, Interval: interval, Count: a.Count, FailureLimit: a.FailureLimit,
	}
	for _, m := range a.Metrics {
		check.Metrics = append(check.Metrics, verification.PrometheusMetric{Name: m.Name, Query: m.Query, Aggregation: m.Aggregation})
	}
	return &check
}
