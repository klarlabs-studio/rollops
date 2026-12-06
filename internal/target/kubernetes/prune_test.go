package kubernetes

import (
	"bytes"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/security"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
	"gopkg.in/yaml.v3"
)

func TestKubernetesDeletionRequiresReviewedPrune(t *testing.T) {
	cfg := config.Target{Kind: "kubernetes", Ref: "demo/staging/api", Spec: map[string]any{
		"resource": "deployment/api", "namespace": "demo", "prune": true, "reapOnDelete": true,
	}}
	target, err := newTarget(cfg, security.Confinement{})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("SDK cannot retire an unregistered workload", func(t *testing.T) {
		bound := targetv1.NewBound(target, target.capabilities())
		if bound.Can(targetv1.CapabilityRetirement) {
			t.Fatal("an unregistered workload declared retirement")
		}
		if _, err := bound.ReviewRetirement(t.Context(), targetv1.DesiredState{}); targetv1.KindOf(err) != targetv1.KindUnsupported {
			t.Fatalf("retirement review returned %v", err)
		}
		if err := bound.Retire(t.Context(), targetv1.RetirementRequest{}); targetv1.KindOf(err) != targetv1.KindUnsupported {
			t.Fatalf("retirement returned %v", err)
		}
	})

	t.Run("SDK cannot delete by selector", func(t *testing.T) {
		bound := targetv1.NewBound(target, target.capabilities())
		if bound.Can(targetv1.CapabilityPrune) {
			t.Fatal("Kubernetes advertises unreviewed pruning")
		}
		if _, err := bound.Prune(t.Context(), targetv1.PruneRequest{}); targetv1.KindOf(err) != targetv1.KindUnsupported {
			t.Fatalf("unreviewed prune returned %v", err)
		}
	})
	t.Run("ordinary apply has no deletion flags", func(t *testing.T) {
		log := stubKubectl(t, "")
		manifest := []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: api\n")
		if err := target.cl.Apply(t.Context(), manifest, applyStamp{checksum: "test"}); err != nil {
			t.Fatal(err)
		}
		if got := loggedArgs(t, log); strings.Contains(got, "--prune") || strings.Contains(got, "--selector") {
			t.Fatalf("apply can delete unreviewed resources: %s", got)
		}
	})
}

func TestLabelValue(t *testing.T) {
	cases := map[string]string{
		"shop/prod/web":          "shop-prod-web",
		"Payments/Prod/API":      "payments-prod-api",
		"":                       "rollops",
		strings.Repeat("x", 100): strings.Repeat("x", 63),
	}
	for in, want := range cases {
		if got := labelValue(in); got != want {
			t.Errorf("labelValue(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLabelManifest_InjectsLabelEveryDoc(t *testing.T) {
	manifest := []byte(`apiVersion: v1
kind: Service
metadata:
  name: svc
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  labels:
    app: web
`)
	out, err := markManifest(manifest, "shop-web", "")
	if err != nil {
		t.Fatal(err)
	}

	dec := yaml.NewDecoder(bytes.NewReader(out))
	n := 0
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			break
		}
		if doc == nil {
			continue
		}
		n++
		meta := doc["metadata"].(map[string]any)
		labels := meta["labels"].(map[string]any)
		if labels[PruneLabel] != "shop-web" {
			t.Errorf("doc %d missing prune label: %v", n, labels)
		}
	}
	if n != 2 {
		t.Errorf("expected 2 docs, labeled %d", n)
	}
	// Existing labels are preserved.
	if !strings.Contains(string(out), "app: web") {
		t.Error("existing labels should be preserved")
	}
}

// Applying target metadata to an existing workload leaves its immutable
// selector and pod template intact.
func TestLabelManifest_LeavesSelectorAndPodTemplateAlone(t *testing.T) {
	const deploy = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  selector:
    matchLabels:
      app: api
  template:
    metadata:
      labels:
        app: api
    spec:
      containers:
        - name: api
          image: api:1
`
	out, err := markManifest([]byte(deploy), "demo-prod-app", "")
	if err != nil {
		t.Fatalf("markManifest: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	meta := doc["metadata"].(map[string]any)
	labels := meta["labels"].(map[string]any)
	if labels[PruneLabel] != "demo-prod-app" {
		t.Errorf("top-level metadata.labels missing the target label: %v", labels)
	}

	spec := doc["spec"].(map[string]any)

	// spec.selector is IMMUTABLE on a Deployment. Adding a key here would make
	// every subsequent apply fail on an existing workload.
	sel := spec["selector"].(map[string]any)["matchLabels"].(map[string]any)
	if _, found := sel[PruneLabel]; found {
		t.Errorf("label leaked into the immutable spec.selector: %v", sel)
	}

	// The pod template's labels feed the selector and changing them rolls every
	// pod. Adopting a running workload must not restart it.
	tmplLabels := spec["template"].(map[string]any)["metadata"].(map[string]any)["labels"].(map[string]any)
	if _, found := tmplLabels[PruneLabel]; found {
		t.Errorf("label leaked into spec.template.metadata.labels, which would roll the pods: %v", tmplLabels)
	}
}
