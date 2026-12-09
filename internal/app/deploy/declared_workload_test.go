package deploy

import (
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/value"
)

// ADR-0012 §5: a bundle release deploys its bundle (ADR-0007). An app can
// declare its workload while still on its cutover bundle release, so the
// bundle path plans past the declared manifest and container, and uses neither.
func TestBundleReleasesIgnoreADeclaredWorkload(t *testing.T) {
	binding := environment.TargetBinding{Name: "api", Driver: "kubernetes", Config: map[string]value.Ref{
		"ref": value.Literal("shop/prod/api"), "namespace": value.Literal("shop"), "resource": value.Literal("deployment/api"),
		"manifest": value.Literal("apiVersion: apps/v1\nkind: Deployment\n"), "container": value.Literal("api"),
	}}
	var cfg config.Config
	if err := manifestConfig(&cfg, binding, artifact.KindManifestBundle); err != nil {
		t.Fatalf("bundle release over a declared workload refused: %v", err)
	}
	for _, key := range []string{"manifest", "container", "image"} {
		if _, set := cfg.Spec.Target.Spec[key]; set {
			t.Errorf("bundle plan carries the declared %s", key)
		}
	}
}
