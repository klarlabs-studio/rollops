package grpcapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.klarlabs.de/rollops/internal/api"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

// #430: a confirmation that a hook ended can name the run it means. The
// refusal names the open run; a confirmation for another run is refused, so
// the person looks again. One without a run id works as before.

// openRunID is the run id the checkpoint records for the forward hook.
func (h *hookDeployment) openRunID(t *testing.T) string {
	t.Helper()
	var cp struct {
		ForwardRun *struct {
			RunID string `json:"runId"`
		}
	}
	if err := json.Unmarshal([]byte(h.checkpoint(t)), &cp); err != nil || cp.ForwardRun == nil || cp.ForwardRun.RunID == "" {
		t.Fatalf("no recorded run in the checkpoint (%v): %s", err, h.checkpoint(t))
	}
	return cp.ForwardRun.RunID
}

func TestTheRefusalNamesTheOpenRun(t *testing.T) {
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(0), false).applied(t)
	h.hooks = map[string]func(context.Context) error{contractHook: diesOnFirstRun(h, contractHook)}
	h.promoteThatDies(t)
	_, err := h.promoteAs(t.Context(), "engine-b", "")
	var running *engine.HookStillRunningError
	if !errors.As(err, &running) {
		t.Fatalf("promote while the hook may still run = %v", err)
	}
	run := h.openRunID(t)
	if running.RunID != run || !strings.Contains(err.Error(), run) {
		t.Fatalf("the refusal names run %q (%v), want the open run %q", running.RunID, err, run)
	}
}

func TestAConfirmationForAnotherRunIsRefused(t *testing.T) {
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(0), false).applied(t)
	h.hooks = map[string]func(context.Context) error{contractHook: diesOnFirstRun(h, contractHook)}
	h.promoteThatDies(t)
	const reason = "the migration job was deleted by hand"
	run := h.openRunID(t)

	_, err := h.promoteAs(engine.WithDatabaseHookRunEndedConfirmed(t.Context(), reason, "ro-20200101T000000.000000000"), "engine-b", reason)
	var changed *engine.HookRunChangedError
	if !errors.As(err, &changed) || changed.Open != run || h.callsOf(contractHook) != 1 {
		t.Fatalf("a confirmation for another run = %v (runs %d), want refused naming the open run %s", err, h.callsOf(contractHook), run)
	}
	if strings.Contains(h.checkpoint(t), reason) {
		t.Fatal("the refused confirmation was recorded on the open run")
	}

	r, err := h.promoteAs(engine.WithDatabaseHookRunEndedConfirmed(t.Context(), reason, run), "engine-b", reason)
	mustDeploy(t, err)
	if r.Phase != rollout.PhasePromoted || h.callsOf(contractHook) != 2 {
		t.Fatalf("phase=%s runs=%d, want promoted after the confirmed run", r.Phase, h.callsOf(contractHook))
	}
}

// Through the catalogue: the run id travels with the confirmation, a wrong
// one is a conflict, one without a confirmation is invalid, and it is part
// of what an idempotency key stands for.
func TestTheCatalogueCarriesTheConfirmedRun(t *testing.T) {
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(0), false).applied(t)
	h.hooks = map[string]func(context.Context) error{contractHook: diesOnFirstRun(h, contractHook)}
	h.promoteThatDies(t)
	rbac := security.LocalRBACPolicy()
	rbac.Bind(h.actor.Kind+":"+h.actor.Name, security.RoleAdmin)
	service := newCatalogService(t, t.Context(), h.engine("engine-b"), h.db, rbac)
	addr := listenCatalog(t, NewGRPCServer(service, api.TokenAuth{"t-operator": h.actor}))
	catalog := dialCatalog(t, addr, "t-operator").Catalog()
	ctx := t.Context()
	id, err := identity.DeploymentIDForPlan(h.plan.ID)
	mustDeploy(t, err)
	const reason, key = "the migration job was deleted by hand", "promote-run"
	run := h.openRunID(t)

	_, err = catalog.PromoteDeployment(ctx, &pb.PromoteDeploymentRequest{DeploymentId: string(id), Reason: reason, DatabaseHookRunId: run})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a run id without a confirmation = %v, want InvalidArgument", err)
	}
	_, err = catalog.PromoteDeployment(ctx, &pb.PromoteDeploymentRequest{DeploymentId: string(id), Reason: reason,
		ConfirmDatabaseHookEnded: true, DatabaseHookRunId: "ro-20200101T000000.000000000"})
	if status.Code(err) != codes.Aborted || !strings.Contains(status.Convert(err).Message(), run) || h.callsOf(contractHook) != 1 {
		t.Fatalf("a confirmation for another run = %v (runs %d), want Aborted naming the open run", err, h.callsOf(contractHook))
	}
	_, err = catalog.PromoteDeployment(ctx, &pb.PromoteDeploymentRequest{DeploymentId: string(id), Reason: reason,
		IdempotencyKey: key, ConfirmDatabaseHookEnded: true, DatabaseHookRunId: run})
	mustDeploy(t, err)
	_, err = catalog.PromoteDeployment(ctx, &pb.PromoteDeploymentRequest{DeploymentId: string(id), Reason: reason,
		IdempotencyKey: key, ConfirmDatabaseHookEnded: true})
	if status.Code(err) != codes.Aborted {
		t.Fatalf("the same key without the run id = %v, want a conflict, not the first answer", err)
	}
}

// A run from before run ids (v1.5.0) has none until recovery pins one. The
// audit then says so, instead of naming an empty run.
func TestTheAuditSaysWhenTheConfirmedRunHasNoID(t *testing.T) {
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(0), false).applied(t)
	h.hooks = map[string]func(context.Context) error{contractHook: diesOnFirstRun(h, contractHook)}
	h.promoteThatDies(t)
	asBefore(t, h)
	var log bytes.Buffer
	const reason = "the migration job was deleted by hand"
	_, err := h.engine("engine-b", engine.WithAudit(audit.New(&log))).PromoteAdmitted(
		engine.WithDatabaseHookEndedConfirmed(t.Context(), reason), h.plan.ID, h.actor, reason)
	mustDeploy(t, err)
	if !strings.Contains(log.String(), "a run without an id") || strings.Contains(log.String(), "run  of") {
		t.Fatalf("the audit does not say the confirmed run had no id: %s", log.String())
	}
}
