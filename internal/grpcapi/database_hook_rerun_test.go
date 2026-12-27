package grpcapi

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.klarlabs.de/rollops/internal/api"
	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

// Post-promote and reverse hooks run after the target has changed (#423).
// They keep the target lease like a pre-deploy hook (#422); when the lease is
// lost anyway, the engine records the hook's own checkpoint and nothing more.
// A hook that may still be running elsewhere is not started a second time
// before its own timeout could have stopped it, unless an operator confirms it
// ended.

func requireStillRunning(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, engine.ErrTargetBusy) || !strings.Contains(err.Error(), "may still be running") {
		t.Fatalf("err = %v, want ErrTargetBusy saying the hook may still be running", err)
	}
}

func TestAPostPromoteHookKeepsTheTargetLease(t *testing.T) {
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(0), false).applied(t)
	var taken bool
	h.hooks = map[string]func(context.Context) error{contractHook: func(ctx context.Context) error {
		time.Sleep(hookLeaseTTL + hookLeaseTTL/2)
		var err error
		taken, err = h.db.AcquireLease(ctx, hookLeaseKey, "engine-b", hookLeaseTTL, time.Now().UTC())
		return err
	}}

	r, err := h.promoteAs(t.Context(), "engine-a", "")
	if taken {
		t.Fatal("another engine took the target while the post-promote hook ran")
	}
	mustDeploy(t, err)
	if r.Phase != rollout.PhasePromoted {
		t.Fatalf("phase = %s, want promoted", r.Phase)
	}
}

func TestAPostPromoteHookThatLosesTheLeaseRecordsOnlyItsCheckpoint(t *testing.T) {
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(0), false).applied(t)
	h.hooks = map[string]func(context.Context) error{contractHook: func(ctx context.Context) error {
		h.stealLease(ctx, t)
		return nil
	}}

	_, err := h.promoteAs(t.Context(), "engine-a", "")
	if !errors.Is(err, engine.ErrTargetBusy) {
		t.Fatalf("promote after losing the target = %v, want ErrTargetBusy", err)
	}
	h.requirePhase(t, rollout.PhaseVerifying)
	if !strings.Contains(h.checkpoint(t), `"Forward":"completed"`) {
		t.Fatalf("the completed hook was not recorded: %s", h.checkpoint(t))
	}

	h.freeLease(t, "engine-b")
	r, err := h.promoteAs(t.Context(), "engine-b", "")
	mustDeploy(t, err)
	if r.Phase != rollout.PhasePromoted || h.callsOf(contractHook) != 1 {
		t.Fatalf("phase=%s contract runs=%d, want promoted after one run", r.Phase, h.callsOf(contractHook))
	}
}

func TestAHookStillRunningElsewhereIsNotStartedAgain(t *testing.T) {
	t.Run("post-promote", func(t *testing.T) {
		h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(0), false).applied(t)
		running, proceed := make(chan struct{}), make(chan struct{})
		h.hooks = map[string]func(context.Context) error{contractHook: func(ctx context.Context) error {
			if err := h.db.ReleaseLease(ctx, hookLeaseKey, "engine-a"); err != nil {
				return err
			}
			close(running)
			<-proceed
			return nil
		}}
		first := make(chan error, 1)
		go func() {
			_, err := h.promoteAs(context.WithoutCancel(t.Context()), "engine-a", "")
			first <- err
		}()
		<-running

		_, err := h.promoteAs(t.Context(), "engine-b", "")
		requireStillRunning(t, err)
		if n := h.callsOf(contractHook); n != 1 {
			t.Fatalf("the contract migration ran %d times while the first run was still going", n)
		}
		// A gave the target up: it stops after its hook, records only the
		// hook's result, and the next promote finishes without running the
		// migration again.
		close(proceed)
		if err := <-first; !errors.Is(err, engine.ErrTargetBusy) {
			t.Fatalf("engine A after giving up the target = %v, want ErrTargetBusy", err)
		}
		h.requirePhase(t, rollout.PhaseVerifying)
		r, err := h.promoteAs(t.Context(), "engine-b", "")
		mustDeploy(t, err)
		if r.Phase != rollout.PhasePromoted || h.callsOf(contractHook) != 1 {
			t.Fatalf("phase=%s contract runs=%d, want promoted after one run", r.Phase, h.callsOf(contractHook))
		}
	})
	t.Run("reverse", func(t *testing.T) {
		h := newHookDeploymentWith(t, hookLeaseTTL, reverseHooks(), true)
		h.hooks = map[string]func(context.Context) error{backupHook: func(context.Context) error { return nil }}
		h.applied(t)
		_, err := h.promoteAs(t.Context(), "engine-a", "")
		mustDeploy(t, err)
		running, proceed := make(chan struct{}), make(chan struct{})
		h.hooks[restoreHook] = func(ctx context.Context) error {
			if err := h.db.ReleaseLease(ctx, hookLeaseKey, "engine-a"); err != nil {
				return err
			}
			close(running)
			<-proceed
			return nil
		}
		first := make(chan error, 1)
		go func() {
			_, err := h.svc.RollbackDeployment(context.WithoutCancel(t.Context()), h.plan.ID, h.actor, "restore")
			first <- err
		}()
		<-running

		recovering := deploy.New(h.engine("engine-b"), h.db)
		mustDeploy(t, recovering.RecoverStoredRollbacks(t.Context()))
		if n := h.callsOf(restoreHook); n != 1 {
			t.Fatalf("the reverse migration ran %d times while the first run was still going", n)
		}
		h.requirePhase(t, rollout.PhaseRollingBack)
		close(proceed)
		if err := <-first; !errors.Is(err, engine.ErrTargetBusy) {
			t.Fatalf("engine A after giving up the target = %v, want ErrTargetBusy", err)
		}
		h.requirePhase(t, rollout.PhaseRollingBack)
		mustDeploy(t, recovering.RecoverStoredRollbacks(t.Context()))
		h.requirePhase(t, rollout.PhaseRolledBack)
		if n := h.callsOf(restoreHook); n != 1 {
			t.Fatalf("recovery ran the reverse migration again: %d runs", n)
		}
	})
}

func TestAReverseHookThatLosesTheLeaseLeavesTheRollbackToRecovery(t *testing.T) {
	h := newHookDeploymentWith(t, hookLeaseTTL, reverseHooks(), true)
	h.hooks = map[string]func(context.Context) error{backupHook: func(context.Context) error { return nil }}
	h.applied(t)
	_, err := h.promoteAs(t.Context(), "engine-a", "")
	mustDeploy(t, err)
	h.hooks[restoreHook] = func(ctx context.Context) error {
		h.stealLease(ctx, t)
		return nil
	}

	_, err = h.svc.RollbackDeployment(t.Context(), h.plan.ID, h.actor, "restore")
	if !errors.Is(err, engine.ErrTargetBusy) {
		t.Fatalf("rollback after losing the target = %v, want ErrTargetBusy", err)
	}
	h.requirePhase(t, rollout.PhaseRollingBack)
	writes := len(h.target.applied)
	if !strings.Contains(h.checkpoint(t), `"Reverse":"completed"`) {
		t.Fatalf("the completed reverse hook was not recorded: %s", h.checkpoint(t))
	}

	h.freeLease(t, "engine-b")
	mustDeploy(t, deploy.New(h.engine("engine-b"), h.db).RecoverStoredRollbacks(t.Context()))
	h.requirePhase(t, rollout.PhaseRolledBack)
	if h.callsOf(restoreHook) != 1 || len(h.target.applied) != writes {
		t.Fatalf("recovery ran the reverse hook %d times and wrote %d more times, want once and none",
			h.callsOf(restoreHook), len(h.target.applied)-writes)
	}
}

// diesOnFirstRun stops the process the first time the hook runs, so the
// checkpoint says started and nobody saw it return; later runs succeed.
func diesOnFirstRun(h *hookDeployment, path string) func(context.Context) error {
	return func(context.Context) error {
		if h.callsOf(path) == 1 {
			runtime.Goexit()
		}
		return nil
	}
}

func (h *hookDeployment) promoteThatDies(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.promoteAs(context.WithoutCancel(t.Context()), "engine-a", "")
	}()
	<-done
}

func TestAHookWhoseProcessStoppedIsRepeatedOnlyAfterItsTimeout(t *testing.T) {
	const timeout = time.Second
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(timeout), false).applied(t)
	h.hooks = map[string]func(context.Context) error{contractHook: diesOnFirstRun(h, contractHook)}
	started := time.Now()
	h.promoteThatDies(t)

	_, err := h.promoteAs(t.Context(), "engine-b", "")
	requireStillRunning(t, err)
	if h.callsOf(contractHook) != 1 {
		t.Fatal("the hook was started again inside its first run's timeout")
	}

	time.Sleep(time.Until(started.Add(timeout + hookLeaseTTL + time.Second)))
	r, err := h.promoteAs(t.Context(), "engine-b", "")
	mustDeploy(t, err)
	if r.Phase != rollout.PhasePromoted || h.callsOf(contractHook) != 2 {
		t.Fatalf("phase=%s runs=%d, want promoted after a second run", r.Phase, h.callsOf(contractHook))
	}
}

func TestAnOperatorCanConfirmThatAHookEnded(t *testing.T) {
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(0), false).applied(t)
	h.hooks = map[string]func(context.Context) error{contractHook: diesOnFirstRun(h, contractHook)}
	h.promoteThatDies(t)
	confirmed := engine.WithDatabaseHookEndedConfirmed(t.Context())

	if _, err := h.promoteAs(confirmed, "engine-b", ""); err == nil || h.callsOf(contractHook) != 1 {
		t.Fatalf("a confirmation without a reason was taken: err=%v runs=%d", err, h.callsOf(contractHook))
	}
	r, err := h.promoteAs(confirmed, "engine-b", "the migration job was deleted by hand")
	mustDeploy(t, err)
	if r.Phase != rollout.PhasePromoted || h.callsOf(contractHook) != 2 {
		t.Fatalf("phase=%s runs=%d, want promoted after a confirmed second run", r.Phase, h.callsOf(contractHook))
	}
	cp := h.checkpoint(t)
	if !strings.Contains(cp, h.actor.Name) || !strings.Contains(cp, "the migration job was deleted by hand") {
		t.Fatalf("the checkpoint does not say who confirmed and why: %s", cp)
	}
}

func TestAnInterruptedPreDeployHookBlocksTheNextDeploymentUntilItsTimeout(t *testing.T) {
	const timeout = time.Second
	h := newHookDeployment(t, hookLeaseTTL, timeout)
	h.hooks = map[string]func(context.Context) error{backupHook: diesOnFirstRun(h, backupHook)}
	started := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.svc.ApplyStoredPlan(context.WithoutCancel(t.Context()), h.plan.ID, h.actor, allowAnyTarget)
	}()
	<-done
	other := deploy.New(h.engine("engine-b"), h.db)
	mustDeploy(t, other.Engine.RecoverStoredDeployments(t.Context()))
	h.requirePhase(t, rollout.PhaseFailed)

	next, err := other.PlanDeployment(t.Context(), h.cmd, nil)
	mustDeploy(t, err)
	_, err = other.ApplyStoredPlan(t.Context(), next.ID, h.actor, allowAnyTarget)
	requireStillRunning(t, err)
	if h.callsOf(backupHook) != 1 {
		t.Fatal("a second backup started while the first may still run")
	}

	time.Sleep(time.Until(started.Add(timeout + hookLeaseTTL + time.Second)))
	next, err = other.PlanDeployment(t.Context(), h.cmd, nil)
	mustDeploy(t, err)
	_, err = other.ApplyStoredPlan(t.Context(), next.ID, h.actor, allowAnyTarget)
	mustDeploy(t, err)
	if h.callsOf(backupHook) != 2 {
		t.Fatalf("backup runs = %d, want 2", h.callsOf(backupHook))
	}
}

func TestAFailedPreDeployHookDoesNotBlockTheNextDeployment(t *testing.T) {
	h := newHookDeployment(t, hookLeaseTTL, 0)
	h.hooks = map[string]func(context.Context) error{backupHook: func(context.Context) error {
		if h.callsOf(backupHook) == 1 {
			return errors.New("private backup output")
		}
		return nil
	}}
	if _, err := h.svc.ApplyStoredPlan(t.Context(), h.plan.ID, h.actor, allowAnyTarget); err == nil {
		t.Fatal("a failed backup was applied")
	}

	next, err := h.svc.PlanDeployment(t.Context(), h.cmd, nil)
	mustDeploy(t, err)
	_, err = h.svc.ApplyStoredPlan(t.Context(), next.ID, h.actor, allowAnyTarget)
	mustDeploy(t, err)
	if h.callsOf(backupHook) != 2 {
		t.Fatalf("backup runs = %d, want 2", h.callsOf(backupHook))
	}
}

func TestAPostPromoteHookWithAnUnresolvedOutcomeBlocksTheTarget(t *testing.T) {
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(0), false).applied(t)
	h.hooks = map[string]func(context.Context) error{contractHook: func(context.Context) error {
		return errors.New("private contract output")
	}}
	if _, err := h.promoteAs(t.Context(), "engine-a", ""); err == nil {
		t.Fatal("a failed contract migration promoted")
	}
	h.requirePhase(t, rollout.PhaseVerifying)

	next, err := h.svc.PlanDeployment(t.Context(), h.cmd, nil)
	if err == nil {
		_, err = h.svc.ApplyStoredPlan(t.Context(), next.ID, h.actor, allowAnyTarget)
	}
	if !errors.Is(err, engine.ErrTargetBusy) {
		t.Fatalf("a deployment over an unresolved contract migration = %v, want ErrTargetBusy", err)
	}
}

// The operator's confirmation reaches the engine through the catalogue API,
// and only with a reason.
func TestTheCatalogueCarriesTheOperatorsHookConfirmation(t *testing.T) {
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(0), false).applied(t)
	h.hooks = map[string]func(context.Context) error{contractHook: diesOnFirstRun(h, contractHook)}
	h.promoteThatDies(t)
	rbac := security.LocalRBACPolicy()
	rbac.Bind(h.actor.Kind+":"+h.actor.Name, security.RoleAdmin)
	service := catalogapi.New(t.Context(), h.engine("engine-b"), h.db, rbac)
	t.Cleanup(service.Wait)
	addr := listenCatalog(t, NewGRPCServer(service, api.TokenAuth{"t-operator": h.actor}))
	catalog := dialCatalog(t, addr, "t-operator").Catalog()
	ctx := t.Context()
	id, err := identity.DeploymentIDForPlan(h.plan.ID)
	mustDeploy(t, err)

	_, err = catalog.PromoteDeployment(ctx, &pb.PromoteDeploymentRequest{DeploymentId: string(id), ConfirmDatabaseHookEnded: true})
	if status.Code(err) != codes.InvalidArgument || h.callsOf(contractHook) != 1 {
		t.Fatalf("confirmation without a reason = %v (runs %d), want InvalidArgument and no run", err, h.callsOf(contractHook))
	}
	_, err = catalog.PromoteDeployment(ctx, &pb.PromoteDeploymentRequest{DeploymentId: string(id)})
	if status.Code(err) != codes.Aborted || !strings.Contains(status.Convert(err).Message(), "may still be running") ||
		!strings.Contains(status.Convert(err).Message(), "repeated after") {
		t.Fatalf("promote while the hook may still run = %v, want Aborted naming until when", err)
	}
	d, err := catalog.PromoteDeployment(ctx, &pb.PromoteDeploymentRequest{DeploymentId: string(id),
		Reason: "the migration job was deleted by hand", ConfirmDatabaseHookEnded: true})
	mustDeploy(t, err)
	if d.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_SUCCEEDED || h.callsOf(contractHook) != 2 {
		t.Fatalf("status=%s runs=%d, want succeeded after a confirmed second run", d.GetStatus(), h.callsOf(contractHook))
	}
}

// A hook stopped by its timeout did not end by itself: the database may still
// finish its statement. It runs again only after its window, or on an
// operator's confirmation; a hook that failed by itself may run again at once.
func TestATimedOutHookIsNotRepeatedBeforeItsWindow(t *testing.T) {
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(100*time.Millisecond), false).applied(t)
	h.hooks = map[string]func(context.Context) error{contractHook: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	if _, err := h.promoteAs(t.Context(), "engine-a", ""); err == nil {
		t.Fatal("a timed-out contract migration promoted")
	}
	_, err := h.promoteAs(t.Context(), "engine-a", "")
	requireStillRunning(t, err)
	if n := h.callsOf(contractHook); n != 1 {
		t.Fatalf("a timed-out hook ran again inside its window: %d runs", n)
	}
}

// Only a person or CI can know that a hook has ended; an agent cannot, even
// with the right to promote.
func TestAnAgentCannotConfirmThatAHookEnded(t *testing.T) {
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(0), false).applied(t)
	h.hooks = map[string]func(context.Context) error{contractHook: diesOnFirstRun(h, contractHook)}
	h.promoteThatDies(t)
	agent := rollout.Identity{Kind: "agent", Name: "release-agent"}
	rbac := security.LocalRBACPolicy()
	rbac.Bind("agent:release-agent", security.RoleAdmin)
	service := catalogapi.New(t.Context(), h.engine("engine-b"), h.db, rbac)
	t.Cleanup(service.Wait)
	addr := listenCatalog(t, NewGRPCServer(service, api.TokenAuth{"t-agent": agent}))
	catalog := dialCatalog(t, addr, "t-agent").Catalog()
	id, err := identity.DeploymentIDForPlan(h.plan.ID)
	mustDeploy(t, err)

	_, err = catalog.PromoteDeployment(t.Context(), &pb.PromoteDeploymentRequest{DeploymentId: string(id),
		Reason: "I think it is done", ConfirmDatabaseHookEnded: true})
	if status.Code(err) != codes.PermissionDenied || h.callsOf(contractHook) != 1 {
		t.Fatalf("an agent's confirmation = %v (runs %d), want PermissionDenied and no run", err, h.callsOf(contractHook))
	}
	_, err = catalog.RollbackDeployment(t.Context(), &pb.RollbackDeploymentRequest{DeploymentId: string(id),
		Reason: "I think it is done", ConfirmDatabaseHookEnded: true})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("an agent's confirmation on rollback = %v, want PermissionDenied", err)
	}
}

// The confirmation is part of what an idempotency key stands for: the same key
// with another value is a different request, not a replay of the first.
func TestTheHookConfirmationIsPartOfTheIdempotencyKey(t *testing.T) {
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(0), false).applied(t)
	h.hooks = map[string]func(context.Context) error{contractHook: diesOnFirstRun(h, contractHook)}
	h.promoteThatDies(t)
	rbac := security.LocalRBACPolicy()
	rbac.Bind(h.actor.Kind+":"+h.actor.Name, security.RoleAdmin)
	service := catalogapi.New(t.Context(), h.engine("engine-b"), h.db, rbac)
	t.Cleanup(service.Wait)
	addr := listenCatalog(t, NewGRPCServer(service, api.TokenAuth{"t-operator": h.actor}))
	catalog := dialCatalog(t, addr, "t-operator").Catalog()
	id, err := identity.DeploymentIDForPlan(h.plan.ID)
	mustDeploy(t, err)
	const reason, key = "the migration job was deleted by hand", "promote-once"

	_, err = catalog.PromoteDeployment(t.Context(), &pb.PromoteDeploymentRequest{DeploymentId: string(id),
		Reason: reason, IdempotencyKey: key, ConfirmDatabaseHookEnded: true})
	mustDeploy(t, err)
	_, err = catalog.PromoteDeployment(t.Context(), &pb.PromoteDeploymentRequest{DeploymentId: string(id),
		Reason: reason, IdempotencyKey: key})
	if status.Code(err) != codes.Aborted {
		t.Fatalf("the same key without the confirmation = %v, want a conflict, not the first answer", err)
	}
}
