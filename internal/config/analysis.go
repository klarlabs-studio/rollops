package config

import (
	"errors"
	"net/url"
	"strings"
	"time"

	"go.klarlabs.de/rollops/internal/analysis"
	"go.klarlabs.de/rollops/internal/domain/verification"
)

// PrometheusEndpointEnv names the operator setting for typed verification.
const PrometheusEndpointEnv = "ROLLOPS_PROMETHEUS_URL"

// PrometheusEndpoint normalizes a credential-free Prometheus base URL.
func PrometheusEndpoint(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || strings.ContainsAny(raw, "?#") {
		return "", errors.New("verification: expected a credential-free HTTP(S) Prometheus endpoint")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// ValidatePrometheusCheck checks bounds, CEL and the declared aggregations.
func ValidatePrometheusCheck(check verification.PrometheusCheck) error {
	if err := check.Validate(); err != nil {
		return err
	}
	if _, err := analysis.New(nil, PrometheusAnalysis(check, "").Template()); err != nil {
		return errors.New("verification: invalid Prometheus condition or aggregation")
	}
	return nil
}

// PrometheusAnalysis converts a catalog check to the shared engine descriptor.
func PrometheusAnalysis(check verification.PrometheusCheck, address string) *Analysis {
	a := windowAnalysis(check)
	a.Provider, a.Address = "prometheus", address
	return a
}

func windowAnalysis(check verification.MetricWindow) *Analysis {
	a := &Analysis{Condition: check.Condition,
		Interval: check.Interval.String(), Count: check.Count, FailureLimit: check.FailureLimit}
	for _, m := range check.Metrics {
		a.Metrics = append(a.Metrics, AnalysisMetric{Name: m.Name, Query: m.Query, Aggregation: m.Aggregation})
	}
	return a
}

// Template returns the shared analysis verifier input.
func (a *Analysis) Template() analysis.Template {
	interval, _ := time.ParseDuration(a.Interval)
	t := analysis.Template{Condition: a.Condition, Interval: interval, Count: a.Count, FailureLimit: a.FailureLimit}
	for _, m := range a.Metrics {
		t.Metrics = append(t.Metrics, analysis.Metric{Name: m.Name, Query: m.Query, Aggregation: m.Aggregation})
	}
	return t
}
