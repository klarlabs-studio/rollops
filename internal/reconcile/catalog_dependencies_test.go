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

func TestWatchWaitsForCurrentPromotedDependencies(t *testing.T) {
	ctx := t.Context()
	staging := t.TempDir()
	t.Setenv("ROLLOPS_ARTIFACT_ROOT", staging)
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "catalog.db"))
	mustWatch(t, err)
	t.Cleanup(func() { _ = db.Close() })
	cat := catalog.New(db)
	by := identity.Principal{ID: "operator", Type: identity.PrincipalHuman}
	user := rollout.Identity{Kind: string(by.Type), Name: by.ID}
	p, err := cat.CreateProject(ctx, by, project.Project{Name: "app"})
	mustWatch(t, err)
	const downstream, upstream = "app/prod/site", "app/prod/assets"
	addEnvironment := func(name, ref string) environment.Environment {
		t.Helper()
		env, err := cat.CreateEnvironment(ctx, by, environment.Environment{
			ProjectID: p.ID, Name: name, Kind: environment.KindProduction,
			Targets: []environment.TargetBinding{{Name: "files", Driver: "ftp", Config: map[string]value.Ref{
				"ref": value.Literal(ref), "host": value.Literal("files.example"), "password": value.Secret("ftp-password"),
			}}},
		})
		mustWatch(t, err)
		return env
	}
	dependent := addEnvironment("production", downstream)
	prerequisite := addEnvironment("assets-production", upstream)
	stage := filepath.Join(staging, string(p.ID))
	mustWatch(t, os.Mkdir(stage, 0700))
	ship := func(version string) release.Release {
		t.Helper()
		payload := []byte(version)
		mustWatch(t, os.WriteFile(filepath.Join(stage, version), payload, 0600))
		a, err := cat.RegisterArtifact(ctx, by, artifact.Artifact{
			ProjectID: p.ID, Kind: artifact.KindFile, Digest: digest.Of(payload), Locator: "file:" + version, Size: int64(len(payload)),
		})
		mustWatch(t, err)
		rel, err := cat.CreateRelease(ctx, by, release.Release{
			ProjectID: p.ID, Version: version,
			Source:    provenance.SourceRevision{Provider: "git", Repository: "https://example.test/source", Revision: "0123456789abcdef0123456789abcdef01234567"},
			Artifacts: []release.Artifact{{ArtifactID: a.ID, Role: "app"}},
		})
		mustWatch(t, err)
		return rel
	}
	first, second := ship("1.0.0"), ship("2.0.0")
	targets := map[string]*fakeTarget{
		upstream:   {fp: rollout.Fingerprint{Value: "outside Rollops"}},
		downstream: {fp: rollout.Fingerprint{Value: "outside Rollops"}},
	}
	reg := itarget.NewRegistry()
	reg.Register("ftp", testtarget.Factory("ftp", func(conf config.Target) (testtarget.Double, error) { return targets[conf.Ref], nil }))
	eng := engine.New(db, reg)
	svc := deploy.New(eng, db)
	policy := security.NewPolicy()
	role := security.Role{Name: "reconcile"}
	for _, perm := range []security.Permission{security.PermStatus, security.PermPlan, security.PermApply, security.PermPromote} {
		role.Grants = append(role.Grants, security.Grant{Perm: perm, Scope: security.Scope{TargetRef: downstream}})
	}
	policy.DefineRole(role)
	policy.Bind("system:gitops:catalog", role.Name)
	newWatch := func(ref string) *Watcher {
		t.Helper()
		repo := makeRepo(t, fmt.Sprintf(`{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":%q,"dependsOn":[%q]}`, first.ID, ref))
		spec := RepoSpec{Name: "catalog", URL: repo, CatalogEnvironment: dependent.ID, CatalogMode: config.CatalogReconcile}
		w, err := NewWatcher(ctx, New(eng, nil), t.TempDir(), []RepoSpec{spec}, WithCatalogDrift(svc, policy))
		mustWatch(t, err)
		return w
	}
	w := newWatch(upstream)
	waiting := func(writes int) {
		t.Helper()
		if o := w.Tick(ctx)[0]; o.Err != nil || o.WaitingOn != upstream || o.Outcome.Drift || len(targets[downstream].applied) != writes {
			t.Fatalf("dependency did not hold downstream at %d writes: %+v", writes, o)
		}
	}
	waiting(0)
	if o := newWatch(downstream).Tick(ctx)[0]; o.Err == nil {
		t.Fatalf("self dependency accepted: %+v", o)
	}
	now := time.Now().UTC()
	mustWatch(t, db.SaveRollout(ctx, rollout.Rollout{ID: "original-v0-id", TargetRef: upstream, Strategy: rollout.StrategyRolling, Phase: rollout.PhasePromoted, Initiator: user, CreatedAt: now, UpdatedAt: now}))
	waiting(0)
	start := func(rel identity.ReleaseID) identity.PlanID {
		t.Helper()
		p, err := svc.PlanDeployment(ctx, deploy.PlanCommand{
			EnvironmentID: prerequisite.ID, ReleaseID: rel, Actor: by, Strategy: deployment.StrategyRolling, Lifetime: time.Hour,
		}, nil)
		mustWatch(t, err)
		r, err := svc.ApplyStoredPlan(ctx, p.ID, user, func(config.Target) error { return nil })
		mustWatch(t, err)
		if r.Phase != rollout.PhaseVerifying {
			t.Fatalf("prerequisite phase = %s", r.Phase)
		}
		return p.ID
	}
	firstPlan := start(first.ID)
	if o := w.Tick(ctx)[0]; o.Err == nil || o.Outcome.Drift || len(targets[downstream].applied) != 0 {
		t.Fatalf("watch could read prerequisite without status permission: %+v", o)
	}
	role.Grants = append(role.Grants, security.Grant{Perm: security.PermStatus, Scope: security.Scope{TargetRef: upstream}})
	policy.DefineRole(role)
	waiting(0)
	_, err = eng.PromoteAdmitted(ctx, firstPlan, user, "verified prerequisite")
	mustWatch(t, err)
	mustWatch(t, eng.WithTargetLease(ctx, upstream, func() error {
		waiting(0)
		return nil
	}))
	if o := w.Tick(ctx)[0]; o.Err != nil || o.WaitingOn != "" || !o.Outcome.Drift || len(targets[downstream].applied) != 1 {
		t.Fatalf("promoted prerequisite did not unblock watch: %+v", o)
	}
	nextPlan := start(second.ID)
	targets[downstream].fp = rollout.Fingerprint{Value: "new external drift"}
	waiting(1)
	_, err = eng.PromoteAdmitted(ctx, nextPlan, user, "verified replacement prerequisite")
	mustWatch(t, err)
	if o := w.Tick(ctx)[0]; o.Err != nil || o.WaitingOn != "" || !o.Outcome.Drift || len(targets[downstream].applied) != 2 {
		t.Fatalf("promoted replacement did not unblock watch: %+v", o)
	}

	// Even a watcher with global status access needs a promotion for the
	// current binding after the prerequisite environment has been rebound.
	role.Grants = append(role.Grants, security.Grant{Perm: security.PermStatus})
	policy.DefineRole(role)
	prerequisite.Targets[0].Config["ref"] = value.Literal("app/prod/rebound-assets")
	_, err = db.Environments().Update(ctx, prerequisite)
	mustWatch(t, err)
	targets[downstream].fp = rollout.Fingerprint{Value: "drift after rebinding"}
	waiting(2)
}
