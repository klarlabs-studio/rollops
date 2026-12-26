// Package metrics is Rollops' self-observability: the daemon exposes its own
// health and Prometheus-style metrics (reconcile latency, drift count, rollout
// outcomes) so operators can monitor Rollops itself — independent of the
// deferred target-observability seam.
package metrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds the daemon's own instruments on a private registry.
type Metrics struct {
	reg              *prometheus.Registry
	reconcileLatency prometheus.Histogram
	driftTotal       prometheus.Counter
	rolloutOutcomes  *prometheus.CounterVec
	reconcileTotal   *prometheus.CounterVec
	oldestInFlight   prometheus.Gauge
	targetFailing    *prometheus.GaugeVec
	imageFailing     *prometheus.GaugeVec
	unobserved       *prometheus.GaugeVec
}

// New builds the metric set on a fresh registry.
func New() *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		reg: reg,
		reconcileLatency: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "rollops_reconcile_latency_seconds",
			Help:    "Time spent in one reconcile tick across all watched repos.",
			Buckets: prometheus.DefBuckets,
		}),
		driftTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "rollops_drift_detected_total",
			Help: "Number of drift events detected.",
		}),
		rolloutOutcomes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rollops_rollout_outcomes_total",
			Help: "Rollout outcomes by result.",
		}, []string{"outcome"}),
		reconcileTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rollops_reconcile_total",
			Help: "Per-repo reconcile results by tick (insync, drift, reconciled, waiting_dependency, error).",
		}, []string{"result"}),
		oldestInFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "rollops_rollout_inflight_oldest_seconds",
			Help: "Age of the oldest target held in deploying or verifying (0 when none).",
		}),
		// One series per watched target or declaration: bounded by the
		// watch list, which is fixed for the life of the process.
		targetFailing: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "rollops_target_failing",
			Help: "1 while a watched target's last reconcile failed, 0 once it succeeds.",
		}, []string{"target"}),
		imageFailing: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "rollops_image_automation_failing",
			Help: "1 while a declaration's last image automation poll failed, 0 once one succeeds.",
		}, []string{"declaration"}),
		// Only the targets unobserved now have a series (replaced each tick).
		unobserved: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "rollops_target_unobserved",
			Help: "1 for a settled target that nothing has observed since it settled, past the expected window.",
		}, []string{"target"}),
	}
	reg.MustRegister(m.reconcileLatency, m.driftTotal, m.rolloutOutcomes, m.reconcileTotal, m.oldestInFlight,
		m.targetFailing, m.imageFailing, m.unobserved)
	return m
}

// Handler returns the Prometheus scrape handler.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}

// ObserveTick records how long one reconcile tick took.
func (m *Metrics) ObserveTick(d time.Duration) { m.reconcileLatency.Observe(d.Seconds()) }

// CountReconcile counts one repo's reconcile result in a tick.
func (m *Metrics) CountReconcile(result string) { m.reconcileTotal.WithLabelValues(result).Inc() }

// SetOldestInFlight reports the oldest rollout held mid-deploy, in seconds.
func (m *Metrics) SetOldestInFlight(seconds float64) { m.oldestInFlight.Set(seconds) }

// SetTargetFailing reports whether target's last reconcile failed.
func (m *Metrics) SetTargetFailing(target string, failing bool) {
	m.targetFailing.WithLabelValues(target).Set(boolGauge(failing))
}

// SetImageAutomationFailing reports whether declaration's last image
// automation poll failed.
func (m *Metrics) SetImageAutomationFailing(declaration string, failing bool) {
	m.imageFailing.WithLabelValues(declaration).Set(boolGauge(failing))
}

// ResetFailing drops every failing series, for a replica that lost the
// reconcile lease.
func (m *Metrics) ResetFailing() {
	m.targetFailing.Reset()
	m.imageFailing.Reset()
}

// SetUnobservedTargets replaces the set of unobserved targets.
func (m *Metrics) SetUnobservedTargets(targets []string) {
	m.unobserved.Reset()
	for _, target := range targets {
		m.unobserved.WithLabelValues(target).Set(1)
	}
}

func boolGauge(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// IncDrift counts a detected drift event.
func (m *Metrics) IncDrift() { m.driftTotal.Inc() }

// IncOutcome counts a rollout outcome (e.g. promoted, rolled-back, failed).
func (m *Metrics) IncOutcome(outcome string) {
	m.rolloutOutcomes.WithLabelValues(outcome).Inc()
}
