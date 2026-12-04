package kubernetes

import (
	"context"
	"errors"
	"strings"
	"testing"

	targetv2 "go.klarlabs.de/rollops/pkg/target/v2"
)

type observationFailureCluster struct {
	fakeCluster
	failure error
}

func (c *observationFailureCluster) Healthy(context.Context) (bool, string, error) {
	return false, "", c.failure
}

func TestV2ObservationPreservesReadinessError(t *testing.T) {
	failure := errors.New("private upstream error")
	tgt := newWith(&observationFailureCluster{failure: failure})
	observation, err := tgt.Observe(t.Context(), targetv2.ObserveRequest{})
	if !errors.Is(err, failure) || observation.Health.State != targetv2.HealthUnknown {
		t.Fatalf("Observe = %+v, %v, want unknown health and the original error", observation, err)
	}
	if strings.Contains(err.Error(), failure.Error()) {
		t.Fatalf("Observe exposed the upstream error: %v", err)
	}
}

type countingCluster struct {
	fakeCluster
	probes int
	diffs  int
}

func (c *countingCluster) Healthy(ctx context.Context) (bool, string, error) {
	c.probes++
	return c.fakeCluster.Healthy(ctx)
}

func (c *countingCluster) Diff(ctx context.Context, manifest []byte) (string, error) {
	c.diffs++
	return c.fakeCluster.Diff(ctx, manifest)
}

func TestScopedKubernetesChecks(t *testing.T) {
	cluster := &countingCluster{}
	target := newWith(cluster)
	ctx := t.Context()
	if _, err := target.Inspect(ctx, targetv2.InspectRequest{FingerprintOnly: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := target.Plan(ctx, targetv2.PlanRequest{Desired: sample, Mode: targetv2.PlanRenderOnly}); err != nil {
		t.Fatal(err)
	}
	if cluster.probes != 0 || cluster.diffs != 0 || cluster.preflightN != 0 {
		t.Fatalf("fingerprint and render ran live checks: probes=%d diffs=%d admission=%d", cluster.probes, cluster.diffs, cluster.preflightN)
	}
	cluster.preflightErr = errors.New("Error from server (Forbidden): private admission detail")
	_, err := target.Plan(ctx, targetv2.PlanRequest{Desired: sample, Mode: targetv2.PlanPreflight})
	if targetv2.KindOf(err) != targetv2.KindDenied || !errors.Is(err, cluster.preflightErr) || cluster.diffs != 0 || cluster.preflightN != 1 {
		t.Fatalf("preflight = %v, diffs=%d, admission=%d", err, cluster.diffs, cluster.preflightN)
	}
}

func TestReplayRejectsDifferentBytesAtTheSameChecksum(t *testing.T) {
	cluster := &fakeCluster{}
	req := targetv2.ApplyRequest{Desired: sample, IdempotencyKey: key("digest")}
	if _, err := newWith(cluster).Apply(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	req.Desired.Rendered = []byte("apiVersion: v1\nkind: Service\n")
	if _, err := newWith(cluster).Apply(t.Context(), req); targetv2.KindOf(err) != targetv2.KindConflict {
		t.Fatalf("apply with changed rendered bytes = %v, want conflict", err)
	}
	if len(cluster.applied) != 1 {
		t.Fatalf("expected one apply, got %d", len(cluster.applied))
	}
}
