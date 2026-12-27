package grpcapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

// A hook's checkpoint belongs to its own run (#423). A process that lost the
// target and saves its hook's outcome late may change that checkpoint and
// nothing else: not the phase, not the desired state another engine has
// recorded since, and not a newer run's checkpoint.

type rolloutState struct {
	phase      rollout.Phase
	desired    []byte
	checkpoint []byte
}

func (h *hookDeployment) state(t *testing.T) rolloutState {
	t.Helper()
	r, err := h.db.LoadRollout(t.Context(), string(h.plan.ID))
	mustDeploy(t, err)
	desired, err := json.Marshal(r.Desired)
	mustDeploy(t, err)
	return rolloutState{phase: r.Phase, desired: desired, checkpoint: r.ReviewedDatabase}
}

func TestALateHookSaveDoesNotRevertWhatRecoveryRecorded(t *testing.T) {
	h := newHookDeployment(t, hookLeaseTTL, 0)
	running, proceed := make(chan struct{}), make(chan struct{})
	h.hooks = map[string]func(context.Context) error{backupHook: func(ctx context.Context) error {
		if err := h.db.ReleaseLease(ctx, hookLeaseKey, "engine-a"); err != nil {
			return err
		}
		close(running)
		<-proceed
		return nil
	}}
	first := make(chan error, 1)
	go func() {
		_, err := h.svc.ApplyStoredPlan(context.WithoutCancel(t.Context()), h.plan.ID, h.actor, allowAnyTarget)
		first <- err
	}()
	<-running

	// Engine B finds a deployment that recorded no progress and fails it.
	mustDeploy(t, h.engine("engine-b").RecoverStoredDeployments(t.Context()))
	recovered := h.state(t)
	if recovered.phase != rollout.PhaseFailed {
		t.Fatalf("recovery left the deployment %s, want failed", recovered.phase)
	}

	close(proceed)
	if err := <-first; !errors.Is(err, engine.ErrTargetBusy) {
		t.Fatalf("engine A after losing the target = %v, want ErrTargetBusy", err)
	}
	after := h.state(t)
	if after.phase != recovered.phase || !bytes.Equal(after.desired, recovered.desired) {
		t.Fatalf("the late hook save rewrote what recovery recorded: phase %s -> %s, desired changed=%v",
			recovered.phase, after.phase, !bytes.Equal(after.desired, recovered.desired))
	}
	h.requireNoNewWrite(t)
}

func TestALateHookResultDoesNotOverwriteANewerRun(t *testing.T) {
	const timeout = time.Second
	h := newHookDeploymentWith(t, hookLeaseTTL, postPromoteHooks(timeout), false).applied(t)
	runningA, proceedA := make(chan struct{}), make(chan struct{})
	runningB, proceedB := make(chan struct{}), make(chan struct{})
	h.hooks = map[string]func(context.Context) error{contractHook: func(ctx context.Context) error {
		if h.callsOf(contractHook) == 1 {
			// Engine A stalls: it loses the target and outlives its own timeout.
			if err := h.db.ReleaseLease(ctx, hookLeaseKey, "engine-a"); err != nil {
				return err
			}
			close(runningA)
			<-proceedA
			return nil
		}
		close(runningB)
		<-proceedB
		return nil
	}}
	started := time.Now()
	first := make(chan error, 1)
	go func() {
		_, err := h.promoteAs(context.WithoutCancel(t.Context()), "engine-a", "")
		first <- err
	}()
	<-runningA

	// Past A's window, engine B runs the hook again.
	time.Sleep(time.Until(started.Add(timeout + hookLeaseTTL + time.Second)))
	second := make(chan error, 1)
	go func() {
		_, err := h.promoteAs(context.WithoutCancel(t.Context()), "engine-b", "")
		second <- err
	}()
	<-runningB
	whileB := h.state(t)

	close(proceedA)
	if err := <-first; !errors.Is(err, engine.ErrTargetBusy) {
		t.Fatalf("the superseded run = %v, want ErrTargetBusy", err)
	}
	if after := h.state(t); !bytes.Equal(after.checkpoint, whileB.checkpoint) || after.phase != whileB.phase ||
		!bytes.Equal(after.desired, whileB.desired) {
		t.Fatalf("the stalled run's late result overwrote the newer run:\nwhile B ran: %s %s\nafter A:     %s %s",
			whileB.phase, whileB.checkpoint, after.phase, after.checkpoint)
	}

	close(proceedB)
	mustDeploy(t, <-second)
	h.requirePhase(t, rollout.PhasePromoted)
}
