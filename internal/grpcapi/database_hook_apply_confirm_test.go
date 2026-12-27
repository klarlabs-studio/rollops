package grpcapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.klarlabs.de/rollops/internal/api"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

// #428: a deployment that failed while its pre-deploy hook ran can no
// longer be promoted or rolled back, so the next deployment is where a person
// says that the hook has ended.

// interruptedBackup leaves the planned deployment failed by recovery after
// its pre-deploy backup stopped without an outcome.
func interruptedBackup(t *testing.T, hookTimeout time.Duration) *hookDeployment {
	t.Helper()
	h := newHookDeployment(t, hookLeaseTTL, hookTimeout)
	h.hooks = map[string](func(context.Context) error){backupHook: diesOnFirstRun(h, backupHook)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.svc.ApplyStoredPlan(context.WithoutCancel(t.Context()), h.plan.ID, h.actor, allowAnyTarget)
	}()
	<-done
	h.freeLease(t, "engine-a")
	mustDeploy(t, h.engine("engine-b").RecoverStoredDeployments(t.Context()))
	h.requirePhase(t, rollout.PhaseFailed)
	return h
}

func TestAPersonCanConfirmAtApplyThatAnInterruptedHookEnded(t *testing.T) {
	h := interruptedBackup(t, 10*time.Minute)
	agent := rollout.Identity{Kind: "agent", Name: "release-agent"}
	rbac := security.LocalRBACPolicy()
	rbac.Bind(h.actor.Kind+":"+h.actor.Name, security.RoleAdmin)
	rbac.Bind(agent.Kind+":"+agent.Name, security.RoleAdmin)
	service := newCatalogService(t, t.Context(), h.engine("engine-b"), h.db, rbac)
	addr := listenCatalog(t, NewGRPCServer(service, api.TokenAuth{"t-operator": h.actor, "t-agent": agent}))
	operator := dialCatalog(t, addr, "t-operator").Catalog()
	asAgent := dialCatalog(t, addr, "t-agent").Catalog()
	next, err := deploy.New(h.engine("engine-b"), h.db).PlanDeployment(t.Context(), h.cmd, nil)
	mustDeploy(t, err)
	apply := func(detail string, confirm bool, key string) *pb.ApplyPlanRequest {
		return &pb.ApplyPlanRequest{PlanId: string(next.ID), PlanHash: next.Hash.String(), Detail: detail,
			IdempotencyKey: key, ConfirmDatabaseHookEnded: confirm}
	}

	_, err = operator.ApplyPlan(t.Context(), apply("", false, ""))
	if status.Code(err) != codes.Aborted || !strings.Contains(status.Convert(err).Message(), "may still be running") {
		t.Fatalf("apply without a confirmation = %v, want DATABASE_HOOK_RUNNING", err)
	}
	if _, err = operator.ApplyPlan(t.Context(), apply(" ", true, "")); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a confirmation without a reason = %v, want InvalidArgument", err)
	}
	if _, err = asAgent.ApplyPlan(t.Context(), apply("the backup job is gone", true, "")); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("an agent's confirmation = %v, want PermissionDenied", err)
	}
	if n := h.callsOf(backupHook); n != 1 {
		t.Fatalf("the backup ran %d times before anyone confirmed, want 1", n)
	}

	const reason = "the backup host was rebooted; no backup runs"
	_, err = operator.ApplyPlan(t.Context(), apply(reason, true, "apply-after-confirm"))
	mustDeploy(t, err)
	service.Wait()
	// The new deployment runs its own hook: a confirmed end of the old run
	// does not stand for the new one's outcome.
	if n := h.callsOf(backupHook); n != 2 {
		t.Fatalf("backup runs after the confirmed apply = %d, want 2 (the new deployment's own)", n)
	}
	var old struct {
		ForwardRun struct {
			EndConfirmed    bool   `json:"endConfirmed"`
			ConfirmedBy     string `json:"confirmedBy"`
			ConfirmedReason string `json:"confirmedReason"`
		}
	}
	mustDeploy(t, json.Unmarshal([]byte(h.checkpoint(t)), &old))
	if !old.ForwardRun.EndConfirmed || !strings.Contains(old.ForwardRun.ConfirmedBy, h.actor.Name) || old.ForwardRun.ConfirmedReason != reason {
		t.Fatalf("the interrupted run does not record who confirmed its end and why: %+v", old.ForwardRun)
	}
	if _, err = operator.ApplyPlan(t.Context(), apply(reason, false, "apply-after-confirm")); status.Code(err) != codes.Aborted {
		t.Fatalf("the same key without the confirmation = %v, want a conflict", err)
	}
}

// Only a person present at the apply can know that a hook ended: a
// scheduled apply cannot carry the confirmation.
func TestAScheduledApplyCannotConfirmThatAHookEnded(t *testing.T) {
	ctx := t.Context()
	db, target, eng := deploymentEngine(t)
	actor := rollout.Identity{Kind: "human", Name: "release-operator"}
	env, rel, _ := seedDeployment(t, db, identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman})
	rbac := security.LocalRBACPolicy()
	rbac.Bind(actor.Kind+":"+actor.Name, security.RoleAdmin)
	service := newCatalogService(t, ctx, eng, db, rbac)
	addr := listenCatalog(t, NewGRPCServer(service, api.TokenAuth{"t-operator": actor}))
	operator := dialCatalog(t, addr, "t-operator").Catalog()
	reviewed, err := operator.CreatePlan(ctx, &pb.CreatePlanRequest{EnvironmentId: string(env.ID), ReleaseId: string(rel.ID),
		Strategy: pb.Strategy_STRATEGY_ROLLING, ScheduledFor: timestamppb.New(time.Now().Add(time.Hour))})
	mustDeploy(t, err)
	_, err = operator.ApplyPlan(ctx, &pb.ApplyPlanRequest{PlanId: reviewed.GetId(), PlanHash: reviewed.GetHash(),
		Detail: "the backup host was rebooted", ConfirmDatabaseHookEnded: true})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a scheduled apply with a confirmation = %v, want InvalidArgument", err)
	}
	if d, err := operator.GetDeployment(ctx, &pb.GetDeploymentRequest{Id: reviewed.GetId()}); err == nil && d.GetStatus() == pb.DeploymentStatus_DEPLOYMENT_STATUS_QUEUED {
		t.Fatal("the refused apply queued the schedule")
	}
	service.Wait()
	if len(target.applied) != 0 {
		t.Fatalf("the refused schedule wrote the target %d times", len(target.applied))
	}
}
