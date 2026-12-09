//go:build integration

package integration

import (
	"context"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// A tiny always-ready Deployment (pause container — no real workload needed to
// exercise apply / annotate / observe / rollout-status).
const echoDeployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: echo
  namespace: rollops-it
spec:
  replicas: 1
  selector:
    matchLabels: {app: echo}
  template:
    metadata:
      labels: {app: echo}
    spec:
      containers:
        - name: pause
          image: registry.k8s.io/pause:3.9
`

func TestKubernetesTarget_Live(t *testing.T) {
	cluster := namedCluster(t)
	cluster.temporaryNamespace(t, "rollops-it")

	cfg := config.Target{
		Kind: "kubernetes",
		Ref:  "int/k8s",
		Spec: map[string]any{
			"context":   cluster.context,
			"namespace": "rollops-it",
			"resource":  "deployment/echo",
		},
	}
	tgt, err := kubernetes.New(cfg)
	if err != nil {
		t.Fatalf("new k8s target: %v", err)
	}
	ctx := context.Background()
	desired := targetv1.DesiredState{Kind: "kubernetes", Rendered: []byte(echoDeployment), Checksum: "k8s-live-v1"}
	req := targetv1.ApplyRequest{Desired: desired, IdempotencyKey: "deploy"}

	// Apply: kubectl apply + annotate the live resource with the checksum.
	res, err := tgt.Apply(ctx, req)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.Changed {
		t.Error("first apply should report changed")
	}

	// Observe reads the checksum annotation back from the LIVE cluster (rich).
	fp, err := tgt.Inspect(ctx, targetv1.InspectRequest{FingerprintOnly: true})
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if fp.Fingerprint != "k8s-live-v1" {
		t.Errorf("live cluster observed %q, want k8s-live-v1", fp.Fingerprint)
	}

	// The same key replays the original semantic result.
	res2, err := tgt.Apply(ctx, req)
	if err != nil || res2.Changed != res.Changed {
		t.Fatalf("replay: %+v, %v, want Changed=%t", res2, err, res.Changed)
	}

	// Health: rollout status of the deployment.
	observed, err := tgt.Observe(ctx, targetv1.ObserveRequest{HealthOnly: true})
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	if hs := observed.Health; hs.State != targetv1.HealthHealthy {
		t.Logf("health = %v (%s) — acceptable if rollout still progressing", hs.State, hs.Reason)
	}
}

const pruneNS = "rollops-prune-it"

func k8sTarget(t *testing.T, cluster kubeCluster) *targetv1.Bound {
	t.Helper()
	tgt, err := kubernetes.New(config.Target{
		Kind: "kubernetes", Ref: "int/prune",
		Spec: map[string]any{"context": cluster.context, "namespace": pruneNS, "resource": "deployment/web", "prune": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	return tgt
}

// TestKubernetesTarget_ApplyNeverPrunes_Live proves on a live cluster that
// apply deletes nothing, even with the legacy prune option set: a resource
// removed from desired stays until a reviewed retirement deletes it (#332;
// TestDogfood_GitToClusterRetirement covers that path).
func TestKubernetesTarget_ApplyNeverPrunes_Live(t *testing.T) {
	cluster := namedCluster(t)
	cluster.temporaryNamespace(t, pruneNS)
	ctx := context.Background()
	tgt := k8sTarget(t, cluster)

	withCM := `apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: ` + pruneNS + `}
spec:
  replicas: 1
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      containers: [{name: pause, image: registry.k8s.io/pause:3.9}]
---
apiVersion: v1
kind: ConfigMap
metadata: {name: extra, namespace: ` + pruneNS + `}
data: {x: "1"}
`
	withoutCM := `apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: ` + pruneNS + `}
spec:
  replicas: 1
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      containers: [{name: pause, image: registry.k8s.io/pause:3.9}]
`
	if _, err := tgt.Apply(ctx, targetv1.ApplyRequest{Desired: targetv1.DesiredState{Kind: "kubernetes", Rendered: []byte(withCM), Checksum: "v1"}, IdempotencyKey: "with-configmap"}); err != nil {
		t.Fatalf("apply with cm: %v", err)
	}
	if out, _ := cluster.kubectl(ctx, "get", "configmap", "extra", "-n", pruneNS, "-o", "name"); out == "" {
		t.Fatal("configmap should exist after first apply")
	}

	// Remove the configmap from desired: apply must leave it in place.
	if _, err := tgt.Apply(ctx, targetv1.ApplyRequest{Desired: targetv1.DesiredState{Kind: "kubernetes", Rendered: []byte(withoutCM), Checksum: "v2"}, IdempotencyKey: "without-configmap"}); err != nil {
		t.Fatalf("apply without cm: %v", err)
	}
	if out, err := cluster.kubectl(ctx, "get", "configmap", "extra", "-n", pruneNS, "-o", "name"); err != nil || out == "" {
		t.Errorf("apply deleted the configmap removed from desired (out %q, err %v); deletion needs a reviewed retirement", out, err)
	}
}
