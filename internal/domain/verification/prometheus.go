package verification

import (
	"errors"
	"strings"
	"time"

	"go.klarlabs.de/rollops/internal/domain/name"
)

// Metric names a provider query and an optional series reduction.
type Metric struct {
	Name        string
	Query       string
	Aggregation string
}

// PrometheusMetric names a PromQL query and an optional series reduction.
type PrometheusMetric = Metric

// PrometheusCheck is a bounded verification window against the operator's
// Prometheus endpoint.
type PrometheusCheck = MetricWindow

// MetricWindow bounds sampling and evaluates a CEL condition over named queries.
type MetricWindow struct {
	Metrics      []Metric
	Condition    string
	Interval     time.Duration
	Count        int
	FailureLimit int
}

// Validate checks the declared window and descriptor size.
func (p MetricWindow) Validate() error {
	if len(p.Metrics) == 0 || len(p.Metrics) > 8 || strings.TrimSpace(p.Condition) == "" || len(p.Condition) > 4096 {
		return errors.New("verification: invalid metrics or condition")
	}
	if p.Count < 0 || p.Count > 10 || p.FailureLimit < 0 || p.FailureLimit >= max(1, p.Count) ||
		p.Interval < 0 || p.Interval > 30*time.Second || p.Interval*time.Duration(max(0, p.Count-1)) > 30*time.Second {
		return errors.New("verification: invalid sampling window")
	}
	names := make(map[string]bool, len(p.Metrics))
	for _, metric := range p.Metrics {
		if strings.TrimSpace(metric.Name) == "" || len(metric.Name) > 64 || names[metric.Name] ||
			strings.TrimSpace(metric.Query) == "" || len(metric.Query) > 4096 {
			return errors.New("verification: invalid metric")
		}
		names[metric.Name] = true
	}
	return nil
}

// MetricPluginCheck binds a scalar sampling window to an operator provider alias.
type MetricPluginCheck struct {
	Provider string
	MetricWindow
}

// Validate checks the alias, sampling bounds and scalar metric contract.
func (m MetricPluginCheck) Validate() error {
	if name.Validate("metric provider", m.Provider) != nil {
		return errors.New("verification: invalid metric provider alias")
	}
	if err := m.MetricWindow.Validate(); err != nil {
		return err
	}
	for _, metric := range m.Metrics {
		if metric.Aggregation != "" {
			return errors.New("verification: metric plugin queries must return scalars")
		}
	}
	return nil
}
