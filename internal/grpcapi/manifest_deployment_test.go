package grpcapi

import (
	"bytes"
	"context"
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
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func TestStoredKubernetesArtifact(t *testing.T) {
	for _, kind := range []artifact.Kind{artifact.KindManifestBundle, artifact.KindHelmChart} {
		t.Run(string(kind), func(t *testing.T) {
			testStoredKubernetesArtifact(t, kind)
		})
	}
}

type manifestDeploymentTarget struct {
	targetv1.Target
	outOfDate *bool
	drifted   *bool
}

const chartFixturePrefix = "packaged chart fixture:"

func (t manifestDeploymentTarget) Plan(ctx context.Context, req targetv1.PlanRequest) (targetv1.PlanResult, error) {
	rendered, chart := bytes.CutPrefix(req.Desired.Spec, []byte(chartFixturePrefix))
	if req.Mode != targetv1.PlanRenderOnly || !chart {
		return t.Target.Plan(ctx, req)
	}
	if *t.outOfDate {
		rendered = append(bytes.Clone(rendered), []byte("# Helm output changed\n")...)
	}
	return targetv1.PlanResult{Rendered: rendered}, nil
}

func (t manifestDeploymentTarget) DetectDrift(context.Context, targetv1.DriftRequest) (targetv1.DriftResult, error) {
	return targetv1.DriftResult{Drifted: *t.drifted, Detail: "private live manifest"}, nil
}

func testStoredKubernetesArtifact(t *testing.T, kind artifact.Kind) {
	ctx := t.Context()
	root := t.TempDir()
	t.Setenv("ROLLOPS_ARTIFACT_ROOT", root)
	actor := rollout.Identity{Kind: "human", Name: "release-operator"}
	principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
	db, target, _ := deploymentEngine(t)
	target.trackAppliedFingerprint = true
	var renderChanged, liveDrift bool
	reg := itarget.NewRegistry()
	bind := testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return target, nil })
	reg.Register("kubernetes", func(cfg config.Target) (*targetv1.Bound, error) {
		bound, err := bind(cfg)
		if err != nil {
			return nil, err
		}
		caps, err := bound.Capabilities(ctx)
		if err != nil {
			return nil, err
		}
		caps.DriftDetection = true
		return targetv1.NewBound(manifestDeploymentTarget{Target: bound.Unwrap(), outOfDate: &renderChanged, drifted: &liveDrift}, caps), nil
	})
	eng := engine.New(db, reg)
	env, template, _ := seedDeployment(t, db, principal)
	delete(env.Targets[0].Config, "manifest")
	_, err := db.Environments().Update(ctx, env)
	mustDeploy(t, err)
	dir := filepath.Join(root, string(env.ProjectID))
	mustDeploy(t, os.Mkdir(dir, 0700))

	content := []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: app, namespace: checkout}\nspec:\n  template:\n    spec:\n      containers:\n        - image: example.com/app@" +
		digest.Of([]byte("original image")).String() + "\n")
	ids, clock := identity.NewGenerator(), identity.NewSystemClock()
	packageArtifact := func(data []byte) []byte {
		if kind == artifact.KindHelmChart {
			return append([]byte(chartFixturePrefix), data...)
		}
		return data
	}
	stage := func(version string, data []byte) (release.Release, string) {
		t.Helper()
		data = packageArtifact(data)
		name := version + ".artifact"
		path := filepath.Join(dir, name)
		mustDeploy(t, os.WriteFile(path, data, 0600))
		a, err := artifact.New(ids, clock, artifact.Artifact{
			ProjectID: env.ProjectID, Kind: kind,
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
	if len(target.applied) != 0 || p.Operations[0].Diff.Changes[0].To != digest.Of(content).String() ||
		p.Operations[0].Diff.Changes[1].To != digest.Of(packageArtifact(content)).String() {
		t.Fatalf("plan mutated target or lost the digest: %+v", p.Operations)
	}
	wire, err := json.Marshal(p)
	mustDeploy(t, err)
	if bytes.Contains(wire, []byte(path)) || bytes.Contains(wire, []byte("apiVersion")) {
		t.Fatal("plan exposed staged path or manifest content")
	}
	tampered := bytes.Clone(packageArtifact(content))
	tampered[0] ^= 1
	mustDeploy(t, os.WriteFile(path, tampered, 0600))
	if _, err := svc.ApplyStoredPlan(ctx, p.ID, actor, authorize); !errors.Is(err, engine.ErrPlanChanged) {
		t.Fatalf("tampered apply = %v, want stale plan", err)
	}
	mustDeploy(t, os.WriteFile(path, packageArtifact(content), 0600))
	if kind == artifact.KindHelmChart {
		renderChanged = true
		if _, err := svc.ApplyStoredPlan(ctx, p.ID, actor, authorize); !errors.Is(err, engine.ErrPlanChanged) {
			t.Fatalf("changed render apply = %v, want stale plan", err)
		}
		renderChanged = false
		if len(target.applied) != 0 {
			t.Fatal("apply wrote to target after render drift")
		}
	}
	_, err = svc.ApplyStoredPlan(ctx, p.ID, actor, authorize)
	mustDeploy(t, err)
	if len(target.applied) != 1 || !bytes.Equal(target.applied[0].Rendered, content) {
		t.Fatal("apply did not deploy the verified manifest")
	}
	liveDrift = true
	if r, err := eng.PromoteAdmitted(ctx, p.ID, actor, ""); !errors.Is(err, engine.ErrVerificationFailed) ||
		r.Phase != rollout.PhaseVerifying || bytes.Contains([]byte(err.Error()), []byte("private live manifest")) {
		t.Fatalf("promotion with live drift = %s, %v", r.Phase, err)
	}
	liveDrift = false
	_, err = eng.PromoteAdmitted(ctx, p.ID, actor, "")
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
	if next.Rollback.FromRelease != newRelease.ID || next.Rollback.ToRelease != rel.ID ||
		next.Rollback.Automatic || len(next.Rollback.Operations) != 1 {
		t.Fatalf("plan did not bind the previous promoted release: %+v", next.Rollback)
	}
	restore := next.Rollback.Operations[0]
	if restore.Kind != plan.OperationRollback || len(restore.Diff.Changes) != 1 ||
		restore.Diff.Changes[0].To != digest.Of(content).String() {
		t.Fatalf("plan did not bind the reviewed rollback checksum: %+v", restore)
	}
	prior, err := eng.Status(ctx, string(p.ID))
	mustDeploy(t, err)
	mismatched := prior
	mismatched.Desired.Rendered = bytes.Replace(content, []byte(digest.Of([]byte("original image")).String()),
		[]byte(digest.Of([]byte("unreviewed image")).String()), 1)
	mismatched.Desired.Checksum = digest.Of(mismatched.Desired.Rendered).String()
	mustDeploy(t, db.SaveRollout(ctx, mismatched))
	if _, err := svc.ApplyStoredPlan(ctx, next.ID, actor, authorize); !errors.Is(err, engine.ErrPlanChanged) {
		t.Fatalf("admission after rollback baseline changed = %v, want stale plan", err)
	}
	if len(target.applied) != 1 {
		t.Fatal("apply wrote to target after its reviewed rollback baseline changed")
	}
	mustDeploy(t, db.SaveRollout(ctx, prior))
	replacement, err := svc.ApplyStoredPlan(ctx, next.ID, actor, authorize)
	mustDeploy(t, err)
	if _, err := eng.RollbackLastBy(ctx, replacement.TargetRef, true, actor); !errors.Is(err, engine.ErrDeploymentState) {
		t.Fatalf("target-based rollback of typed deployment = %v, want conflict", err)
	}
	mustDeploy(t, db.SaveRollout(ctx, mismatched))
	if _, err := svc.RollbackDeployment(ctx, next.ID, actor, "restore manifest"); !errors.Is(err, engine.ErrDeploymentState) {
		t.Fatalf("rollback with an unreviewed baseline snapshot = %v, want conflict", err)
	}
	if len(target.applied) != 2 {
		t.Fatal("rolled back to a snapshot different from the reviewed plan")
	}
	mustDeploy(t, db.SaveRollout(ctx, prior))

	_, err = svc.RollbackDeployment(ctx, next.ID, actor, "restore manifest")
	mustDeploy(t, err)
	if len(target.applied) != 3 || !bytes.Equal(target.applied[2].Rendered, content) {
		t.Fatal("rollback did not restore the admitted manifest")
	}
	afterRestore, err := svc.PlanDeploymentAuthorized(ctx, cmd, authorize, nil)
	mustDeploy(t, err)
	if afterRestore.Rollback.ToRelease != rel.ID {
		t.Fatalf("plan after a restore lost the reviewed baseline: %+v", afterRestore.Rollback)
	}
	_, err = svc.ApplyStoredPlan(ctx, afterRestore.ID, actor, authorize)
	mustDeploy(t, err)
	_, err = svc.RollbackDeployment(ctx, afterRestore.ID, actor, "restore manifest again")
	mustDeploy(t, err)
	if len(target.applied) != 5 || !bytes.Equal(target.applied[4].Rendered, content) {
		t.Fatal("second rollback did not restore the admitted manifest")
	}
}
