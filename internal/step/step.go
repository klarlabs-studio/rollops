// Package step wraps every target operation in fortify resilience — retry with
// exponential backoff on the reads, plus a circuit breaker around the mutating
// Apply so a target that keeps failing is shed fast instead of being hammered.
// The result is another binding, so the engine and reconciler consume a guarded
// target transparently.
//
// (Deep axi-go capability modeling of each step — sandboxed invocation with its
// own budget — is the natural next layer here; this version delivers the
// resilience envelope the targets and rollback paths depend on.)
package step

import (
	"context"
	"time"

	"go.klarlabs.de/fortify/circuitbreaker"
	"go.klarlabs.de/fortify/retry"

	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// Policy tunes the resilience envelope around a target.
type Policy struct {
	MaxAttempts      int           // total attempts including the first
	InitialDelay     time.Duration // backoff before the first retry
	MaxDelay         time.Duration // backoff ceiling
	FailureThreshold uint32        // consecutive Apply failures before the circuit opens
}

// DefaultPolicy is a sensible, lean default.
func DefaultPolicy() Policy {
	return Policy{MaxAttempts: 3, InitialDelay: 100 * time.Millisecond, MaxDelay: 5 * time.Second, FailureThreshold: 5}
}

// guarded decorates a target with fortify retry and a circuit breaker. It is
// unexported because nothing may hold one directly: the capability check lives
// on the binding, so a caller holding the decorated target could reach a verb
// the operator refused.
type guarded struct {
	bound        *targetv1.Bound
	inner        targetv1.Target
	applyRetry   retry.Retry[targetv1.ApplyResult]
	inspectRetry retry.Retry[targetv1.ObservedState]
	planRetry    retry.Retry[targetv1.PlanResult]
	observeRetry retry.Retry[targetv1.Observation]
	cb           circuitbreaker.CircuitBreaker[targetv1.ApplyResult]
}

// Wrap returns a binding whose operations run inside the resilience envelope,
// carrying over the capabilities b already resolved. Re-resolving them here
// would ask the target a second question it has already answered, and the
// answer that matters is the one the host narrowed.
func Wrap(b *targetv1.Bound, p Policy) *targetv1.Bound {
	rc := retry.Config{MaxAttempts: p.MaxAttempts, InitialDelay: p.InitialDelay, MaxDelay: p.MaxDelay}
	threshold := p.FailureThreshold
	if threshold == 0 {
		threshold = 5
	}
	caps, _ := b.Capabilities(context.Background())
	applyConfig := rc
	applyConfig.IsRetryable = func(err error) bool {
		kind := targetv1.KindOf(err)
		return kind == targetv1.KindUnavailable || kind == targetv1.KindTimeout
	}
	g := &guarded{
		bound:        b,
		inner:        b.Unwrap(),
		applyRetry:   retry.New[targetv1.ApplyResult](applyConfig),
		inspectRetry: retry.New[targetv1.ObservedState](rc),
		planRetry:    retry.New[targetv1.PlanResult](rc),
		observeRetry: retry.New[targetv1.Observation](rc),
		cb: circuitbreaker.New[targetv1.ApplyResult](circuitbreaker.Config{
			ReadyToTrip: func(c circuitbreaker.Counts) bool {
				return c.ConsecutiveFailures >= threshold
			},
		}),
	}
	return targetv1.NewBound(g, caps)
}

// Metadata identifies the target the envelope is around, not the envelope.
func (g *guarded) Metadata() targetv1.Metadata { return g.inner.Metadata() }

// Capabilities passes through. Retrying it would delay the answer to "may this
// target do anything at all", which no caller is waiting on.
func (g *guarded) Capabilities(ctx context.Context) (targetv1.Capabilities, error) {
	return g.inner.Capabilities(ctx)
}

// Inspect retries transient read failures.
func (g *guarded) Inspect(ctx context.Context, req targetv1.InspectRequest) (targetv1.ObservedState, error) {
	return g.inspectRetry.Execute(ctx, func(ctx context.Context) (targetv1.ObservedState, error) {
		return g.inner.Inspect(ctx, req)
	})
}

// Plan retries transient failures. Retrying is safe here only because Plan has
// no side effects (§9.5); a target that breaks that axis turns this into a
// mutation repeated up to MaxAttempts times.
func (g *guarded) Plan(ctx context.Context, req targetv1.PlanRequest) (targetv1.PlanResult, error) {
	return g.planRetry.Execute(ctx, func(ctx context.Context) (targetv1.PlanResult, error) {
		return g.inner.Plan(ctx, req)
	})
}

// Apply runs the mutating operation through the circuit breaker, retrying
// transient failures within it. A tripped circuit returns ErrCircuitOpen
// without touching the target. Retrying a mutation is only safe because the
// request carries an idempotency key the target replays against (§9.4).
func (g *guarded) Apply(ctx context.Context, req targetv1.ApplyRequest) (targetv1.ApplyResult, error) {
	return g.cb.Execute(ctx, func(ctx context.Context) (targetv1.ApplyResult, error) {
		return g.applyRetry.Execute(ctx, func(ctx context.Context) (targetv1.ApplyResult, error) {
			return g.inner.Apply(ctx, req)
		})
	})
}

// Observe retries transient probe failures.
func (g *guarded) Observe(ctx context.Context, req targetv1.ObserveRequest) (targetv1.Observation, error) {
	return g.observeRetry.Execute(ctx, func(ctx context.Context) (targetv1.Observation, error) {
		return g.inner.Observe(ctx, req)
	})
}

// Rollback goes straight to the target. It is the escape from a failing apply,
// and the breaker that tripped on those applies is the one thing that must not
// stand between an operator and the undo.
func (g *guarded) Rollback(ctx context.Context, req targetv1.RollbackRequest) (targetv1.RollbackResult, error) {
	return g.inner.Rollback(ctx, req)
}

// The optional verbs are forwarded rather than left out. A decoration that
// implements only the mandatory contract is how a capability goes missing: the
// binding resolves the optional verb by asserting the target it holds, and a
// wrapper that does not satisfy the subinterface makes a target that declares
// drift look like one that lied about it.
func (g *guarded) Promote(ctx context.Context, req targetv1.PromoteRequest) (targetv1.PromoteResult, error) {
	impl, err := optional[targetv1.Promoter](g, "Promote", targetv1.CapabilityProgressiveDelivery)
	if err != nil {
		return targetv1.PromoteResult{}, err
	}
	return impl.Promote(ctx, req)
}

func (g *guarded) DetectDrift(ctx context.Context, req targetv1.DriftRequest) (targetv1.DriftResult, error) {
	impl, err := optional[targetv1.Drifter](g, "DetectDrift", targetv1.CapabilityDriftDetection)
	if err != nil {
		return targetv1.DriftResult{}, err
	}
	return impl.DetectDrift(ctx, req)
}

func (g *guarded) Prune(ctx context.Context, req targetv1.PruneRequest) (targetv1.PruneResult, error) {
	impl, err := optional[targetv1.Pruner](g, "Prune", targetv1.CapabilityPrune)
	if err != nil {
		return targetv1.PruneResult{}, err
	}
	return impl.Prune(ctx, req)
}

func (g *guarded) ReviewRetirement(ctx context.Context, desired targetv1.DesiredState) (targetv1.RetirementReview, error) {
	return g.bound.ReviewRetirement(ctx, desired)
}

func (g *guarded) Retire(ctx context.Context, req targetv1.RetirementRequest) error {
	return g.bound.Retire(ctx, req)
}

// optional resolves a subinterface on the decorated target. The binding has
// already checked the capability by the time this runs, so a miss here means
// the target declared something it does not implement — an error rather than
// an absence, for the same reason it is one on the binding.
func optional[T any](g *guarded, op string, c targetv1.Capability) (T, error) {
	var zero T
	impl, ok := g.inner.(T)
	if !ok {
		return zero, targetv1.Failf(targetv1.KindInternal, op, nil,
			"target %s declares %s but does not implement it", g.inner.Metadata().Name, c)
	}
	return impl, nil
}

// Close releases through the binding it decorates rather than through the bare
// target, because a plugin's subprocess is held by the binding's release step
// and closing only the target would leave the process running.
func (g *guarded) Close() error { return g.bound.Close() }
