package engine

import (
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/rollout"
)

func TestApply_RejectsUnreviewedTrafficBeforeDeployment(t *testing.T) {
	fake := &fakeTarget{}
	e, _ := newEngine(t, fake)
	cfg := loadConfig(t)
	cfg.Spec.Strategy.Type = "rolling"
	cfg.Spec.TrafficRouting = &config.TrafficRouting{Provider: "gateway", Route: "app-route",
		Namespace: "prod", StableService: "app-stable", CanaryService: "app-canary"}
	r, err := e.Apply(t.Context(), ApplyRequest{Config: cfg, Initiator: rollout.Identity{Kind: "human", Name: "operator"}})
	if r != nil || len(fake.applied) != 0 || !errors.Is(err, ErrDeploymentState) ||
		!strings.Contains(err.Error(), "rollops migrate config") {
		t.Fatalf("unreviewed route touched the target or did not report migration: rollout=%v applies=%d err=%v",
			r != nil, len(fake.applied), err)
	}
}
