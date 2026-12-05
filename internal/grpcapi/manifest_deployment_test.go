package grpcapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

func TestStoredKubernetesManifestArtifact(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	t.Setenv("ROLLOPS_ARTIFACT_ROOT", root)
	actor := rollout.Identity{Kind: "human", Name: "release-operator"}
	principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
	db, target, eng := deploymentEngine(t)
	env, template, _ := seedDeployment(t, db, principal)
	delete(env.Targets[0].Config, "manifest")
	_, err := db.Environments().Update(ctx, env)
	mustDeploy(t, err)
	dir := filepath.Join(root, string(env.ProjectID))
	mustDeploy(t, os.Mkdir(dir, 0700))

	content := []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: app, namespace: checkout}\nspec:\n  template:\n    spec:\n      containers:\n        - image: example.com/app@" +
		digest.Of([]byte("original image")).String() + "\n")
	ids, clock := identity.NewGenerator(), identity.NewSystemClock()
	stage := func(version string, data []byte) (release.Release, string) {
		t.Helper()
		name := version + ".yaml"
		path := filepath.Join(dir, name)
		mustDeploy(t, os.WriteFile(path, data, 0600))
		a, err := artifact.New(ids, clock, artifact.Artifact{
			ProjectID: env.ProjectID, Kind: artifact.KindManifestBundle,
			Digest: digest.Of(data), Locator: "file:" + name, Size: int64(len(data)),
		})
		mustDeploy(t, err)
		mustDeploy(t, db.Artifacts().Create(ctx, a))
		rel, err := release.New(ids, clock, principal, release.Release{
			ProjectID: env.ProjectID, Source: template.Source, Version: version,
			Artifacts: []release.Artifact{{ArtifactID: a.ID, Role: "app"}},
		})
		mustDeploy(t, err)
		mustDeploy(t, db.Releases().Create(ctx, rel))
		return rel, path
	}
	rel, path := stage("2.0.0", content)
	svc := deploy.New(eng, db)
	cmd := deploy.PlanCommand{EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyRolling, Actor: principal, Lifetime: time.Hour}
	authorize := func(config.Target) error { return nil }
	p, err := svc.PlanDeploymentAuthorized(ctx, cmd, authorize, nil)
	mustDeploy(t, err)
	if len(target.applied) != 0 || p.Operations[0].Diff.Changes[1].To != digest.Of(content).String() {
		t.Fatalf("plan mutated target or lost the digest: %+v", p.Operations)
	}
	wire, err := json.Marshal(p)
	mustDeploy(t, err)
	if bytes.Contains(wire, []byte(path)) || bytes.Contains(wire, []byte("apiVersion")) {
		t.Fatal("plan exposed staged path or manifest content")
	}
	tampered := bytes.Clone(content)
	tampered[0] ^= 1
	mustDeploy(t, os.WriteFile(path, tampered, 0600))
	if _, err := svc.ApplyStoredPlan(ctx, p.ID, actor, authorize); !errors.Is(err, engine.ErrPlanChanged) {
		t.Fatalf("tampered apply = %v, want stale plan", err)
	}
	mustDeploy(t, os.WriteFile(path, content, 0600))
	_, err = svc.ApplyStoredPlan(ctx, p.ID, actor, authorize)
	mustDeploy(t, err)
	if len(target.applied) != 1 || !bytes.Equal(target.applied[0].Rendered, content) {
		t.Fatal("apply did not deploy the verified manifest")
	}
	target.fingerprint = digest.Of(content).String()
	_, err = eng.Promote(ctx, string(p.ID), actor, false)
	mustDeploy(t, err)
	mustDeploy(t, os.Remove(path))
	_, err = svc.ApplyStoredPlan(ctx, p.ID, actor, authorize)
	mustDeploy(t, err)
	if len(target.applied) != 1 {
		t.Fatal("replay wrote to target again")
	}
	newContent := bytes.Replace(content, []byte(digest.Of([]byte("original image")).String()), []byte(digest.Of([]byte("updated image")).String()), 1)
	newRelease, _ := stage("2.1.0", newContent)
	cmd.ReleaseID = newRelease.ID
	next, err := svc.PlanDeploymentAuthorized(ctx, cmd, authorize, nil)
	mustDeploy(t, err)
	_, err = svc.ApplyStoredPlan(ctx, next.ID, actor, authorize)
	mustDeploy(t, err)
	target.fingerprint = digest.Of(newContent).String()
	_, err = eng.RollbackAdmitted(ctx, next.ID, actor, "restore manifest", func(id identity.PlanID) error {
		if id != p.ID {
			return errors.New("unexpected rollback plan")
		}
		return nil
	})
	mustDeploy(t, err)
	if len(target.applied) != 3 || !bytes.Equal(target.applied[2].Rendered, content) {
		t.Fatal("rollback did not restore the admitted manifest")
	}
}
