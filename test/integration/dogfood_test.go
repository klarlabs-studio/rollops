//go:build integration

package integration

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/catalog"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/provenance"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/reconcile"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	"go.klarlabs.de/rollops/internal/target"
)

const dogfoodManifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: rollops-dogfood-it
spec:
  replicas: 1
  selector:
    matchLabels: {app: web}
  template:
    metadata:
      labels: {app: web}
    spec:
      containers:
        - name: pause
          image: registry.k8s.io/pause
`

func gitInit(t *testing.T, dir, content string) {
	t.Helper()
	write := func(p, c string) {
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-b", "main")
	write(filepath.Join(dir, "rollops.yaml"), content)
	run("add", ".")
	run("commit", "-m", "dogfood")
}

func kubectlGet(args ...string) (string, error) {
	out, err := exec.Command("kubectl", args...).Output()
	return string(out), err
}

// TestDogfood_GitToClusterReconcile deploys an immutable release from Git,
// deletes its workload, and checks that v1 GitOps restores and promotes it.
func TestDogfood_GitToClusterReconcile(t *testing.T) {
	clusterContext := kubeCtx(t)
	ctx := t.Context()
	const ns = "rollops-dogfood-it"
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "kubectl", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("kubectl %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	run("create", "namespace", ns)
	t.Cleanup(func() {
		_ = exec.Command("kubectl", "delete", "namespace", ns, "--wait=false").Run()
	})
	namespaceUID := run("get", "namespace", ns, "-o", "jsonpath={.metadata.uid}")
	registry := filepath.Join(t.TempDir(), "clusters.yml")
	mustDogfood(t, os.WriteFile(registry, []byte(fmt.Sprintf(
		"clusters:\n  - name: dogfood\n    context: %q\n    namespaceUIDs:\n      %s: %q\n",
		clusterContext, ns, namespaceUID)), 0o600))
	t.Setenv(config.ClusterRegistryEnv, registry)

	db, err := sqlite.Open(filepath.Join(t.TempDir(), "d.db"))
	mustDogfood(t, err)
	t.Cleanup(func() { _ = db.Close() })
	cat := catalog.New(db)
	operator := identity.Principal{ID: "operator", Type: identity.PrincipalHuman}
	app, err := cat.CreateProject(ctx, operator, project.Project{Name: "dogfood"})
	mustDogfood(t, err)
	const ref = "dogfood/staging/web"
	env, err := cat.CreateEnvironment(ctx, operator, environment.Environment{
		ProjectID: app.ID, Name: "staging", Kind: environment.KindStaging,
		Targets: []environment.TargetBinding{{Name: "web", Driver: "kubernetes", Config: map[string]value.Ref{
			"ref": value.Literal(ref), "cluster": value.Literal("dogfood"), "namespace": value.Literal(ns),
			"resource": value.Literal("deployment/web"), "manifest": value.Literal(dogfoodManifest),
		}}},
	})
	mustDogfood(t, err)
	const pinned = "sha256:7031c1b283388d2c2e09b57badb803c05ebed362dc88d84b480cc47f72a21097"
	imageDigest, err := digest.Parse(pinned)
	mustDogfood(t, err)
	image, err := cat.RegisterArtifact(ctx, operator, artifact.Artifact{
		ProjectID: app.ID, Kind: artifact.KindOCIImage, Digest: imageDigest, Locator: "oci://registry.k8s.io/pause@" + pinned,
	})
	mustDogfood(t, err)
	rel, err := cat.CreateRelease(ctx, operator, release.Release{
		ProjectID: app.ID, Version: "1.0.0",
		Source:    provenance.SourceRevision{Provider: "git", Repository: "https://example.test/dogfood", Revision: "0123456789abcdef0123456789abcdef01234567"},
		Artifacts: []release.Artifact{{ArtifactID: image.ID, Role: "app"}},
	})
	mustDogfood(t, err)
	upstream := t.TempDir()
	gitInit(t, upstream, fmt.Sprintf(`{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":%q}`, rel.ID))

	aud := audit.New(os.Stderr)
	eng := engine.New(db, target.Builtin(), engine.WithAudit(aud),
		engine.WithGuardrails(&security.Guardrails{Floor: security.DefaultPolicyFloor(), Freeze: security.NewFreeze()}))
	policy := security.DefaultRBACPolicy()
	policy.Bind("system:gitops:dogfood", "admin")
	watcher, err := reconcile.NewWatcher(ctx, aud, t.TempDir(), []reconcile.RepoSpec{{
		Name: "dogfood", URL: "file://" + upstream, Ref: config.RepoRef{Branch: "main", Path: "rollops.yaml"},
		CatalogEnvironment: env.ID, CatalogMode: config.CatalogReconcile,
	}}, reconcile.WithCatalogDrift(deploy.New(eng, db), policy))
	mustDogfood(t, err)

	waitForPromotion := func() {
		t.Helper()
		deadline := time.Now().Add(45 * time.Second)
		for time.Now().Before(deadline) {
			outcomes := watcher.Tick(ctx)
			if len(outcomes) != 1 {
				t.Fatalf("watch outcomes = %+v", outcomes)
			}
			out := outcomes[0]
			if out.Err != nil {
				t.Fatalf("watch: %v", out.Err)
			}
			if r := out.Outcome.Rollout; r != nil && r.Phase == rollout.PhasePromoted {
				return
			}
			time.Sleep(time.Second)
		}
		t.Fatal("the watched release was not promoted")
	}
	waitForPromotion()
	run("delete", "deployment", "web", "-n", ns, "--wait=true")
	waitForPromotion()

	if got := run("get", "deployment", "web", "-n", ns, "-o", "jsonpath={.spec.template.spec.containers[0].image}"); got != "registry.k8s.io/pause@"+pinned {
		t.Fatalf("restored workload image = %q", got)
	}
}

func mustDogfood(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
