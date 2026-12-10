package kubernetes

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

type manifestProbe struct {
	HTTPGet *struct {
		Path   string `yaml:"path"`
		Port   any    `yaml:"port"`
		Scheme string `yaml:"scheme"`
	} `yaml:"httpGet"`
	InitialDelaySeconds int `yaml:"initialDelaySeconds"`
	PeriodSeconds       int `yaml:"periodSeconds"`
	FailureThreshold    int `yaml:"failureThreshold"`
}

// budget is how long the kubelet lets the probe fail before it acts: the
// initial delay plus failureThreshold periods (the kubelet defaults are a
// 10s period and 3 failures).
func (p manifestProbe) budget() time.Duration {
	period, failures := p.PeriodSeconds, p.FailureThreshold
	if period == 0 {
		period = 10
	}
	if failures == 0 {
		failures = 3
	}
	return time.Duration(p.InitialDelaySeconds+period*failures) * time.Second
}

// rollopsd does not listen until its store has passed PRAGMA integrity_check
// and every watched repository is cloned. On 2026-12-10 that took 54s (28s
// integrity check, 26s for 13 clones), and the first v1.2.3 container was
// killed by its liveness probe after 51s, mid-clone. Both phases grow: the
// check with the database, the clones with the watch list. A liveness probe
// must not judge a daemon that has not started, so a startup probe holds it
// off, with room for that growth, and liveness keeps its own budget for a
// daemon that has.
func TestRollopsdLivenessWaitsForStartup(t *testing.T) {
	const measuredStartup = 54 * time.Second
	c := rollopsdContainer(t)
	if c.StartupProbe == nil {
		t.Fatal("rollopsd has no startupProbe: liveness can kill it before it listens")
	}
	if c.LivenessProbe == nil {
		t.Fatal("rollopsd has no livenessProbe")
	}
	s, l := *c.StartupProbe, *c.LivenessProbe
	if s.HTTPGet == nil || l.HTTPGet == nil || *s.HTTPGet != *l.HTTPGet {
		t.Errorf("startupProbe probes %+v, livenessProbe %+v: startup must succeed on what liveness then checks", s.HTTPGet, l.HTTPGet)
	}
	if got, floor := s.budget(), 5*measuredStartup; got < floor {
		t.Errorf("startupProbe allows %s; want at least %s (5x the measured %s)", got, floor, measuredStartup)
	}
}

type manifestContainer struct {
	Name          string         `yaml:"name"`
	StartupProbe  *manifestProbe `yaml:"startupProbe"`
	LivenessProbe *manifestProbe `yaml:"livenessProbe"`
}

func rollopsdContainer(t *testing.T) manifestContainer {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "kubernetes", "rollopsd-deployment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []manifestContainer `yaml:"containers"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	for _, c := range d.Spec.Template.Spec.Containers {
		if c.Name == "rollopsd" {
			return c
		}
	}
	t.Fatal("no rollopsd container in rollopsd-deployment.yaml")
	return manifestContainer{}
}
