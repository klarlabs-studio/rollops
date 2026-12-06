package engine

import (
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/rollout"
)

const canaryFlagYAML = `
apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata:
  name: demo
spec:
  target:
    kind: fake
    ref: demo/prod/app
    criticality: medium
    spec: {x: 1}
  strategy:
    type: canary
    steps:
      - weight: 25
      - weight: 100
  featureFlags:
    plugin: /unused/in/test
    sha256: deadbeef
    flag: checkout
    environment: prod
    when: both
`

func TestApply_RequiresReviewedFeatureFlag(t *testing.T) {
	fake := &fakeTarget{}
	e, db := newEngine(t, fake)
	cfg, err := config.Load([]byte(canaryFlagYAML))
	if err != nil {
		t.Fatal(err)
	}
	for _, planned := range []bool{false, true} {
		result, err := e.Apply(t.Context(), ApplyRequest{
			Config: cfg, Planned: planned, Initiator: rollout.Identity{Kind: "human", Name: "operator"},
		})
		if err == nil || !strings.Contains(err.Error(), "rollops migrate config") || result != nil {
			t.Fatalf("planned=%t: rollout = %v, error = %v", planned, result, err)
		}
	}
	history, err := db.History(t.Context(), cfg.Spec.Target.Ref)
	if err != nil || len(history) != 0 || len(fake.applied) != 0 {
		t.Fatalf("unreviewed flag touched state: %d history rows, %d target applies, error %v",
			len(history), len(fake.applied), err)
	}
}
