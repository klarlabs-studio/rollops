package grpcapi

import (
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

func TestStoredCanaryBakeResumesWithoutReapply(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	db, target, eng := deploymentEngine(t, engine.WithClock(func() time.Time { return now }))
	actor := rollout.Identity{Kind: "human", Name: "release-operator"}
	principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
	env, rel, _ := seedDeployment(t, db, principal)
	env.Targets[0].CanarySteps = []deployment.CanaryStep{{Weight: 25, Pause: time.Minute}, {Weight: 100}}
	_, err := db.Environments().Update(ctx, env)
	mustDeploy(t, err)

	svc := deploy.New(eng, db)
	cmd := deploy.PlanCommand{EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyCanary, Actor: principal, Lifetime: time.Hour}
	p, err := svc.PlanDeployment(ctx, cmd, nil)
	mustDeploy(t, err)
	if len(target.applied) != 0 || !strings.Contains(p.Operations[0].Summary, "health-gated bake") {
		t.Fatal("plan must disclose the bake without applying")
	}
	changes := p.Operations[0].Diff.Changes
	if len(changes) != 6 ||
		changes[2].Path != "strategy.canary.steps[0].weight" || changes[2].To != "25" ||
		changes[3].Path != "strategy.canary.steps[0].pause" || changes[3].To != "1m0s" {
		t.Fatalf("plan did not bind the reviewed bake steps: %+v", changes)
	}

	authorize := func(config.Target) error { return nil }
	r, err := svc.ApplyStoredPlan(ctx, p.ID, actor, authorize)
	mustDeploy(t, err)
	if r.Phase != rollout.PhaseDeploying || r.StepIndex != 1 || len(target.applied) != 1 {
		t.Fatalf("bake did not pause after the first step: %s step %d", r.Phase, r.StepIndex)
	}
	if _, err := eng.Abort(ctx, r.ID, actor); !errors.Is(err, engine.ErrDeploymentState) {
		t.Fatalf("older abort of a typed canary returned %v", err)
	}
	mustDeploy(t, eng.RecoverStoredDeployments(ctx))
	r, err = svc.ApplyStoredPlan(ctx, p.ID, actor, authorize)
	mustDeploy(t, err)
	if r.Phase != rollout.PhaseDeploying || r.StepIndex != 1 || len(target.applied) != 1 {
		t.Fatal("early recovery or apply replay advanced the bake")
	}

	now = now.Add(time.Minute)
	mustDeploy(t, eng.RecoverStoredDeployments(ctx))
	current, err := eng.Status(ctx, r.ID)
	mustDeploy(t, err)
	if current.Phase != rollout.PhaseVerifying || current.StepIndex != 2 || len(target.applied) != 1 {
		t.Fatalf("due recovery did not move to verification: %s step %d", current.Phase, current.StepIndex)
	}
}
