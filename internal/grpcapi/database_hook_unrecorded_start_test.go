package grpcapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

// A checkpoint written before run records existed (v1.5.0) has no start
// time. Its window counts from the deployment's last change before
// recovery, not from the recovery, and the error says no start was recorded.
func TestAHookWithoutARecordedStartCountsFromTheChangeBeforeRecovery(t *testing.T) {
	h := newHookDeployment(t, hookLeaseTTL, time.Minute)
	h.hooks = map[string](func(context.Context) error){backupHook: diesOnFirstRun(h, backupHook)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.svc.ApplyStoredPlan(context.WithoutCancel(t.Context()), h.plan.ID, h.actor, allowAnyTarget)
	}()
	<-done
	h.freeLease(t, "engine-a")
	asBefore(t, h)
	interrupted, err := h.db.LoadRollout(t.Context(), string(h.plan.ID))
	mustDeploy(t, err)
	lastChange := interrupted.UpdatedAt

	clock := lastChange.Add(10 * time.Minute)
	later := h.engine("engine-b", engine.WithClock(func() time.Time { return clock }))
	mustDeploy(t, later.RecoverStoredDeployments(t.Context()))
	h.requirePhase(t, rollout.PhaseFailed)

	clock = lastChange.Add(11 * time.Minute)
	other := deploy.New(later, h.db)
	next, err := other.PlanDeployment(t.Context(), h.cmd, nil)
	mustDeploy(t, err)
	_, err = other.ApplyStoredPlan(t.Context(), next.ID, h.actor, allowAnyTarget)
	var running *engine.HookStillRunningError
	if !errors.As(err, &running) {
		t.Fatalf("apply = %v, want DATABASE_HOOK_RUNNING", err)
	}
	want := lastChange.Add(30*time.Minute + hookLeaseTTL)
	if !running.Until.Equal(want) || !strings.Contains(err.Error(), "no start time") {
		t.Fatalf("window until %s (%v), want %s from the change before recovery, saying no start time was recorded",
			running.Until, err, want)
	}
}

// asBefore turns the planned deployment's checkpoint into the shape v1.5.0
// wrote: the hook started, with no run record.
func asBefore(t *testing.T, h *hookDeployment) {
	t.Helper()
	var progress map[string]json.RawMessage
	mustDeploy(t, json.Unmarshal([]byte(h.checkpoint(t)), &progress))
	var run struct {
		RunID string `json:"runId"`
	}
	mustDeploy(t, json.Unmarshal(progress["ForwardRun"], &run))
	delete(progress, "ForwardRun")
	old, err := json.Marshal(progress)
	mustDeploy(t, err)
	written, err := h.db.SaveDatabaseCheckpoint(t.Context(), string(h.plan.ID), old, "forward", run.RunID)
	if err != nil || !written {
		t.Fatalf("could not write the old checkpoint: written=%v err=%v", written, err)
	}
}
