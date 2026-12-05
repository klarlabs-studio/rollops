package reconcile

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/catalog"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/provenance"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
)

func TestWatchReconcilesCatalogCanaryAcrossRestart(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "catalog.db"))
	mustWatch(t, err)
	t.Cleanup(func() { _ = db.Close() })
	cat := catalog.New(db)
	by := identity.Principal{ID: "operator", Type: identity.PrincipalHuman}
	p, err := cat.CreateProject(ctx, by, project.Project{Name: "app"})
	mustWatch(t, err)

	const ref = "app/staging/api"
	const manifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  namespace: staging
spec:
  selector:
    matchLabels: {app: api}
  template:
    metadata:
      labels: {app: api}
    spec:
      containers:
        - name: api
          image: registry.example.test/app:original`
	env, err := cat.CreateEnvironment(ctx, by, environment.Environment{
		ProjectID: p.ID, Name: "staging", Kind: environment.KindStaging,
		Targets: []environment.TargetBinding{{
			Name: "api", Driver: "kubernetes",
			CanarySteps: []deployment.CanaryStep{{Weight: 25, Pause: time.Minute}, {Weight: 100, Pause: time.Minute}},
			Config: map[string]value.Ref{
				"ref": value.Literal(ref), "manifest": value.Literal(manifest),
				"resource": value.Literal("deployment/api"), "namespace": value.Literal("staging"),
			},
		}},
	})
	mustWatch(t, err)
	d := digest.Of([]byte("image"))
	a, err := cat.RegisterArtifact(ctx, by, artifact.Artifact{
		ProjectID: p.ID, Kind: artifact.KindOCIImage, Digest: d, Locator: "oci://registry.example.test/app@" + d.String(),
	})
	mustWatch(t, err)
	rel, err := cat.CreateRelease(ctx, by, release.Release{
		ProjectID: p.ID, Version: "1.0.0",
		Source:    provenance.SourceRevision{Provider: "git", Repository: "https://example.test/source", Revision: "0123456789abcdef0123456789abcdef01234567"},
		Artifacts: []release.Artifact{{ArtifactID: a.ID, Role: "app"}},
	})
	mustWatch(t, err)

	now := time.Now().UTC()
	reg := itarget.NewRegistry()
	fake := &fakeTarget{}
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return fake, nil }))
	newEngine := func() *engine.Engine {
		return engine.New(db, reg, engine.WithClock(func() time.Time { return now }))
	}
	eng := newEngine()
	policy := security.NewPolicy()
	var grants []security.Grant
	for _, perm := range []security.Permission{security.PermPlan, security.PermApply, security.PermPromote, security.PermStatus} {
		grants = append(grants, security.Grant{Perm: perm, Scope: security.Scope{Env: "staging", TargetRef: ref}})
	}
	policy.DefineRole(security.Role{Name: "reconcile", Grants: grants})
	policy.Bind("system:gitops:catalog-canary", "reconcile")
	repo := makeRepo(t, fmt.Sprintf(`{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":%q,"strategy":"canary"}`, rel.ID))
	spec := RepoSpec{Name: "catalog-canary", URL: repo, CatalogEnvironment: env.ID, CatalogMode: config.CatalogReconcile}
	newWatcher := func() *Watcher {
		w, err := NewWatcher(ctx, New(eng, nil), t.TempDir(), []RepoSpec{spec}, WithCatalogDrift(deploy.New(eng, db), policy))
		mustWatch(t, err)
		return w
	}
	w := newWatcher()
	tick := func() RepoOutcome {
		t.Helper()
		results := w.Tick(ctx)
		if len(results) != 1 {
			t.Fatalf("watch outcomes = %+v", results)
		}
		if results[0].Err != nil {
			tail, _ := db.Events().LatestForAggregate(ctx, event.AggregateEnvironment, string(env.ID))
			t.Fatalf("watch outcomes = %+v, tail event = %+v", results, tail)
		}
		return results[0]
	}
	r := tick().Outcome.Rollout
	if r == nil || r.Phase != rollout.PhaseDeploying || r.StepWeight != 25 || len(r.StepperSnap) == 0 {
		t.Fatalf("first poll did not save a canary bake: %+v", r)
	}
	id, err := identity.ParsePlanID(r.ID)
	mustWatch(t, err)
	storedPlan, err := db.Plans().Get(ctx, id)
	mustWatch(t, err)
	if storedPlan.Strategy != deployment.StrategyCanary {
		t.Fatalf("saved strategy = %v", storedPlan.Strategy)
	}

	eng = newEngine()
	w = newWatcher()
	if o := tick(); o.Outcome.Rollout != nil || len(fake.applied) != 1 {
		t.Fatalf("restarted watch repeated an in-flight deployment: %+v", o)
	}
	now = now.Add(time.Minute)
	mustWatch(t, eng.RecoverStoredDeployments(ctx))
	r = tick().Outcome.Rollout
	if r != nil {
		t.Fatalf("watch promoted a canary before its final bake: %+v", r)
	}
	now = now.Add(time.Minute)
	mustWatch(t, eng.RecoverStoredDeployments(ctx))
	r = tick().Outcome.Rollout
	if r == nil || r.ID != string(id) || r.Phase != rollout.PhasePromoted || len(fake.applied) != 1 {
		t.Fatalf("canary did not promote the same deployment once: %+v, %d writes", r, len(fake.applied))
	}
	last, err := db.Events().LatestForAggregate(ctx, event.AggregatePlan, string(id))
	mustWatch(t, err)
	if last.Type != event.ReconcileDone {
		t.Fatalf("latest plan event = %v", last.Type)
	}
}
