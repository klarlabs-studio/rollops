package metrics

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type alertRule struct {
	Alert       string            `yaml:"alert"`
	Expr        string            `yaml:"expr"`
	Annotations map[string]string `yaml:"annotations"`
}

// shippedAlerts reads the PrometheusRule the deployment ships beside rollopsd.
func shippedAlerts(t *testing.T) map[string]alertRule {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/kubernetes/rollopsd-monitoring.yaml")
	if err != nil {
		t.Fatal(err)
	}
	rules := map[string]alertRule{}
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	for {
		var doc struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Groups []struct {
					Rules []alertRule `yaml:"rules"`
				} `yaml:"groups"`
			} `yaml:"spec"`
		}
		if err := dec.Decode(&doc); err != nil {
			break
		}
		if doc.Kind != "PrometheusRule" {
			continue
		}
		for _, g := range doc.Spec.Groups {
			for _, r := range g.Rules {
				rules[r.Alert] = r
			}
		}
	}
	if len(rules) == 0 {
		t.Fatal("no alert rules found in rollopsd-monitoring.yaml")
	}
	return rules
}

// An alert on a metric rollopsd does not expose is silent forever.
func TestShippedAlertsUseExposedMetrics(t *testing.T) {
	m := New()
	m.SetTargetFailing("t", false)
	m.SetImageAutomationFailing("d", false)
	m.SetUnobservedTargets([]string{"t"})
	m.CountReconcile("insync")
	m.IncOutcome("promoted")
	exposed := scrape(t, m)
	name := regexp.MustCompile(`rollops_[a-z_]+`)
	for alert, r := range shippedAlerts(t) {
		for _, metric := range name.FindAllString(r.Expr, -1) {
			if !strings.Contains(exposed, "\n"+metric) && !strings.HasPrefix(exposed, metric) {
				t.Errorf("alert %s uses %s, which rollopsd does not expose", alert, metric)
			}
		}
	}
}

// #397: "reconciles are failing" did not say which target or why. The alerts
// on the failing gauges name what fails.
func TestShippedAlertsNameTheFailingTarget(t *testing.T) {
	rules := shippedAlerts(t)
	for alert, want := range map[string]struct{ metric, label string }{
		"RollopsTargetFailing":          {"rollops_target_failing", "{{ $labels.target }}"},
		"RollopsImageAutomationFailing": {"rollops_image_automation_failing", "{{ $labels.declaration }}"},
		"RollopsTargetUnobserved":       {"rollops_target_unobserved", "{{ $labels.target }}"},
	} {
		r, ok := rules[alert]
		if !ok {
			t.Errorf("alert %s is missing", alert)
			continue
		}
		if !strings.Contains(r.Expr, want.metric) {
			t.Errorf("alert %s expr %q does not use %s", alert, r.Expr, want.metric)
		}
		if !strings.Contains(r.Annotations["summary"], want.label) {
			t.Errorf("alert %s summary %q does not name %s", alert, r.Annotations["summary"], want.label)
		}
	}
}
