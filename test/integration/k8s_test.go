//go:build integration

package integration

import (
	"context"
	"os/exec"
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

func kubeCtx(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl not available")
	}
	if out, err := exec.Command("kubectl", "config", "current-context").Output(); err != nil || len(out) == 0 {
		t.Skip("no kube context")
	}
	// Reachable cluster?
	if err := exec.Command("kubectl", "get", "ns").Run(); err != nil {
		t.Skip("cluster not reachable; start minikube")
	}
	out, _ := exec.Command("kubectl", "config", "current-context").Output()
	return string(out[:len(out)-1])
}

func TestKubernetesTarget_Live(t *testing.T) {
	ctxName := kubeCtx(t)
	// Namespace for the test (idempotent).
	_ = exec.Command("kubectl", "create", "namespace", "rollops-it").Run()
	t.Cleanup(func() { _ = exec.Command("kubectl", "delete", "namespace", "rollops-it", "--wait=false").Run() })

	cfg := config.Target{
		Kind: "kubernetes",
		Ref:  "int/k8s",
		Spec: map[string]any{
			"context":   ctxName,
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

func k8sTarget(t *testing.T) *targetv1.Bound {
	t.Helper()
	tgt, err := kubernetes.New(config.Target{
		Kind: "kubernetes", Ref: "int/prune",
		Spec: map[string]any{"context": "minikube", "namespace": pruneNS, "resource": "deployment/web", "prune": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	return tgt
}

// TestKubernetesTarget_Prune_Live proves GitOps pruning: a resource removed from
// desired is garbage-collected on the next apply.
func TestKubernetesTarget_Prune_Live(t *testing.T) {
	kubeCtx(t)
	_ = exec.Command("kubectl", "create", "namespace", pruneNS).Run()
	t.Cleanup(func() { _ = exec.Command("kubectl", "delete", "namespace", pruneNS, "--wait=false").Run() })
	ctx := context.Background()
	tgt := k8sTarget(t)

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
	if out, _ := kubectlGet("get", "configmap", "extra", "-n", pruneNS, "-o", "name"); out == "" {
		t.Fatal("configmap should exist after first apply")
	}

	// Remove the configmap from desired → prune deletes it.
	if _, err := tgt.Apply(ctx, targetv1.ApplyRequest{Desired: targetv1.DesiredState{Kind: "kubernetes", Rendered: []byte(withoutCM), Checksum: "v2"}, IdempotencyKey: "without-configmap"}); err != nil {
		t.Fatalf("apply without cm: %v", err)
	}
	if out, err := kubectlGet("get", "configmap", "extra", "-n", pruneNS, "-o", "name"); err == nil && out != "" {
		t.Errorf("configmap should have been pruned, still present: %q", out)
	}
}
