package grpcapi

import (
	"errors"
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

func TestFailedStoredCanaryCanRestoreReviewedBaseline(t *testing.T) {
	for _, tc := range []struct {
		name            string
		baselinePresent bool
		wantWrites      int
	}{
		{name: "restore failed release", wantWrites: 3},
		{name: "verify live baseline", baselinePresent: true, wantWrites: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testFailedStoredCanaryRollback(t, tc.baselinePresent, tc.wantWrites)
		})
	}
}

func testFailedStoredCanaryRollback(t *testing.T, baselinePresent bool, wantWrites int) {
	t.Helper()
	ctx := t.Context()
	now := time.Now()
	db, target, eng := deploymentEngine(t, engine.WithClock(func() time.Time { return now }))
	target.trackAppliedFingerprint = true
	actor := rollout.Identity{Kind: "human", Name: "release-operator"}
	principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
	env, baseline, _ := seedDeployment(t, db, principal)
	env.Targets[0].CanarySteps = []deployment.CanaryStep{{Weight: 25, Pause: time.Minute}, {Weight: 100}}
	_, err := db.Environments().Update(ctx, env)
	mustDeploy(t, err)
	svc := deploy.New(eng, db)
	cmd := deploy.PlanCommand{
		EnvironmentID: env.ID, ReleaseID: baseline.ID,
		Strategy: deployment.StrategyRolling, Actor: principal, Lifetime: time.Hour,
	}
	p, err := svc.PlanDeployment(ctx, cmd, nil)
	mustDeploy(t, err)
	authorize := func(config.Target) error { return nil }
	_, err = svc.ApplyStoredPlan(ctx, p.ID, actor, authorize)
	mustDeploy(t, err)
	_, err = eng.PromoteAdmitted(ctx, p.ID, actor, "")
	mustDeploy(t, err)
	baselineChecksum := target.fingerprint

	ids, clock := identity.NewGenerator(), identity.NewSystemClock()
	image := digest.Of([]byte("next immutable image"))
	a, err := artifact.New(ids, clock, artifact.Artifact{
		ProjectID: env.ProjectID, Kind: artifact.KindOCIImage,
		Digest: image, Locator: "example.com/checkout@" + image.String(),
	})
	mustDeploy(t, err)
	mustDeploy(t, db.Artifacts().Create(ctx, a))
	next, err := release.New(ids, clock, principal, release.Release{
		ProjectID: env.ProjectID, Source: baseline.Source, Version: "1.1.0",
		Artifacts: []release.Artifact{{ArtifactID: a.ID, Role: "app"}},
	})
	mustDeploy(t, err)
	mustDeploy(t, db.Releases().Create(ctx, next))
	now = now.Add(time.Second)
	cmd.ReleaseID, cmd.Strategy = next.ID, deployment.StrategyCanary
	canary, err := svc.PlanDeployment(ctx, cmd, nil)
	mustDeploy(t, err)
	if canary.Rollback.ToRelease != baseline.ID {
		t.Fatal("canary did not review the prior release")
	}
	r, err := svc.ApplyStoredPlan(ctx, canary.ID, actor, authorize)
	mustDeploy(t, err)
	if r.Phase != rollout.PhaseDeploying || len(target.applied) != 2 {
		t.Fatalf("canary did not enter its bake: %+v", r)
	}
	failedChecksum := target.fingerprint
	target.unhealthy = true
	watched := &config.Config{Spec: config.Spec{
		Target:   config.Target{Kind: "kubernetes", Ref: r.TargetRef},
		Rollback: config.Rollback{Auto: true},
	}}
	if _, err := eng.Tick(ctx, r.ID, watched); !errors.Is(err, engine.ErrDeploymentState) {
		t.Fatalf("config-driven tick of an admitted canary = %v, want conflict", err)
	}
	if err := eng.RecoverStoredDeployments(ctx); err == nil {
		t.Fatal("health failure did not stop the canary")
	}
	status, err := eng.Status(ctx, r.ID)
	mustDeploy(t, err)
	if status.Phase != rollout.PhaseFailed {
		t.Fatalf("health failure produced %s", status.Phase)
	}

	target.fingerprint = "different workload"
	if _, err := svc.RollbackDeployment(ctx, canary.ID, actor, "restore after failed bake"); !errors.Is(err, engine.ErrDeploymentState) {
		t.Fatalf("rollback of an unrecognized live state = %v, want conflict", err)
	}
	if len(target.applied) != 2 {
		t.Fatal("rollback wrote over an unrecognized live state")
	}
	target.fingerprint, target.unhealthy = failedChecksum, false
	if baselinePresent {
		target.fingerprint = baselineChecksum
	}
	restored, err := svc.RollbackDeployment(ctx, canary.ID, actor, "restore after failed bake")
	mustDeploy(t, err)
	if restored.Phase != rollout.PhaseRolledBack || target.fingerprint != baselineChecksum || len(target.applied) != wantWrites {
		t.Fatalf("failed canary was not restored and verified: %s, writes=%d", restored.Phase, len(target.applied))
	}
}
