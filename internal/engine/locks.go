package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/store"
)

// ErrTargetBusy is returned when a rollout is attempted against a target that
// another rollout is already operating on. Two rollouts never touch the same
// target concurrently.
var ErrTargetBusy = errors.New("engine: target busy: a rollout is already in progress")

// ErrTargetRetired blocks regular deployments while a retirement fence exists.
var ErrTargetRetired = errors.New("engine: target is fenced by a workload retirement")

// keyedLocks is a set of non-blocking advisory locks keyed by string (target
// ref, or repo for the reconciler). TryAcquire never blocks — a contended key
// fails fast so the caller can report busy rather than queue unboundedly.
type keyedLocks struct {
	mu   sync.Mutex
	held map[string]bool
}

func newKeyedLocks() *keyedLocks {
	return &keyedLocks{held: make(map[string]bool)}
}

// TryAcquire takes the lock for key if free, returning a release func and true.
// If the key is already held it returns nil and false without blocking.
func (k *keyedLocks) TryAcquire(key string) (release func(), ok bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.held[key] {
		return nil, false
	}
	k.held[key] = true
	var once sync.Once
	return func() {
		once.Do(func() {
			k.mu.Lock()
			delete(k.held, key)
			k.mu.Unlock()
		})
	}, true
}

// acquireTarget locks a target for deployment and its runtime controls.
func (e *Engine) acquireTarget(ctx context.Context, targetRef string) (func(), bool, error) {
	return e.acquireDeploymentTarget(ctx, targetRef, "")
}

func (e *Engine) acquireDeploymentTarget(ctx context.Context, targetRef string, reactivates identity.PlanID) (func(), bool, error) {
	release, ok, err := e.acquireTargetLease(ctx, targetRef)
	if err != nil || !ok {
		return nil, ok, err
	}
	if err := e.checkRetirementFence(ctx, targetRef, reactivates); err != nil {
		release()
		return nil, false, err
	}
	return release, true, nil
}

// CheckTargetDeployable reports whether deployment and reconciliation can
// act. Callers hold the target lease for decisions that survive this read.
func (e *Engine) CheckTargetDeployable(ctx context.Context, targetRef string) error {
	return e.checkRetirementFence(ctx, targetRef, "")
}

func (e *Engine) checkRetirementFence(ctx context.Context, targetRef string, reactivates identity.PlanID) error {
	st, ok := e.store.(interface {
		Retirements() port.RetirementRepository
	})
	if !ok {
		if reactivates != "" {
			return ErrTargetRetired
		}
		return nil
	}
	active, err := st.Retirements().Active(ctx, targetRef)
	switch {
	case errors.Is(err, port.ErrNotFound) && reactivates == "":
		return nil
	case err == nil && active.PlanID == reactivates && !active.CompletedAt.IsZero():
		return nil
	case err == nil || errors.Is(err, port.ErrNotFound):
		return ErrTargetRetired
	default:
		return err
	}
}

// acquireTargetLease takes the in-process lock and the Store lease for targetRef.
// Apply and Tick re-acquire per call and release when they return — occupancy
// between ticks is the deploying/paused phase, not a held lease. A second Apply
// against an in-flight canary is refused as ErrTargetBusy.
func (e *Engine) acquireTargetLease(ctx context.Context, targetRef string) (func(), bool, error) {
	localRelease, ok := e.locks.TryAcquire(targetRef)
	if !ok {
		return nil, false, nil
	}
	leases, ok := e.store.(store.LeaseStore)
	if !ok {
		return localRelease, true, nil
	}
	key := "target:" + targetRef
	acquired, err := leases.AcquireLease(ctx, key, e.owner, e.leaseTTL, e.now())
	if err != nil {
		localRelease()
		return nil, false, err
	}
	if !acquired {
		localRelease()
		return nil, false, nil
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = leases.ReleaseLease(context.Background(), key, e.owner)
			localRelease()
		})
	}, true, nil
}

// renewTargetLease extends the target lease this engine holds, before work
// that may take a check's full time bound. Every single check stays under the
// lease's TTL; several in a row did not (#413). A lease that was lost meanwhile
// is reported as ErrTargetBusy, so the caller stops before it acts.
func (e *Engine) renewTargetLease(ctx context.Context, targetRef string) error {
	leases, ok := e.store.(store.LeaseStore)
	if !ok {
		return nil
	}
	held, err := leases.AcquireLease(ctx, "target:"+targetRef, e.owner, e.leaseTTL, e.now())
	if err != nil {
		return err
	}
	if !held {
		return fmt.Errorf("%w: the target lease expired during the canary checks", ErrTargetBusy)
	}
	return nil
}

// WithTargetLease serializes a review with admission of the plan it covers.
func (e *Engine) WithTargetLease(ctx context.Context, ref string, fn func() error) error {
	release, ok, err := e.acquireTargetLease(ctx, ref)
	if err != nil {
		return err
	}
	if !ok {
		return ErrTargetBusy
	}
	defer release()
	return fn()
}
