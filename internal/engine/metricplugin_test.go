package engine

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/rollout"
)

const analysisPluginYAML = `
apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata:
  name: analyzed
spec:
  target:
    kind: fake
    ref: analyzed/prod/api
    criticality: low
    spec:
      x: 1
  strategy:
    type: rolling
  rollback:
    auto: true
  analysis:
    provider: datadog
    plugin: /unused/in/test
    sha256: deadbeef
    metrics:
      - {name: errorRate, query: "avg:trace.errors{service:api}"}
    condition: "errorRate < 0.05"
    count: 2
    failureLimit: 1
`

func TestApply_RejectsUnreviewedMetricPluginBeforeDeployment(t *testing.T) {
	cfg, err := config.Load([]byte(analysisPluginYAML))
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeTarget{}
	e, _ := newEngine(t, fake)
	if _, err := e.Apply(context.Background(), ApplyRequest{Config: cfg}); !errors.Is(err, ErrDeploymentState) {
		t.Fatalf("unreviewed plugin apply error = %v", err)
	}
	if len(fake.applied) != 0 {
		t.Fatalf("workload applies = %d, want zero", len(fake.applied))
	}
}

func TestHistoricalMetricPlugin_RequiresReviewedDeployment(t *testing.T) {
	ctx := context.Background()
	fake := &fakeTarget{}
	e, db := newEngine(t, fake)
	cfg, err := config.Load([]byte(analysisPluginYAML))
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := json.Marshal(cfg.Spec.Analysis)
	if err != nil {
		t.Fatal(err)
	}
	r := rollout.Rollout{ID: "older-metric-rollout", TargetRef: cfg.Spec.Target.Ref,
		Phase: rollout.PhaseVerifying, Analysis: descriptor}
	if err := db.SaveRollout(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Verify(ctx, r.ID); !errors.Is(err, ErrDeploymentState) {
		t.Fatalf("historical plugin verification error = %v", err)
	}
	if _, err := e.Promote(ctx, r.ID, r.Initiator, true); !errors.Is(err, ErrDeploymentState) {
		t.Fatalf("historical plugin promotion error = %v", err)
	}
}
