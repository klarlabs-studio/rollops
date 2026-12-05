package kubernetes

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/security"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func TestReleaseChartPlansAndValidatesRenderedManifest(t *testing.T) {
	target, err := newTarget(config.Target{Ref: "example/dev/app", Spec: map[string]any{
		"namespace": "checkout", "resource": "deployment/app", "releaseManifest": true, "chartRelease": "checkout",
	}}, security.Confinement{})
	if err != nil {
		t.Fatal(err)
	}
	chart := []byte("packaged chart fixture")
	rendered := "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: app, namespace: checkout}\nspec:\n  template:\n    spec:\n      containers:\n        - image: example.com/app@sha256:" + strings.Repeat("a", 64) + "\n"
	var archivePath string
	target.run = func(_ context.Context, executable string, stdin []byte, args ...string) (string, error) {
		if executable != "helm" || stdin != nil || len(args) != 5 || args[0] != "template" || args[1] != "checkout" || args[3] != "--namespace" || args[4] != "checkout" {
			t.Fatalf("unexpected render request: %s %v", executable, args)
		}
		archivePath = args[2]
		got, err := os.ReadFile(archivePath)
		if err != nil || !bytes.Equal(got, chart) {
			t.Fatalf("renderer did not receive the staged chart: %v", err)
		}
		return rendered, nil
	}
	res, err := target.Plan(t.Context(), targetv1.PlanRequest{
		Mode: targetv1.PlanRenderOnly, Desired: targetv1.DesiredState{Kind: "kubernetes", Spec: chart},
	})
	if err != nil || string(res.Rendered) != rendered {
		t.Fatalf("planning chart did not return the rendered workload: %v", err)
	}
	if _, err := os.Stat(archivePath); !os.IsNotExist(err) {
		t.Fatalf("temporary Helm archive remains after render: %v", err)
	}
	rendered = strings.ReplaceAll(rendered, "namespace: checkout", "namespace: other")
	_, err = target.Plan(t.Context(), targetv1.PlanRequest{
		Mode: targetv1.PlanRenderOnly, Desired: targetv1.DesiredState{Kind: "kubernetes", Spec: chart},
	})
	if targetv1.KindOf(err) != targetv1.KindInvalid {
		t.Fatalf("out-of-scope Helm output returned %v", err)
	}
}
