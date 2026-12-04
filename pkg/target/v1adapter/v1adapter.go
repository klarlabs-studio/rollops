// Package v1adapter presents a pkg/target (v1) implementation as a
// pkg/target/v2 one, so that v2 can be introduced without every target
// migrating in the same release (§9.6, ADR-0006).
//
// It derives capabilities by asserting the v1 optional subinterfaces. That is
// the one place a type assertion on a target is still correct, and it is
// correct because both sides are in this process, on a value this code holds
// — which is exactly what stops being true once the target is a subprocess.
//
// Failures keep the kind their cause carried. A v1 target that returns a plain
// error still reads as KindInternal, which is what KindOf says of anything it
// does not recognise; one that already speaks v2's vocabulary, or that returns
// a context error, is not flattened on the way through. The adapter cannot
// classify a v1 error itself, and a kind that callers branch on is not
// something to put behind a heuristic.
package v1adapter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"sync"

	v1 "go.klarlabs.de/rollops/pkg/target"
	targetv2 "go.klarlabs.de/rollops/pkg/target/v2"
)

// Adapter wraps one bound v1 target.
type Adapter struct {
	inner v1.Target
	meta  targetv2.Metadata

	mu      sync.Mutex
	applied map[string]*memo
}

// A memo reserves a key before dispatch and publishes its outcome through done.
type memo struct {
	signature [sha256.Size]byte
	done      chan struct{}
	result    targetv2.ApplyResult
	failed    bool
}

// New adapts t. The metadata is supplied by the host because v1 targets carry
// none: a v1 target knows how to act on its substrate and nothing about how it
// was named in configuration.
func New(t v1.Target, meta targetv2.Metadata) *Adapter {
	return &Adapter{inner: t, meta: meta, applied: map[string]*memo{}}
}

// Metadata identifies the target.
func (a *Adapter) Metadata() targetv2.Metadata { return a.meta }

func targetFailure(op, phase string, cause error) error {
	failure := &targetv2.Error{
		Kind: targetv2.KindOf(cause), Op: op, Message: phase + " failed", Err: cause,
	}
	var typed *targetv2.Error
	if failure.Kind != targetv2.KindInternal {
		failure.Message += " (" + string(failure.Kind) + ")"
	}
	if errors.As(cause, &typed) {
		failure.Capability = typed.Capability
		failure.IdempotencyKey = typed.IdempotencyKey
	}
	return failure
}

// Capabilities reports what this v1 target can do. HealthObservation is always
// true because Health is mandatory in v1. NativeRollback is always false
// because v1 has no rollback at all — the engine rolls back by applying the
// previous desired state, and saying so is what lets it keep doing that.
func (a *Adapter) Capabilities(ctx context.Context) (targetv2.Capabilities, error) {
	if err := targetv2.Abandoned(ctx, "Capabilities"); err != nil {
		return targetv2.Capabilities{}, err
	}
	caps := targetv2.Capabilities{HealthObservation: true}
	if _, ok := a.inner.(v1.Differ); ok {
		caps.DriftDetection = true
	}
	if _, ok := a.inner.(v1.Reaper); ok {
		caps.Prune = true
	}
	return caps, nil
}

// Inspect reports the live inventory. A v1 target without an Inspector still
// has a fingerprint; an empty inventory is the truthful answer rather than a
// failure, because Inspect is mandatory in v2 and v1 targets cannot all list.
func (a *Adapter) Inspect(ctx context.Context, req targetv2.InspectRequest) (targetv2.ObservedState, error) {
	if err := targetv2.Abandoned(ctx, "Inspect"); err != nil {
		return targetv2.ObservedState{}, err
	}
	fp, err := a.inner.Observe(ctx)
	if err != nil {
		return targetv2.ObservedState{}, targetFailure("Inspect", "observe", err)
	}
	state := targetv2.ObservedState{Fingerprint: fp.Value, Meta: fp.Meta}
	insp, ok := a.inner.(v1.Inspector)
	if !ok || req.FingerprintOnly {
		return state, nil
	}
	if err := targetv2.Abandoned(ctx, "Inspect"); err != nil {
		return targetv2.ObservedState{}, err
	}
	rs, err := insp.Resources(ctx)
	if err != nil {
		return targetv2.ObservedState{}, targetFailure("Inspect", "resources", err)
	}
	for _, r := range rs {
		state.Resources = append(state.Resources, targetv2.Resource{
			Kind:      r.Kind,
			Name:      r.Name,
			Namespace: r.Namespace,
			Status:    r.Status,
			Parent:    r.Parent,
		})
	}
	return state, nil
}

// Plan assembles v2's single plan call from the three v1 interfaces that each
// answered part of it: Differ says what would change, Renderer says what would
// actually be sent, and Preflighter says whether it would be refused.
func (a *Adapter) Plan(ctx context.Context, req targetv2.PlanRequest) (targetv2.PlanResult, error) {
	if err := targetv2.Abandoned(ctx, "Plan"); err != nil {
		return targetv2.PlanResult{}, err
	}
	if err := req.Validate(); err != nil {
		return targetv2.PlanResult{}, err
	}
	m := manifest(ctx, req.Desired)

	// A target that cannot diff has no way to know whether anything would
	// change. Claiming it would not skips an apply that was needed; claiming
	// it would costs one idempotent apply.
	res := targetv2.PlanResult{Changes: true}

	if d, ok := a.inner.(v1.Differ); ok && req.Mode == targetv2.PlanFull {
		diff, err := d.Diff(ctx, m)
		if err != nil {
			return targetv2.PlanResult{}, targetFailure("Plan", "diff", err)
		}
		res.Diff = diff
		res.Changes = diff != ""
	}
	if r, ok := a.inner.(v1.Renderer); ok && (req.Mode != targetv2.PlanPreflight || r.Referenced(m)) {
		if err := targetv2.Abandoned(ctx, "Plan"); err != nil {
			return targetv2.PlanResult{}, err
		}
		rendered, err := r.Render(ctx, m)
		if err != nil {
			return targetv2.PlanResult{}, targetFailure("Plan", "render", err)
		}
		res.Rendered = rendered
		// Referenced is v1's way of saying the desired checksum is over a
		// pointer rather than over what the pointer resolved to. v2 says it by
		// carrying the second checksum instead, so the host never has to ask
		// why the bytes are what they are.
		if r.Referenced(m) {
			sum := sha256.Sum256(rendered)
			res.RenderedChecksum = hex.EncodeToString(sum[:])
		}
	}
	// A refused preflight is a blocker, not an error: the plan succeeded in
	// establishing that the apply would not.
	if p, ok := a.inner.(v1.Preflighter); ok && req.Mode != targetv2.PlanRenderOnly {
		if err := targetv2.Abandoned(ctx, "Plan"); err != nil {
			return targetv2.PlanResult{}, err
		}
		if err := p.Preflight(ctx, m); err != nil {
			if req.Mode == targetv2.PlanPreflight {
				return targetv2.PlanResult{}, targetFailure("Plan", "preflight", err)
			}
			kind := targetv2.KindOf(err)
			switch kind {
			case targetv2.KindCanceled, targetv2.KindTimeout:
				return targetv2.PlanResult{}, targetFailure("Plan", "preflight", err)
			default:
				res.Blockers = append(res.Blockers, "preflight failed: "+string(kind))
			}
		}
	}
	return res, nil
}

// Apply reserves replay keys for the lifetime of this binding. An ambiguous
// provider failure leaves the key reserved because v1 has no durable replay
// protocol. A fresh binding can only rely on the provider converging.
func (a *Adapter) Apply(ctx context.Context, req targetv2.ApplyRequest) (targetv2.ApplyResult, error) {
	if err := targetv2.Abandoned(ctx, "Apply"); err != nil {
		return targetv2.ApplyResult{}, err
	}
	if err := req.Validate(); err != nil {
		return targetv2.ApplyResult{}, err
	}

	encoded, err := json.Marshal(req.Desired)
	if err != nil {
		return targetv2.ApplyResult{}, targetFailure("Apply", "encode desired state", err)
	}
	signature := sha256.Sum256(encoded)
	a.mu.Lock()
	if err := targetv2.Abandoned(ctx, "Apply"); err != nil {
		a.mu.Unlock()
		return targetv2.ApplyResult{}, err
	}
	prior, seen := a.applied[req.IdempotencyKey]
	if !seen {
		prior = &memo{signature: signature, done: make(chan struct{})}
		a.applied[req.IdempotencyKey] = prior
	}
	a.mu.Unlock()
	if seen {
		return prior.replay(ctx, req.IdempotencyKey, signature)
	}

	defer close(prior.done)
	prior.failed = true
	out, err := a.inner.Apply(ctx, manifest(ctx, req.Desired))
	if err != nil {
		return targetv2.ApplyResult{}, targetFailure("Apply", "apply", err)
	}
	prior.result = targetv2.ApplyResult{Changed: out.Changed, Detail: out.Detail}
	prior.failed = false
	return prior.result, nil
}

func (m *memo) replay(ctx context.Context, key string, signature [sha256.Size]byte) (targetv2.ApplyResult, error) {
	if m.signature != signature {
		return targetv2.ApplyResult{}, targetv2.IdempotencyConflict("Apply", key)
	}
	select {
	case <-ctx.Done():
		return targetv2.ApplyResult{}, targetv2.Abandoned(ctx, "Apply")
	case <-m.done:
		if err := targetv2.Abandoned(ctx, "Apply"); err != nil {
			return targetv2.ApplyResult{}, err
		}
		if m.failed {
			return targetv2.ApplyResult{}, &targetv2.Error{
				Kind: targetv2.KindConflict, Op: "Apply", IdempotencyKey: key,
				Message: "previous apply outcome could not be established",
			}
		}
		return m.result, nil
	}
}

// Observe answers in one call what v1 answers in two. That is why v2 has no
// Health method: a caller wanted both every time.
func (a *Adapter) Observe(ctx context.Context, req targetv2.ObserveRequest) (targetv2.Observation, error) {
	if err := targetv2.Abandoned(ctx, "Observe"); err != nil {
		return targetv2.Observation{}, err
	}
	var fp v1.Fingerprint
	if !req.HealthOnly {
		var err error
		fp, err = a.inner.Observe(ctx)
		if err != nil {
			return targetv2.Observation{}, targetFailure("Observe", "observe", err)
		}
	}
	if err := targetv2.Abandoned(ctx, "Observe"); err != nil {
		return targetv2.Observation{}, err
	}
	hs, err := a.inner.Health(ctx)
	if err != nil {
		return targetv2.Observation{}, targetFailure("Observe", "health", err)
	}
	return targetv2.Observation{
		Fingerprint: fp.Value,
		Health:      targetv2.HealthStatus{State: targetv2.HealthState(hs.State), Reason: hs.Reason},
		Meta:        fp.Meta,
	}, nil
}

// Rollback is never supported: v1 has no rollback verb.
func (a *Adapter) Rollback(context.Context, targetv2.RollbackRequest) (targetv2.RollbackResult, error) {
	return targetv2.RollbackResult{}, targetv2.Unsupported("Rollback", targetv2.CapabilityNativeRollback)
}

// Promote is never supported: v1 has no progressive-delivery verb. It is
// implemented rather than omitted so that the adapter answers the same way a
// plugin does — by saying no, not by being absent.
func (a *Adapter) Promote(context.Context, targetv2.PromoteRequest) (targetv2.PromoteResult, error) {
	return targetv2.PromoteResult{}, targetv2.Unsupported("Promote", targetv2.CapabilityProgressiveDelivery)
}

// DetectDrift asks the v1 Differ. Drift is a diff that is not empty.
func (a *Adapter) DetectDrift(ctx context.Context, req targetv2.DriftRequest) (targetv2.DriftResult, error) {
	d, ok := a.inner.(v1.Differ)
	if !ok {
		return targetv2.DriftResult{}, targetv2.Unsupported("DetectDrift", targetv2.CapabilityDriftDetection)
	}
	if err := targetv2.Abandoned(ctx, "DetectDrift"); err != nil {
		return targetv2.DriftResult{}, err
	}
	diff, err := d.Diff(ctx, manifest(ctx, req.Desired))
	if err != nil {
		return targetv2.DriftResult{}, targetFailure("DetectDrift", "diff", err)
	}
	return targetv2.DriftResult{Drifted: diff != "", Detail: diff}, nil
}

// Prune asks the v1 Reaper.
func (a *Adapter) Prune(ctx context.Context, _ targetv2.PruneRequest) (targetv2.PruneResult, error) {
	r, ok := a.inner.(v1.Reaper)
	if !ok {
		return targetv2.PruneResult{}, targetv2.Unsupported("Prune", targetv2.CapabilityPrune)
	}
	if err := targetv2.Abandoned(ctx, "Prune"); err != nil {
		return targetv2.PruneResult{}, err
	}
	removed, err := r.ReapTarget(ctx)
	if err != nil {
		return targetv2.PruneResult{}, targetFailure("Prune", "reap", err)
	}
	return targetv2.PruneResult{Removed: removed}, nil
}

// Close releases what the v1 target holds, and is a no-op for one that holds
// nothing. Without it the adapter is one more layer that forwards the contract
// and swallows everything beside it: the binding looks for a closer and finds
// the adapter rather than the target behind it, so whatever the target held
// would leak — and leak silently, because a leaked resource still answers.
func (a *Adapter) Close() error {
	if c, ok := a.inner.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// manifest converts desired state to v1's shape. Root does not survive: it is
// ambient local context that v1 already excludes from the checksum and from
// the wire, so a target reached through this adapter resolves from Spec the
// same way a plugin-backed one always has.
func manifest(ctx context.Context, d targetv2.DesiredState) v1.Manifest {
	return v1.Manifest{
		Root:     targetv2.LocalRoot(ctx),
		Kind:     d.Kind,
		Spec:     d.Spec,
		Labels:   d.Labels,
		Checksum: d.Checksum,
		Rendered: d.Rendered,
	}
}
