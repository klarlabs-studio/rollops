package grpcapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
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
	if _, err := eng.Pause(ctx, r.ID, actor); !errors.Is(err, engine.ErrDeploymentState) {
		t.Fatalf("older pause of a typed canary returned %v", err)
	}
	paused, err := eng.PauseAdmitted(ctx, p.ID, actor, "hold the bake")
	mustDeploy(t, err)
	if paused.Phase != rollout.PhasePaused || paused.StepIndex != 1 {
		t.Fatalf("pause moved the canary: %s step %d", paused.Phase, paused.StepIndex)
	}
	if _, err := eng.Resume(ctx, r.ID, actor); !errors.Is(err, engine.ErrDeploymentState) {
		t.Fatalf("older resume of a typed canary returned %v", err)
	}
	now = now.Add(time.Minute)
	mustDeploy(t, eng.RecoverStoredDeployments(ctx))
	resumed, err := eng.ResumeAdmitted(ctx, p.ID, actor, "continue the bake")
	mustDeploy(t, err)
	if resumed.Phase != rollout.PhaseDeploying || resumed.StepIndex != 1 || len(target.applied) != 1 {
		t.Fatalf("resume changed the applied step: %s step %d", resumed.Phase, resumed.StepIndex)
	}
	mustDeploy(t, eng.RecoverStoredDeployments(ctx))
	current, err := eng.Status(ctx, r.ID)
	mustDeploy(t, err)
	if current.Phase != rollout.PhaseDeploying || current.StepIndex != 1 {
		t.Fatalf("resume skipped the current bake: %s step %d", current.Phase, current.StepIndex)
	}

	now = now.Add(time.Minute)
	mustDeploy(t, eng.RecoverStoredDeployments(ctx))
	current, err = eng.Status(ctx, r.ID)
	mustDeploy(t, err)
	if current.Phase != rollout.PhaseVerifying || current.StepIndex != 2 || len(target.applied) != 1 {
		t.Fatalf("due recovery did not move to verification: %s step %d", current.Phase, current.StepIndex)
	}
}

func TestCatalogResumesPausedCanaryAfterRestart(t *testing.T) {
	ctx := t.Context()
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	db, target, eng := deploymentEngine(t, engine.WithClock(func() time.Time { return time.Unix(0, now.Load()) }))
	actor := rollout.Identity{Kind: "human", Name: "admin"}
	principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
	env, rel, _ := seedDeployment(t, db, principal)
	env.Targets[0].CanarySteps = []deployment.CanaryStep{{Weight: 25, Pause: time.Minute}, {Weight: 100}}
	_, err := db.Environments().Update(ctx, env)
	mustDeploy(t, err)
	svc := deploy.New(eng, db)
	p, err := svc.PlanDeployment(ctx, deploy.PlanCommand{
		EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyCanary, Actor: principal, Lifetime: time.Hour,
	}, nil)
	mustDeploy(t, err)
	_, err = svc.ApplyStoredPlan(ctx, p.ID, actor, func(config.Target) error { return nil })
	mustDeploy(t, err)
	id, err := identity.DeploymentIDForPlan(p.ID)
	mustDeploy(t, err)
	caller := catalog.WithCaller(ctx, actor)
	policy := security.DefaultRBACPolicy()
	firstContext, stopFirst := context.WithCancel(ctx)
	defer stopFirst()
	first := catalog.New(firstContext, eng, db, policy)
	handler := first.HTTP(http.NotFoundHandler(), func(*http.Request) (rollout.Identity, bool) { return actor, true })
	hold := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/deployments/"+string(id)+":pause", strings.NewReader(`{"reason":"hold for review"}`))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, hold)
	if response.Code != http.StatusOK {
		t.Fatalf("pause returned %d %s", response.Code, response.Body)
	}
	d := new(pb.Deployment)
	mustDeploy(t, protojson.Unmarshal(response.Body.Bytes(), d))
	if d.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_PAUSED {
		t.Fatalf("pause returned %s", d.GetStatus())
	}
	stopFirst()
	first.Wait()

	now.Add(int64(time.Minute))
	secondContext, stopSecond := context.WithCancel(ctx)
	second := catalog.New(secondContext, eng, db, policy)
	t.Cleanup(func() { stopSecond(); second.Wait() })
	request := &pb.ResumeDeploymentRequest{DeploymentId: string(id), Reason: "review complete", IdempotencyKey: "resume-review"}
	d, err = second.ResumeDeployment(caller, request)
	mustDeploy(t, err)
	if d.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_APPLYING {
		t.Fatalf("resume returned %s", d.GetStatus())
	}
	_, err = second.ResumeDeployment(caller, request)
	mustDeploy(t, err)
	log, err := second.ListDeploymentEvents(caller, &pb.ListDeploymentEventsRequest{DeploymentId: string(id)})
	mustDeploy(t, err)
	events := log.GetEvents()
	if len(events) < 2 || events[len(events)-2].GetType() != "deployment.paused" ||
		events[len(events)-1].GetType() != "deployment.resumed" || events[len(events)-1].GetMetadata()["reason"] != "review complete" {
		t.Fatalf("pause and resume timeline: %v", events)
	}

	now.Add(int64(time.Minute))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		d, err = second.GetDeployment(caller, &pb.GetDeploymentRequest{Id: string(id)})
		mustDeploy(t, err)
		if d.GetStatus() == pb.DeploymentStatus_DEPLOYMENT_STATUS_VERIFYING {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if d.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_VERIFYING || len(target.applied) != 1 {
		t.Fatalf("resumed canary status=%s, writes=%d", d.GetStatus(), len(target.applied))
	}
}

func TestStoredCanaryRecordsDefinitiveHealthFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		unhealthy bool
		want      rollout.Phase
	}{
		{name: "explicit unhealthy observation", unhealthy: true, want: rollout.PhaseFailed},
		{name: "unknown health", want: rollout.PhasePaused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, target, eng := deploymentEngine(t)
			actor := rollout.Identity{Kind: "human", Name: "release-operator"}
			principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
			env, rel, _ := seedDeployment(t, db, principal)
			env.Targets[0].CanarySteps = []deployment.CanaryStep{{Weight: 25, Pause: time.Minute}, {Weight: 100}}
			_, err := db.Environments().Update(ctx, env)
			mustDeploy(t, err)
			svc := deploy.New(eng, db)
			p, err := svc.PlanDeployment(ctx, deploy.PlanCommand{EnvironmentID: env.ID, ReleaseID: rel.ID,
				Strategy: deployment.StrategyCanary, Actor: principal, Lifetime: time.Hour}, nil)
			mustDeploy(t, err)
			target.unhealthy, target.healthUnknown = tc.unhealthy, !tc.unhealthy
			_, err = svc.ApplyStoredPlan(ctx, p.ID, actor, func(config.Target) error { return nil })
			if (err != nil) != tc.unhealthy {
				t.Fatalf("apply error = %v, unhealthy = %v", err, tc.unhealthy)
			}
			current, err := eng.Status(ctx, string(p.ID))
			mustDeploy(t, err)
			if current.Phase != tc.want {
				t.Fatalf("phase = %s, want %s", current.Phase, tc.want)
			}
			deploymentID, err := identity.DeploymentIDForPlan(p.ID)
			mustDeploy(t, err)
			entry, err := db.Events().LatestForAggregate(ctx, event.AggregateDeployment, string(deploymentID))
			mustDeploy(t, err)
			failed := entry.Type == event.DeploymentFailed && entry.Metadata[event.FailureCauseKey] == event.FailureCauseCanaryHealth
			if failed != tc.unhealthy {
				t.Fatalf("failure event = %s with metadata %v", entry.Type, entry.Metadata)
			}
		})
	}
}

func TestStoredCanaryPausesForInconclusiveHealth(t *testing.T) {
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
	}{
		{name: "step entry"},
		{name: "mid bake", elapsed: 30 * time.Second},
		{name: "bake deadline", elapsed: time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			p, err := svc.PlanDeployment(ctx, deploy.PlanCommand{
				EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyCanary, Actor: principal, Lifetime: time.Hour,
			}, nil)
			mustDeploy(t, err)

			target.healthUnknown = tc.elapsed == 0
			r, err := svc.ApplyStoredPlan(ctx, p.ID, actor, func(config.Target) error { return nil })
			mustDeploy(t, err)
			if tc.elapsed > 0 {
				now = now.Add(tc.elapsed)
				target.healthUnknown = true
				mustDeploy(t, eng.RecoverStoredDeployments(ctx))
			}
			current, err := eng.Status(ctx, r.ID)
			mustDeploy(t, err)
			if current.Phase != rollout.PhasePaused || current.StepIndex != 1 || !strings.Contains(current.Note, "inconclusive") {
				t.Fatalf("want health hold on first step, got %s step %d note %q", current.Phase, current.StepIndex, current.Note)
			}
			id, err := identity.DeploymentIDForPlan(p.ID)
			mustDeploy(t, err)
			hold, err := db.Events().LatestForAggregate(ctx, event.AggregateDeployment, string(id))
			mustDeploy(t, err)
			if hold.Type != event.DeploymentPaused || hold.Principal.Type != identity.PrincipalSystem ||
				hold.Metadata["reason"] != "canary health is inconclusive" {
				t.Fatalf("unexpected health hold event: %+v", hold)
			}

			// The daemon measures the hold again at the step's interval
			// (ADR-0011 item 2): health is back, so the SAME step resumes
			// with a fresh bake, without a second write and without a person.
			target.healthUnknown = false
			now = now.Add(time.Minute)
			mustDeploy(t, eng.RecoverStoredDeployments(ctx))
			current, err = eng.Status(ctx, r.ID)
			mustDeploy(t, err)
			if current.Phase != rollout.PhaseDeploying || current.StepIndex != 1 || len(target.applied) != 1 {
				t.Fatalf("restored health: %s step %d, writes=%d; want the same step baking again", current.Phase, current.StepIndex, len(target.applied))
			}
			resumed, err := db.Events().LatestForAggregate(ctx, event.AggregateDeployment, string(id))
			mustDeploy(t, err)
			if resumed.Type != event.DeploymentResumed || resumed.Principal.Type != identity.PrincipalSystem {
				t.Fatalf("unexpected resume event: %+v", resumed)
			}
			mustDeploy(t, eng.RecoverStoredDeployments(ctx))
			current, err = eng.Status(ctx, r.ID)
			mustDeploy(t, err)
			if current.Phase != rollout.PhaseDeploying || current.StepIndex != 1 {
				t.Fatalf("the fresh bake was skipped: %s step %d", current.Phase, current.StepIndex)
			}
			now = now.Add(time.Minute)
			mustDeploy(t, eng.RecoverStoredDeployments(ctx))
			current, err = eng.Status(ctx, r.ID)
			mustDeploy(t, err)
			if current.Phase != rollout.PhaseVerifying || current.StepIndex != 2 || len(target.applied) != 1 {
				t.Fatalf("resumed bake = %s step %d, writes=%d", current.Phase, current.StepIndex, len(target.applied))
			}
		})
	}
}
