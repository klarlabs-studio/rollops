package grpcapi

import (
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store/sqlite"
)

func TestStoredImageRollbackRequiresReviewedBaseline(t *testing.T) {
	for _, tc := range []struct {
		name  string
		moved bool
	}{
		{name: "moved Kubernetes destination", moved: true},
		{name: "unreviewed live fingerprint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, target, eng := deploymentEngine(t)
			target.trackAppliedFingerprint = true
			actor := rollout.Identity{Kind: "human", Name: "release-operator"}
			principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
			env, rel, _ := seedDeployment(t, db, principal)
			svc := deploy.New(eng, db)
			cmd := deploy.PlanCommand{
				EnvironmentID: env.ID, ReleaseID: rel.ID,
				Strategy: deployment.StrategyRolling, Actor: principal, Lifetime: time.Hour,
			}
			baseline, err := svc.PlanDeployment(ctx, cmd, nil)
			mustDeploy(t, err)
			authorize := func(config.Target) error { return nil }
			_, err = svc.ApplyStoredPlan(ctx, baseline.ID, actor, authorize)
			mustDeploy(t, err)
			_, err = eng.PromoteAdmitted(ctx, baseline.ID, actor, "")
			mustDeploy(t, err)

			if tc.moved {
				// Keep the ref and the old fingerprint. The reviewed
				// snapshots must still identify the same destination.
				binding := env.Targets[0].Config
				manifest, err := binding["manifest"].Resolve(nil)
				mustDeploy(t, err)
				binding["namespace"] = value.Literal("moved")
				binding["manifest"] = value.Literal(strings.Replace(manifest, "namespace: checkout", "namespace: moved", 1))
				_, err = db.Environments().Update(ctx, env)
				mustDeploy(t, err)
			} else {
				target.fingerprint = "externally changed deployment"
			}

			cmd.ReleaseID = registerNextDeploymentRelease(t, db, principal, rel).ID
			proposal, err := svc.PlanDeployment(ctx, cmd, nil)
			mustDeploy(t, err)
			if proposal.Rollback.ToRelease != "" {
				t.Error("the plan included an unavailable rollback baseline")
			}
			_, err = svc.ApplyStoredPlan(ctx, proposal.ID, actor, authorize)
			mustDeploy(t, err)
			if _, err := svc.RollbackDeployment(ctx, proposal.ID, actor, "restore prior release"); !errors.Is(err, engine.ErrDeploymentState) {
				t.Errorf("rollback without a reviewed operation = %v, want conflict", err)
			}
			if len(target.applied) != 2 {
				t.Errorf("an unreviewed rollback issued a write; writes=%d", len(target.applied))
			}
		})
	}
}

func registerNextDeploymentRelease(t *testing.T, db *sqlite.Store, principal identity.Principal, baseline release.Release) release.Release {
	t.Helper()
	ctx := t.Context()
	ids, clock := identity.NewGenerator(), identity.NewSystemClock()
	image := digest.Of([]byte("next immutable image"))
	a, err := artifact.New(ids, clock, artifact.Artifact{
		ProjectID: baseline.ProjectID, Kind: artifact.KindOCIImage,
		Digest: image, Locator: "example.com/checkout@" + image.String(),
	})
	mustDeploy(t, err)
	mustDeploy(t, db.Artifacts().Create(ctx, a))
	next, err := release.New(ids, clock, principal, release.Release{
		ProjectID: baseline.ProjectID, Source: baseline.Source, Version: "1.1.0",
		Artifacts: []release.Artifact{{ArtifactID: a.ID, Role: "app"}},
	})
	mustDeploy(t, err)
	mustDeploy(t, db.Releases().Create(ctx, next))
	return next
}
