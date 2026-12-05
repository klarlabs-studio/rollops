package verification

import (
	"errors"
	"strings"
	"time"
)

// PrometheusMetric names a PromQL query and an optional series reduction.
type PrometheusMetric struct {
	Name        string
	Query       string
	Aggregation string
}

// PrometheusCheck is a bounded verification window against the operator's
// Prometheus endpoint. Check authors supply queries and a CEL condition.
type PrometheusCheck struct {
	Metrics      []PrometheusMetric
	Condition    string
	Interval     time.Duration
	Count        int
	FailureLimit int
}

// Validate checks the declared window and descriptor size.
func (p PrometheusCheck) Validate() error {
	if len(p.Metrics) == 0 || len(p.Metrics) > 8 || strings.TrimSpace(p.Condition) == "" || len(p.Condition) > 4096 {
		return errors.New("verification: invalid Prometheus metrics or condition")
	}
	if p.Count < 0 || p.Count > 10 || p.FailureLimit < 0 || p.FailureLimit >= max(1, p.Count) ||
		p.Interval < 0 || p.Interval > 30*time.Second || p.Interval*time.Duration(max(0, p.Count-1)) > 30*time.Second {
		return errors.New("verification: invalid Prometheus sampling window")
	}
	names := make(map[string]bool, len(p.Metrics))
	for _, metric := range p.Metrics {
		if strings.TrimSpace(metric.Name) == "" || len(metric.Name) > 64 || names[metric.Name] ||
			strings.TrimSpace(metric.Query) == "" || len(metric.Query) > 4096 {
			return errors.New("verification: invalid Prometheus metric")
		}
		names[metric.Name] = true
	}
	return nil
}
