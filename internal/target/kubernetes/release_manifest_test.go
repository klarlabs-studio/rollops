package kubernetes

import (
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/security"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func TestReleaseManifestScope(t *testing.T) {
	target, err := newTarget(config.Target{Ref: "checkout/dev/app", Spec: map[string]any{
		"namespace": "checkout", "resource": "deployment/app", "releaseManifest": true,
	}}, security.Confinement{})
	if err != nil {
		t.Fatal(err)
	}
	workload := "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: app, namespace: checkout}\nspec:\n  template:\n    spec:\n      containers:\n        - image: example.com/app@sha256:" + strings.Repeat("a", 64) + "\n"
	service := "---\napiVersion: v1\nkind: Service\nmetadata: {name: app}\n"
	for _, tc := range []struct {
		name, manifest string
		valid          bool
	}{
		{name: "workload and service", manifest: workload + service, valid: true},
		{name: "missing primary", manifest: service},
		{name: "other workload", manifest: strings.Replace(workload, "name: app", "name: other", 1)},
		{name: "other namespace", manifest: strings.Replace(workload, "namespace: checkout", "namespace: other", 1)},
		{name: "mutable image", manifest: strings.Replace(workload, "@sha256:"+strings.Repeat("a", 64), ":latest", 1)},
		{name: "mutable init image", manifest: workload + "      initContainers:\n        - image: example.com/init:latest\n"},
		{name: "secret resource", manifest: workload + "---\napiVersion: v1\nkind: Secret\nmetadata: {name: auth}\ndata: {credential: sensitive-marker}\n"},
		{name: "cluster role", manifest: workload + "---\napiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata: {name: role}\n"},
		{name: "list wrapper", manifest: workload + "---\napiVersion: v1\nkind: List\nitems: []\n"},
		{name: "duplicate resource", manifest: workload + "\n---\n" + workload},
		{name: "trailing invalid YAML", manifest: workload + "\n---\n[,]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := target.Plan(t.Context(), targetv1.PlanRequest{
				Mode: targetv1.PlanRenderOnly, Desired: targetv1.DesiredState{Kind: "kubernetes", Rendered: []byte(tc.manifest)},
			})
			if tc.valid {
				if err != nil || string(result.Rendered) != tc.manifest {
					t.Fatalf("plan failed to preserve the admitted bytes: %v", err)
				}
			} else if targetv1.KindOf(err) != targetv1.KindInvalid || strings.Contains(err.Error(), "sensitive-marker") {
				t.Fatalf("plan error = %v, want redacted invalid result", err)
			}
		})
	}
}
