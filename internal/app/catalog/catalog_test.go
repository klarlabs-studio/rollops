package catalog_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/app/catalog"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/store/memory"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

func adoptedDeployment(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "target", "kubernetes", "testdata", "inline-deployment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// sidecarDeployment is the Deployment of the workload-file fixture: a named
// container beside a pinned init container and a pinned sidecar (ADR-0012).
func sidecarDeployment(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "target", "kubernetes", "testdata", "workload-file.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := kubernetes.SelectDeployment(raw, "shop", "deployment/api")
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

// A binding that planning would refuse must be refused when it is reviewed,
// not on every reconcile after it is stored.
func TestCreateEnvironmentChecksTheInlineKubernetesContract(t *testing.T) {
	manifest := adoptedDeployment(t)
	for _, tt := range []struct {
		name   string
		config map[string]value.Ref
		reason string
	}{
		{name: "an adopted Deployment", config: map[string]value.Ref{
			"ref": value.Literal("shop/prod/api"), "namespace": value.Literal("shop"),
			"resource": value.Literal("deployment/api"), "manifest": value.Literal(manifest),
		}},
		{name: "a manifest bundle binding without an inline manifest", config: map[string]value.Ref{
			"ref": value.Literal("shop/prod/api"), "namespace": value.Literal("shop"), "resource": value.Literal("deployment/api"),
		}},
		{name: "another workload", reason: "binding resource", config: map[string]value.Ref{
			"ref": value.Literal("shop/prod/api"), "namespace": value.Literal("shop"),
			"resource": value.Literal("deployment/web"), "manifest": value.Literal(manifest),
		}},
		{name: "a literal credential", reason: "SHOP_PASSWORD", config: map[string]value.Ref{
			"ref": value.Literal("shop/prod/api"), "namespace": value.Literal("shop"), "resource": value.Literal("deployment/api"),
			"manifest": value.Literal(strings.Replace(manifest, "            - {name: GOMEMLIMIT",
				"            - {name: SHOP_PASSWORD, value: hunter2}\n            - {name: GOMEMLIMIT", 1)),
		}},
		{name: "a named container beside an init container and a sidecar", config: map[string]value.Ref{
			"ref": value.Literal("shop/prod/api"), "namespace": value.Literal("shop"), "resource": value.Literal("deployment/api"),
			"manifest": value.Literal(sidecarDeployment(t)), "container": value.Literal("api"),
		}},
		{name: "a sidecar without a named container", reason: "init containers", config: map[string]value.Ref{
			"ref": value.Literal("shop/prod/api"), "namespace": value.Literal("shop"), "resource": value.Literal("deployment/api"),
			"manifest": value.Literal(sidecarDeployment(t)),
		}},
		{name: "a container held in a Secret", reason: "literal", config: map[string]value.Ref{
			"ref": value.Literal("shop/prod/api"), "namespace": value.Literal("shop"), "resource": value.Literal("deployment/api"),
			"manifest": value.Literal(sidecarDeployment(t)), "container": value.Secret("api-container"),
		}},
		{name: "a manifest held in a Secret", reason: "literal", config: map[string]value.Ref{
			"ref": value.Literal("shop/prod/api"), "namespace": value.Literal("shop"),
			"resource": value.Literal("deployment/api"), "manifest": value.Secret("api-manifest"),
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			cat := catalog.New(memory.New())
			by := identity.Principal{ID: "operator", Type: identity.PrincipalHuman}
			p, err := cat.CreateProject(ctx, by, project.Project{Name: "shop"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = cat.CreateEnvironment(ctx, by, environment.Environment{
				ProjectID: p.ID, Name: "production", Kind: environment.KindProduction,
				Targets: []environment.TargetBinding{{Name: "api", Driver: "kubernetes", Config: tt.config}},
			})
			if tt.reason == "" {
				if err != nil {
					t.Fatalf("binding refused: %v", err)
				}
				return
			}
			if !errors.Is(err, catalog.ErrInvalid) || !strings.Contains(err.Error(), tt.reason) {
				t.Fatalf("err = %v, want an invalid binding mentioning %q", err, tt.reason)
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Fatalf("refusal echoes a credential: %v", err)
			}
		})
	}
}
