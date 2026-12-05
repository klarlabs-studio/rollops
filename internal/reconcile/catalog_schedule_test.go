package reconcile

import (
	"fmt"
	"os"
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

func TestWatchWaitsForScheduledDeploymentPromotion(t *testing.T) {
	ctx := t.Context()
	staging := t.TempDir()
	t.Setenv("ROLLOPS_ARTIFACT_ROOT", staging)
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "catalog.db"))
	mustWatch(t, err)
	t.Cleanup(func() { _ = db.Close() })
	cat := catalog.New(db)
	by := identity.Principal{ID: "operator", Type: identity.PrincipalHuman}
	p, err := cat.CreateProject(ctx, by, project.Project{Name: "app"})
	mustWatch(t, err)
	const target = "app/prod/files"
	env, err := cat.CreateEnvironment(ctx, by, environment.Environment{
		ProjectID: p.ID, Name: "prod", Kind: environment.KindProduction,
		Targets: []environment.TargetBinding{{Name: "files", Driver: "ftp", Config: map[string]value.Ref{
			"ref": value.Literal(target), "host": value.Literal("files.example"), "password": value.Secret("ftp-password"),
		}}},
	})
	mustWatch(t, err)
	payload := []byte("reviewed scheduled release")
	expected := digest.Of(payload)
	mustWatch(t, os.Mkdir(filepath.Join(staging, string(p.ID)), 0700))
	mustWatch(t, os.WriteFile(filepath.Join(staging, string(p.ID), "payload"), payload, 0600))
	a, err := cat.RegisterArtifact(ctx, by, artifact.Artifact{
		ProjectID: p.ID, Kind: artifact.KindFile, Digest: expected, Locator: "file:payload", Size: int64(len(payload)),
	})
	mustWatch(t, err)
	releaseInput := release.Release{
		ProjectID: p.ID, Version: "1.0.0",
		Source:    provenance.SourceRevision{Provider: "git", Repository: "https://example.test/source", Revision: "0123456789abcdef0123456789abcdef01234567"},
		Artifacts: []release.Artifact{{ArtifactID: a.ID, Role: "app"}},
	}
	rel, err := cat.CreateRelease(ctx, by, releaseInput)
	mustWatch(t, err)
	releaseInput.Version = "2.0.0"
	other, err := cat.CreateRelease(ctx, by, releaseInput)
	mustWatch(t, err)

	fake := &fakeTarget{fp: rollout.Fingerprint{Value: "outside Rollops"}}
	reg := itarget.NewRegistry()
	reg.Register("ftp", testtarget.Factory("ftp", func(config.Target) (testtarget.Double, error) { return fake, nil }))
	eng := engine.New(db, reg)
	svc := deploy.New(eng, db)
	user := rollout.Identity{Kind: string(by.Type), Name: by.ID}
	policy := security.NewPolicy()
	role := security.Role{Name: "reconcile"}
	for _, perm := range []security.Permission{security.PermStatus, security.PermPlan, security.PermApply, security.PermPromote} {
		role.Grants = append(role.Grants, security.Grant{Perm: perm, Scope: security.Scope{Env: "prod", TargetRef: target}})
	}
	policy.DefineRole(role)
	policy.Bind("system:gitops:catalog", role.Name)

	start := time.Now().Add(4 * time.Second)
	scheduled, err := svc.PlanDeployment(ctx, deploy.PlanCommand{
		EnvironmentID: env.ID, ReleaseID: rel.ID, Actor: by, Strategy: deployment.StrategyRolling,
		Lifetime: time.Hour, ScheduledFor: start,
	}, nil)
	mustWatch(t, err)
	authorize := func(config.Target) error { return nil }
	_, err = svc.QueueScheduledPlan(ctx, scheduled, user, by, authorize)
	mustWatch(t, err)
	scheduledID, err := identity.DeploymentIDForPlan(scheduled.ID)
	mustWatch(t, err)
	newWatch := func(rel identity.ReleaseID) *Watcher {
		t.Helper()
		repo := makeRepo(t, fmt.Sprintf(`{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":%q,"activateAfterDeployment":%q}`, rel, scheduledID))
		spec := RepoSpec{Name: "catalog", URL: repo, CatalogEnvironment: env.ID, CatalogMode: config.CatalogReconcile}
		w, err := NewWatcher(ctx, New(eng, nil), t.TempDir(), []RepoSpec{spec}, WithCatalogDrift(svc, policy))
		mustWatch(t, err)
		return w
	}
	if o := newWatch(other.ID).Tick(ctx)[0]; o.Err == nil || len(fake.applied) != 0 {
		t.Fatalf("mismatched release accepted in scheduled handoff: %+v", o)
	}
	w := newWatch(rel.ID)
	if o := w.Tick(ctx)[0]; o.Err != nil || o.Outcome.Drift || len(fake.applied) != 0 {
		t.Fatalf("watch reached an unstarted schedule: %+v", o)
	}
	time.Sleep(time.Until(start))
	r, err := svc.ApplyStoredPlan(ctx, scheduled.ID, user, authorize)
	mustWatch(t, err)
	if r.Phase != rollout.PhaseVerifying {
		t.Fatalf("scheduled deployment phase = %s", r.Phase)
	}
	if o := w.Tick(ctx)[0]; o.Err != nil || o.Outcome.Drift || len(fake.applied) != 1 {
		t.Fatalf("watch reached an unverified schedule: %+v", o)
	}
	_, err = eng.PromoteAdmitted(ctx, scheduled.ID, user, "verify scheduled release")
	mustWatch(t, err)
	fake.fp = rollout.Fingerprint{Value: "new external drift after scheduled deployment"}
	if o := w.Tick(ctx)[0]; o.Err != nil || !o.Outcome.Drift || len(fake.applied) != 2 || fake.fp.Value != expected.String() {
		t.Fatalf("watch did not repair the promoted scheduled release: %+v, writes %d", o, len(fake.applied))
	}
}
