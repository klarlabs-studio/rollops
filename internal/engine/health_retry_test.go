package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/step"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

var errAPIDown = errors.New("kubernetes: health: Unable to connect to the server: connection refused")

// errs returns n copies of errAPIDown. The step.Guarded wrapper that
// buildTarget adds already retries each Health call 3 times within a
// second; these tests outlast it to exercise the engine's slower retry,
// which covers an API-server restart.
func errs(n int) []error {
	out := make([]error, n)
	for i := range out {
		out[i] = errAPIDown
	}
	return out
}

func TestGateHealth_RetriesATransientError(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}, healthErrs: errs(5)}
	e, _ := newEngine(t, fake, WithHealthRetryDelay(0), WithPolicy(fastRetry()))
	r := rollout.Rollout{TargetRef: "demo/prod/app", Desired: rollout.Manifest{Kind: "fake"}}
	got, err := e.verifyRollout(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if got.verdict != verifyv1.VerdictPass {
		t.Fatalf("gate = %+v; want a pass after two transient errors", got)
	}
}

func TestGateHealth_FailsWhenTheErrorPersists(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}, healthErrs: errs(50)}
	e, _ := newEngine(t, fake, WithHealthRetryDelay(0), WithPolicy(fastRetry()))
	r := rollout.Rollout{TargetRef: "demo/prod/app", Desired: rollout.Manifest{Kind: "fake"}}
	got, err := e.verifyRollout(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if got.verdict != verifyv1.VerdictError {
		t.Fatalf("gate = %+v; want an error verdict when the health check never answers", got)
	}
}

func TestStepHealth_RetriesATransientError(t *testing.T) {
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}, healthErrs: []error{errAPIDown}}
	e, _ := newEngine(t, fake, WithHealthRetryDelay(0))
	var healthErr error
	target, err := e.rawTarget(t.Context(), "demo/prod/app", rollout.Manifest{Kind: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTarget(target)
	if verdict := e.stepHealth(context.Background(), target, true, &healthErr)(0, 50); verdict != verifyv1.VerdictPass {
		t.Fatalf("step health failed on one transient error: %v", healthErr)
	}
}

func TestStepHealth_AdmittedObservationErrorIsInconclusive(t *testing.T) {
	fake := &fakeTarget{healthErrs: errs(50)}
	e, _ := newEngine(t, fake, WithHealthRetryDelay(0), WithPolicy(fastRetry()))
	target, err := e.rawTarget(t.Context(), "demo/prod/app", rollout.Manifest{Kind: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTarget(target)
	var healthErr error
	if verdict := e.stepHealth(t.Context(), target, true, &healthErr)(0, 50); verdict != verifyv1.VerdictInconclusive || healthErr != nil {
		t.Fatalf("unavailable observation returned verdict %s and failure %v", verdict, healthErr)
	}
}

// fastRetry keeps the step.Guarded retries but without their real delays.
func fastRetry() step.Policy {
	return step.Policy{MaxAttempts: 3, InitialDelay: time.Millisecond, MaxDelay: time.Millisecond, FailureThreshold: 5}
}
