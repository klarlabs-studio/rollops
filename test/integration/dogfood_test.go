//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/catalog"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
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
	dogfoodGit(t, dir, "init", "-b", "main")
	mustDogfood(t, os.WriteFile(filepath.Join(dir, "rollops.yaml"), []byte(content), 0o644))
	dogfoodGit(t, dir, "add", ".")
	dogfoodGit(t, dir, "commit", "-m", "dogfood")
}

func dogfoodGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func kubectlGet(args ...string) (string, error) {
	out, err := exec.Command("kubectl", args...).Output()
	return string(out), err
}

// TestDogfood_GitToClusterReconcile deploys an immutable release from Git,
// deletes its workload, and checks that v1 GitOps restores and promotes it.
func TestDogfood_GitToClusterReconcile(t *testing.T) {
	testDogfoodGitOps(t, "rollops-dogfood-it", false)
}

func TestDogfood_GitToClusterRetirement(t *testing.T) {
	testDogfoodGitOps(t, "rollops-retirement-it", true)
}

func testDogfoodGitOps(t *testing.T, ns string, retire bool) {
	t.Helper()
	clusterContext := kubeCtx(t)
	ctx := t.Context()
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

	dbPath := filepath.Join(t.TempDir(), "d.db")
	db, err := sqlite.Open(dbPath)
	mustDogfood(t, err)
	t.Cleanup(func() { _ = db.Close() })
	cat := catalog.New(db)
	operator := identity.Principal{ID: "operator", Type: identity.PrincipalHuman}
	app, err := cat.CreateProject(ctx, operator, project.Project{Name: "dogfood"})
	mustDogfood(t, err)
	const ref = "dogfood/staging/web"
	const pinned = "sha256:7031c1b283388d2c2e09b57badb803c05ebed362dc88d84b480cc47f72a21097"
	manifest := strings.Replace(dogfoodManifest, "rollops-dogfood-it", ns, 1)
	binding := map[string]value.Ref{
		"ref": value.Literal(ref), "cluster": value.Literal("dogfood"), "namespace": value.Literal(ns),
		"resource": value.Literal("deployment/web"),
	}
	a := artifact.Artifact{ProjectID: app.ID, Kind: artifact.KindOCIImage, Locator: "oci://registry.k8s.io/pause@" + pinned}
	a.Digest, err = digest.Parse(pinned)
	mustDogfood(t, err)
	if retire {
		root := t.TempDir()
		t.Setenv("ROLLOPS_ARTIFACT_ROOT", root)
		contents := []byte(strings.Replace(manifest, "registry.k8s.io/pause", "registry.k8s.io/pause@"+pinned, 1))
		projectRoot := filepath.Join(root, string(app.ID))
		mustDogfood(t, os.Mkdir(projectRoot, 0o700))
		mustDogfood(t, os.WriteFile(filepath.Join(projectRoot, "bundle.yaml"), contents, 0o600))
		a = artifact.Artifact{
			ProjectID: app.ID, Kind: artifact.KindManifestBundle, Digest: digest.Of(contents), Locator: "file:bundle.yaml", Size: int64(len(contents)),
		}
	} else {
		binding["manifest"] = value.Literal(manifest)
	}
	env, err := cat.CreateEnvironment(ctx, operator, environment.Environment{
		ProjectID: app.ID, Name: "staging", Kind: environment.KindStaging,
		Targets: []environment.TargetBinding{{Name: "web", Driver: "kubernetes", Config: binding}},
	})
	mustDogfood(t, err)
	image, err := cat.RegisterArtifact(ctx, operator, a)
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
	rbac := security.DefaultRBACPolicy()
	rbac.Bind("system:gitops:dogfood", "admin")
	newWatcher := func(svc deploy.DeploymentService) *reconcile.Watcher {
		w, err := reconcile.NewWatcher(ctx, aud, t.TempDir(), []reconcile.RepoSpec{{
			Name: "dogfood", URL: "file://" + upstream, Ref: config.RepoRef{Branch: "main", Path: "rollops.yaml"},
			CatalogEnvironment: env.ID, CatalogMode: config.CatalogReconcile,
		}}, reconcile.WithCatalogDrift(svc, rbac))
		mustDogfood(t, err)
		return w
	}
	svc := deploy.New(eng, db)
	watcher := newWatcher(svc)
	waitForPromotion := func() rollout.Rollout {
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
				return *r
			}
			time.Sleep(time.Second)
		}
		t.Fatal("the watched release was not promoted")
		return rollout.Rollout{}
	}
	active := waitForPromotion()
	if retire {
		verifyDogfoodRetirement(t, ctx, run, ns, upstream, dbPath, db, svc, watcher, newWatcher, active)
		return
	}
	run("delete", "deployment", "web", "-n", ns, "--wait=true")
	waitForPromotion()

	if got := run("get", "deployment", "web", "-n", ns, "-o", "jsonpath={.spec.template.spec.containers[0].image}"); got != "registry.k8s.io/pause@"+pinned {
		t.Fatalf("restored workload image = %q", got)
	}
}

func verifyDogfoodRetirement(t *testing.T, ctx context.Context, kubectl func(...string) string, ns, upstream, dbPath string,
	db *sqlite.Store, svc deploy.DeploymentService, watcher *reconcile.Watcher,
	restartWatch func(deploy.DeploymentService) *reconcile.Watcher, active rollout.Rollout) {
	t.Helper()
	dogfoodGit(t, upstream, "rm", "rollops.yaml")
	dogfoodGit(t, upstream, "commit", "-m", "Remove desired release")
	outcomes := watcher.Tick(ctx)
	if len(outcomes) != 1 || !errors.Is(outcomes[0].Err, os.ErrNotExist) || outcomes[0].Outcome.Reconciled {
		t.Fatalf("missing declaration returned %+v", outcomes)
	}
	kubectl("get", "deployment", "web", "-n", ns)
	kubectl("rollout", "status", "deployment/web", "-n", ns, "--timeout=15s")

	actor := identity.Principal{ID: "author", Type: identity.PrincipalHuman}
	reviewer := identity.Principal{ID: "reviewer", Type: identity.PrincipalHuman}
	authorize := func(config.Target) error { return nil }
	id, err := identity.DeploymentIDForPlan(identity.PlanID(active.ID))
	mustDogfood(t, err)
	previous, err := db.Plans().Get(ctx, identity.PlanID(active.ID))
	mustDogfood(t, err)
	deploymentPlan := deploy.PlanCommand{
		EnvironmentID: previous.EnvironmentID, ReleaseID: previous.ReleaseID, Strategy: deployment.StrategyRolling, Actor: actor, Lifetime: time.Minute,
	}
	stale, err := svc.PlanDeploymentAuthorized(ctx, deploymentPlan, authorize, nil)
	mustDogfood(t, err)
	p, err := svc.PlanRetirement(ctx, deploy.RetirementCommand{DeploymentID: id, Actor: actor, Lifetime: time.Minute}, authorize)
	mustDogfood(t, err)
	_, err = svc.RecordApproval(ctx, deploy.ApprovalCommand{PlanID: p.ID, Hash: p.Hash, Actor: reviewer, Decision: policy.ApprovalGranted}, authorize)
	mustDogfood(t, err)
	cmd := deploy.RetirementAdmission{PlanID: p.ID, Hash: p.Hash, Actor: actor}
	_, err = svc.AdmitRetirement(ctx, cmd, authorize)
	mustDogfood(t, err)
	deploymentPlan.ReactivatesRetirement = p.ID
	if _, err := svc.PlanDeploymentAuthorized(ctx, deploymentPlan, authorize, nil); !errors.Is(err, engine.ErrTargetRetired) {
		t.Fatalf("pending retirement allowed reactivation planning: %v", err)
	}
	kubectl("get", "deployment", "web", "-n", ns)
	mustDogfood(t, db.Close())

	reopened, err := sqlite.Open(dbPath)
	mustDogfood(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	svc = deploy.New(engine.New(reopened, target.Builtin()), reopened)
	deadline := time.Now().Add(25 * time.Second)
	for {
		r, err := svc.ExecuteRetirement(ctx, cmd, authorize)
		if err == nil {
			if r.CompletedAt.IsZero() {
				t.Fatal("retirement returned without a completion receipt")
			}
			break
		}
		if !errors.Is(err, engine.ErrTargetUnavailable) || time.Now().After(deadline) {
			t.Fatalf("execute reviewed retirement: %v", err)
		}
		time.Sleep(time.Second)
	}
	assertAbsent := func() {
		t.Helper()
		if got := kubectl("get", "deployment", "web", "-n", ns, "--ignore-not-found", "-o", "name"); got != "" {
			t.Fatalf("retired workload is present: %s", got)
		}
	}
	assertAbsent()
	dogfoodGit(t, upstream, "revert", "--no-edit", "HEAD")
	watcher = restartWatch(svc)
	for range 2 {
		outcomes := watcher.Tick(ctx)
		if len(outcomes) != 1 || outcomes[0].Err != nil || outcomes[0].Outcome.Reconciled {
			t.Fatalf("restored declaration crossed the persisted retirement fence: %+v", outcomes)
		}
		assertAbsent()
	}

	reactivation, err := svc.PlanDeploymentAuthorized(ctx, deploymentPlan, authorize, nil)
	mustDogfood(t, err)
	operator := rollout.Identity{Kind: string(actor.Type), Name: actor.ID}
	if _, err := svc.ApplyStoredPlan(ctx, reactivation.ID, operator, authorize); !errors.Is(err, deploy.ErrPolicyRefused) {
		t.Fatalf("unapproved reactivation executed: %v", err)
	}
	assertAbsent()
	_, err = svc.RecordApproval(ctx, deploy.ApprovalCommand{PlanID: reactivation.ID, Hash: reactivation.Hash, Actor: reviewer, Decision: policy.ApprovalGranted}, authorize)
	mustDogfood(t, err)
	_, err = svc.ApplyStoredPlan(ctx, reactivation.ID, operator, authorize)
	mustDogfood(t, err)
	kubectl("rollout", "status", "deployment/web", "-n", ns, "--timeout=15s")
	if _, err := svc.ApplyStoredPlan(ctx, stale.ID, operator, authorize); !errors.Is(err, plan.ErrPlanStale) {
		t.Fatalf("deployment reviewed before retirement remained admissible after reactivation: %v", err)
	}
	if receipt, err := svc.ExecuteRetirement(ctx, cmd, authorize); err != nil || receipt.CompletedAt.IsZero() {
		t.Fatalf("retirement replay after reactivation = %+v, %v", receipt, err)
	}
	kubectl("get", "deployment", "web", "-n", ns)
}

func mustDogfood(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
