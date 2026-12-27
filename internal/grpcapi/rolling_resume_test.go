package grpcapi

import (
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

func TestReviewedRollingDeploymentResumesInconclusiveApply(t *testing.T) {
	ctx := t.Context()
	db, target, eng := deploymentEngine(t)
	target.trackAppliedFingerprint = true
	target.afterApply = func() { target.healthUnknown = true }
	actor := rollout.Identity{Kind: "human", Name: "admin"}
	principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
	env, release, _ := seedDeployment(t, db, principal)
	service := deploy.New(eng, db)
	proposal, err := service.PlanDeployment(ctx, deploy.PlanCommand{
		EnvironmentID: env.ID, ReleaseID: release.ID, Strategy: deployment.StrategyRolling,
		Actor: principal, Lifetime: time.Hour,
	}, nil)
	mustDeploy(t, err)
	r, err := service.ApplyStoredPlan(ctx, proposal.ID, actor, func(config.Target) error { return nil })
	mustDeploy(t, err)
	if r.Phase != rollout.PhasePaused || len(target.applied) != 1 {
		t.Fatalf("inconclusive apply phase = %s, writes = %d", r.Phase, len(target.applied))
	}
	deploymentID, err := identity.DeploymentIDForPlan(proposal.ID)
	mustDeploy(t, err)
	target.healthUnknown = false
	api := newCatalogService(t, ctx, eng, db, security.DefaultRBACPolicy())
	_, err = api.ResumeDeployment(catalog.WithCaller(ctx, actor), &pb.ResumeDeploymentRequest{
		DeploymentId: string(deploymentID), Reason: "target health observation available",
	})
	mustDeploy(t, err)
	api.Wait()
	result, err := eng.Status(ctx, string(proposal.ID))
	mustDeploy(t, err)
	if result.Phase != rollout.PhaseVerifying || len(target.applied) != 1 {
		t.Fatalf("resumed phase = %s, writes = %d", result.Phase, len(target.applied))
	}
}
