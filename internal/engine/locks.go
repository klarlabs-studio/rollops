package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/deployment"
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
	case err == nil:
		return e.fenced(ctx, active)
	case errors.Is(err, port.ErrNotFound):
		return ErrTargetRetired
	default:
		return err
	}
}

// TargetFencedError says which fence holds a target, and how it ended:
// retired (deleted), relinquished (left as it is, #417), or a retirement
// still pending. It is an ErrTargetRetired.
type TargetFencedError struct {
	TargetRef string
	PlanID    identity.PlanID
	// Ending is the fencing plan's operation: "retire" or "relinquish".
	Ending  string
	Pending bool
}

func (e *TargetFencedError) Error() string {
	switch {
	case e.Pending:
		return fmt.Sprintf("target %s is fenced: a retirement by plan %s is pending; finish or renew it", e.TargetRef, e.PlanID)
	case e.Ending == "relinquish":
		return fmt.Sprintf("target %s is fenced: relinquished by plan %s; RollOps no longer manages it, and only a reviewed reactivation takes it back",
			e.TargetRef, e.PlanID)
	default:
		return fmt.Sprintf("target %s is fenced: retired by plan %s; only a reviewed reactivation takes it back", e.TargetRef, e.PlanID)
	}
}

func (e *TargetFencedError) Unwrap() error { return ErrTargetRetired }

func (e *Engine) fenced(ctx context.Context, active deployment.RetirementIntent) error {
	fence := &TargetFencedError{TargetRef: active.TargetRef, PlanID: active.PlanID, Ending: "retire", Pending: active.CompletedAt.IsZero()}
	if plans, ok := e.store.(interface{ Plans() port.PlanRepository }); ok {
		if p, err := plans.Plans().Get(ctx, active.PlanID); err == nil && len(p.Operations) == 1 {
			fence.Ending = string(p.Operations[0].Kind)
		}
	}
	return fence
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
	// Renewal, not acquisition: a lease that expired, or that another
	// engine took and released meanwhile, is lost (#423).
	held, err := leases.RenewLease(ctx, "target:"+targetRef, e.owner, e.leaseTTL, e.now())
	if err != nil {
		return err
	}
	if !held {
		return fmt.Errorf("%w: the target lease expired during work that outlasted it", ErrTargetBusy)
	}
	return nil
}

// holdTargetLease runs fn, renewing the target lease when it starts, every
// half TTL while it runs, and once more when it returns. fn may take longer
// than the lease lasts: a reviewed database hook may run 30 minutes against
// a 2-minute lease (#422).
//
// leaseErr reports a lease this engine can no longer vouch for: another
// owner holds it, the caller's context ended, or no renewal has succeeded for
// a full TTL. The caller must then stop before it acts on the target and must
// not record an outcome, because another holder may own that decision now.
// fn is not cancelled when the lease is lost: stopping a backup half-way helps
// nobody, and the caller stops right after it.
//
// The renewing goroutine stops however fn ends, a panic or runtime.Goexit
// included; otherwise it would keep the target forever.
func (e *Engine) holdTargetLease(ctx context.Context, targetRef string, fn func() error) (runErr, leaseErr error) {
	held, err := e.renewTargetLeaseWithin(ctx, targetRef, e.now(), nil)
	if err != nil {
		return nil, err
	}
	var (
		renewing sync.WaitGroup
		stopOnce sync.Once
		stop     = make(chan struct{})
		lost     error // written by the goroutine, read after renewing.Wait
	)
	halt := func() {
		stopOnce.Do(func() { close(stop) })
		renewing.Wait()
	}
	defer halt()
	if interval := e.leaseTTL / 2; interval > 0 {
		renewing.Add(1)
		go func() {
			defer renewing.Done()
			tick := time.NewTicker(interval)
			defer tick.Stop()
			for {
				select {
				case <-stop:
					return
				case <-tick.C:
				}
				if held, lost = e.renewTargetLeaseWithin(ctx, targetRef, held, stop); lost != nil {
					return
				}
			}
		}()
	}
	runErr = fn()
	halt()
	if lost != nil {
		return runErr, lost
	}
	_, leaseErr = e.renewTargetLeaseWithin(ctx, targetRef, held, nil)
	return runErr, leaseErr
}

// renewTargetLeaseWithin renews the target lease, retrying an error that may
// pass, such as a busy database, for as long as the last successful renewal
// (held) is less than a TTL ago. Another owner holding the lease
// (ErrTargetBusy) or the caller's context ending (its error) is final at once. A closed stop ends the retries
// without a verdict: the caller renews again itself.
func (e *Engine) renewTargetLeaseWithin(ctx context.Context, targetRef string, held time.Time, stop <-chan struct{}) (time.Time, error) {
	retry := max(e.leaseTTL/8, time.Millisecond)
	for {
		err := e.renewTargetLease(ctx, targetRef)
		switch {
		case err == nil:
			return e.now(), nil
		case errors.Is(err, ErrTargetBusy):
			return held, err
		case ctx.Err() != nil:
			return held, ctx.Err()
		case e.now().Sub(held) >= e.leaseTTL:
			return held, fmt.Errorf("%w: the target lease could not be renewed for a full lease period: %w", ErrTargetBusy, err)
		}
		select {
		case <-ctx.Done():
			return held, ctx.Err()
		case <-stop:
			return held, nil
		case <-time.After(retry):
		}
	}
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
