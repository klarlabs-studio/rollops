package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rr := httptest.NewRecorder()
	m.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("scrape status = %d", rr.Code)
	}
	return rr.Body.String()
}

func TestMetrics_RecordsAndExposes(t *testing.T) {
	m := New()
	m.IncDrift()
	m.IncDrift()
	m.IncOutcome("promoted")
	m.IncOutcome("rolled-back")
	m.ObserveTick(50 * time.Millisecond)
	m.CountReconcile("reconciled")
	m.SetOldestInFlight(5400)

	out := scrape(t, m)
	for _, want := range []string{
		"rollops_drift_detected_total 2",
		`rollops_rollout_outcomes_total{outcome="promoted"} 1`,
		`rollops_rollout_outcomes_total{outcome="rolled-back"} 1`,
		`rollops_reconcile_total{result="reconciled"} 1`,
		"rollops_reconcile_latency_seconds_count 1",
		"rollops_rollout_inflight_oldest_seconds 5400",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("scrape missing %q\n---\n%s", want, out)
		}
	}
}

// #397: the failing gauges carry the target and the declaration, so an alert
// can name them.
func TestMetrics_FailingGaugesNameTheirTarget(t *testing.T) {
	m := New()
	m.SetTargetFailing("shop", true)
	m.SetTargetFailing("blog", false)
	m.SetImageAutomationFailing("shop/.rollops/v1/api.json", true)

	out := scrape(t, m)
	for _, want := range []string{
		`rollops_target_failing{target="shop"} 1`,
		`rollops_target_failing{target="blog"} 0`,
		`rollops_image_automation_failing{declaration="shop/.rollops/v1/api.json"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("scrape missing %q\n---\n%s", want, out)
		}
	}
}

// A replica that loses the lease drops every failing series it set.
func TestMetrics_ResetFailingDropsEverySeries(t *testing.T) {
	m := New()
	m.SetTargetFailing("shop", true)
	m.SetImageAutomationFailing("shop/.rollops/v1/api.json", true)
	m.ResetFailing()
	out := scrape(t, m)
	for _, gone := range []string{`rollops_target_failing{`, `rollops_image_automation_failing{`} {
		if strings.Contains(out, gone) {
			t.Errorf("after ResetFailing the scrape still has %s\n---\n%s", gone, out)
		}
	}
}

// #353: only the targets unobserved now carry a series; one that has since
// been observed drops out, so an alert on it ends.
func TestMetrics_UnobservedTargetsReplaceTheLastSet(t *testing.T) {
	m := New()
	m.SetUnobservedTargets([]string{"shop/prod/api", "shop/prod/web"})
	m.SetUnobservedTargets([]string{"shop/prod/web"})
	out := scrape(t, m)
	if !strings.Contains(out, `rollops_target_unobserved{target="shop/prod/web"} 1`) {
		t.Errorf("scrape missing the unobserved target\n---\n%s", out)
	}
	if strings.Contains(out, `target="shop/prod/api"`) {
		t.Errorf("a target observed since still has a series\n---\n%s", out)
	}
}
