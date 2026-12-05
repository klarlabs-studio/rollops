// Package testtarget provides Target v1 fixtures for tests that share
// pre-cutover in-memory target doubles.
package testtarget

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"sync"

	"go.klarlabs.de/rollops/internal/config"
	v1 "go.klarlabs.de/rollops/pkg/target"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// Double is the common shape of the in-memory target fixtures.
type Double interface {
	Apply(context.Context, v1.Manifest) (v1.Result, error)
	Observe(context.Context) (v1.Fingerprint, error)
	Health(context.Context) (v1.HealthStatus, error)
}

type differ interface {
	Diff(context.Context, v1.Manifest) (string, error)
}

type renderer interface {
	Render(context.Context, v1.Manifest) ([]byte, error)
	Referenced(v1.Manifest) bool
}

type reaper interface {
	ReapTarget(context.Context) (int, error)
}

type inspector interface {
	Resources(context.Context) ([]v1.Resource, error)
}

type preflighter interface {
	Preflight(context.Context, v1.Manifest) error
}

// Factory binds an existing in-memory test double to the Target v1 contract.
func Factory(kind string, build func(config.Target) (Double, error)) func(config.Target) (*targetv1.Bound, error) {
	return func(cfg config.Target) (*targetv1.Bound, error) {
		inner, err := build(cfg)
		if err != nil {
			return nil, err
		}
		fixture := New(inner, targetv1.Metadata{Kind: kind, Name: cfg.Ref, Version: "1"})
		caps, err := fixture.Capabilities(context.Background())
		if err != nil {
			return nil, err
		}
		return targetv1.NewBound(fixture, caps), nil
	}
}

// Adapter wraps one bound legacy target.
type Adapter struct {
	inner Double
	meta  targetv1.Metadata

	mu      sync.Mutex
	applied map[string]*memo
}

// A memo reserves a key before dispatch and publishes its outcome through done.
type memo struct {
	signature [sha256.Size]byte
	done      chan struct{}
	result    targetv1.ApplyResult
	failed    bool
}

// New adapts t. The metadata is supplied by the host because legacy targets carry
// none: a legacy target knows how to act on its substrate and nothing about how it
// was named in configuration.
func New(t Double, meta targetv1.Metadata) *Adapter {
	return &Adapter{inner: t, meta: meta, applied: map[string]*memo{}}
}

// Metadata identifies the target.
func (a *Adapter) Metadata() targetv1.Metadata { return a.meta }

func targetFailure(op, phase string, cause error) error {
	failure := &targetv1.Error{
		Kind: targetv1.KindOf(cause), Op: op, Message: phase + " failed", Err: cause,
	}
	var typed *targetv1.Error
	if failure.Kind != targetv1.KindInternal {
		failure.Message += " (" + string(failure.Kind) + ")"
	}
	if errors.As(cause, &typed) {
		failure.Capability = typed.Capability
		failure.IdempotencyKey = typed.IdempotencyKey
	}
	return failure
}

// Capabilities reports what this legacy target can do. HealthObservation is always
// true because Health is mandatory in the legacy interface. NativeRollback is always false
// because the legacy interface has no rollback at all — the engine rolls back by applying the
// previous desired state, and saying so is what lets it keep doing that.
func (a *Adapter) Capabilities(ctx context.Context) (targetv1.Capabilities, error) {
	if err := targetv1.Abandoned(ctx, "Capabilities"); err != nil {
		return targetv1.Capabilities{}, err
	}
	caps := targetv1.Capabilities{HealthObservation: true}
	if _, ok := a.inner.(differ); ok {
		caps.DriftDetection = true
	}
	if _, ok := a.inner.(reaper); ok {
		caps.Prune = true
	}
	return caps, nil
}

// Inspect reports the live inventory. A legacy target without an Inspector still
// has a fingerprint; an empty inventory is the truthful answer rather than a
// failure, because Inspect is mandatory in the typed contract and legacy targets cannot all list.
func (a *Adapter) Inspect(ctx context.Context, req targetv1.InspectRequest) (targetv1.ObservedState, error) {
	if err := targetv1.Abandoned(ctx, "Inspect"); err != nil {
		return targetv1.ObservedState{}, err
	}
	fp, err := a.inner.Observe(ctx)
	if err != nil {
		return targetv1.ObservedState{}, targetFailure("Inspect", "observe", err)
	}
	state := targetv1.ObservedState{Fingerprint: fp.Value, Meta: fp.Meta}
	insp, ok := a.inner.(inspector)
	if !ok || req.FingerprintOnly {
		return state, nil
	}
	if err := targetv1.Abandoned(ctx, "Inspect"); err != nil {
		return targetv1.ObservedState{}, err
	}
	rs, err := insp.Resources(ctx)
	if err != nil {
		return targetv1.ObservedState{}, targetFailure("Inspect", "resources", err)
	}
	for _, r := range rs {
		state.Resources = append(state.Resources, targetv1.Resource{
			Kind:      r.Kind,
			Name:      r.Name,
			Namespace: r.Namespace,
			Status:    r.Status,
			Parent:    r.Parent,
		})
	}
	return state, nil
}

// Plan assembles the typed contract's single plan call from the three legacy interfaces that each
// answered part of it: Differ says what would change, Renderer says what would
// actually be sent, and Preflighter says whether it would be refused.
func (a *Adapter) Plan(ctx context.Context, req targetv1.PlanRequest) (targetv1.PlanResult, error) {
	if err := targetv1.Abandoned(ctx, "Plan"); err != nil {
		return targetv1.PlanResult{}, err
	}
	if err := req.Validate(); err != nil {
		return targetv1.PlanResult{}, err
	}
	m := manifest(ctx, req.Desired)

	// A target that cannot diff has no way to know whether anything would
	// change. Claiming it would not skips an apply that was needed; claiming
	// it would costs one idempotent apply.
	res := targetv1.PlanResult{Changes: true}

	if d, ok := a.inner.(differ); ok && req.Mode == targetv1.PlanFull {
		diff, err := d.Diff(ctx, m)
		if err != nil {
			return targetv1.PlanResult{}, targetFailure("Plan", "diff", err)
		}
		res.Diff = diff
		res.Changes = diff != ""
	}
	if r, ok := a.inner.(renderer); ok && (req.Mode != targetv1.PlanPreflight || r.Referenced(m)) {
		if err := targetv1.Abandoned(ctx, "Plan"); err != nil {
			return targetv1.PlanResult{}, err
		}
		rendered, err := r.Render(ctx, m)
		if err != nil {
			return targetv1.PlanResult{}, targetFailure("Plan", "render", err)
		}
		res.Rendered = rendered
		// Referenced is v1's way of saying the desired checksum is over a
		// pointer rather than over what the pointer resolved to. The typed contract says it by
		// carrying the second checksum instead, so the host never has to ask
		// why the bytes are what they are.
		if r.Referenced(m) {
			sum := sha256.Sum256(rendered)
			res.RenderedChecksum = hex.EncodeToString(sum[:])
		}
	}
	// A refused preflight is a blocker, not an error: the plan succeeded in
	// establishing that the apply would not.
	if p, ok := a.inner.(preflighter); ok && req.Mode != targetv1.PlanRenderOnly {
		if err := targetv1.Abandoned(ctx, "Plan"); err != nil {
			return targetv1.PlanResult{}, err
		}
		if err := p.Preflight(ctx, m); err != nil {
			if req.Mode == targetv1.PlanPreflight {
				return targetv1.PlanResult{}, targetFailure("Plan", "preflight", err)
			}
			kind := targetv1.KindOf(err)
			switch kind {
			case targetv1.KindCanceled, targetv1.KindTimeout:
				return targetv1.PlanResult{}, targetFailure("Plan", "preflight", err)
			default:
				res.Blockers = append(res.Blockers, "preflight failed: "+string(kind))
			}
		}
	}
	return res, nil
}

// Apply reserves replay keys for the lifetime of this binding. An ambiguous
// provider failure leaves the key reserved because the legacy interface has no durable replay
// protocol. A fresh binding can only rely on the provider converging.
func (a *Adapter) Apply(ctx context.Context, req targetv1.ApplyRequest) (targetv1.ApplyResult, error) {
	if err := targetv1.Abandoned(ctx, "Apply"); err != nil {
		return targetv1.ApplyResult{}, err
	}
	if err := req.Validate(); err != nil {
		return targetv1.ApplyResult{}, err
	}

	encoded, err := json.Marshal(req.Desired)
	if err != nil {
		return targetv1.ApplyResult{}, targetFailure("Apply", "encode desired state", err)
	}
	signature := sha256.Sum256(encoded)
	a.mu.Lock()
	if err := targetv1.Abandoned(ctx, "Apply"); err != nil {
		a.mu.Unlock()
		return targetv1.ApplyResult{}, err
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
		return targetv1.ApplyResult{}, targetFailure("Apply", "apply", err)
	}
	prior.result = targetv1.ApplyResult{Changed: out.Changed, Detail: out.Detail}
	prior.failed = false
	return prior.result, nil
}

func (m *memo) replay(ctx context.Context, key string, signature [sha256.Size]byte) (targetv1.ApplyResult, error) {
	if m.signature != signature {
		return targetv1.ApplyResult{}, targetv1.IdempotencyConflict("Apply", key)
	}
	select {
	case <-ctx.Done():
		return targetv1.ApplyResult{}, targetv1.Abandoned(ctx, "Apply")
	case <-m.done:
		if err := targetv1.Abandoned(ctx, "Apply"); err != nil {
			return targetv1.ApplyResult{}, err
		}
		if m.failed {
			return targetv1.ApplyResult{}, &targetv1.Error{
				Kind: targetv1.KindConflict, Op: "Apply", IdempotencyKey: key,
				Message: "previous apply outcome could not be established",
			}
		}
		return m.result, nil
	}
}

// Observe answers in one call what the legacy interface answers in two. That is why the typed contract has no
// Health method: a caller wanted both every time.
func (a *Adapter) Observe(ctx context.Context, req targetv1.ObserveRequest) (targetv1.Observation, error) {
	if err := targetv1.Abandoned(ctx, "Observe"); err != nil {
		return targetv1.Observation{}, err
	}
	var fp v1.Fingerprint
	if !req.HealthOnly {
		var err error
		fp, err = a.inner.Observe(ctx)
		if err != nil {
			return targetv1.Observation{}, targetFailure("Observe", "observe", err)
		}
	}
	if err := targetv1.Abandoned(ctx, "Observe"); err != nil {
		return targetv1.Observation{}, err
	}
	hs, err := a.inner.Health(ctx)
	if err != nil {
		return targetv1.Observation{}, targetFailure("Observe", "health", err)
	}
	return targetv1.Observation{
		Fingerprint: fp.Value,
		Health:      targetv1.HealthStatus{State: targetv1.HealthState(hs.State), Reason: hs.Reason},
		Meta:        fp.Meta,
	}, nil
}

// Rollback is never supported because the legacy interface has no rollback verb.
func (a *Adapter) Rollback(context.Context, targetv1.RollbackRequest) (targetv1.RollbackResult, error) {
	return targetv1.RollbackResult{}, targetv1.Unsupported("Rollback", targetv1.CapabilityNativeRollback)
}

// Promote is never supported because the legacy interface has no progressive-delivery verb. It is
// implemented rather than omitted so that the adapter answers the same way a
// plugin does — by saying no, not by being absent.
func (a *Adapter) Promote(context.Context, targetv1.PromoteRequest) (targetv1.PromoteResult, error) {
	return targetv1.PromoteResult{}, targetv1.Unsupported("Promote", targetv1.CapabilityProgressiveDelivery)
}

// DetectDrift asks the legacy Differ. Drift is a diff that is not empty.
func (a *Adapter) DetectDrift(ctx context.Context, req targetv1.DriftRequest) (targetv1.DriftResult, error) {
	d, ok := a.inner.(differ)
	if !ok {
		return targetv1.DriftResult{}, targetv1.Unsupported("DetectDrift", targetv1.CapabilityDriftDetection)
	}
	if err := targetv1.Abandoned(ctx, "DetectDrift"); err != nil {
		return targetv1.DriftResult{}, err
	}
	diff, err := d.Diff(ctx, manifest(ctx, req.Desired))
	if err != nil {
		return targetv1.DriftResult{}, targetFailure("DetectDrift", "diff", err)
	}
	return targetv1.DriftResult{Drifted: diff != "", Detail: diff}, nil
}

// Prune asks the legacy Reaper.
func (a *Adapter) Prune(ctx context.Context, _ targetv1.PruneRequest) (targetv1.PruneResult, error) {
	r, ok := a.inner.(reaper)
	if !ok {
		return targetv1.PruneResult{}, targetv1.Unsupported("Prune", targetv1.CapabilityPrune)
	}
	if err := targetv1.Abandoned(ctx, "Prune"); err != nil {
		return targetv1.PruneResult{}, err
	}
	removed, err := r.ReapTarget(ctx)
	if err != nil {
		return targetv1.PruneResult{}, targetFailure("Prune", "reap", err)
	}
	return targetv1.PruneResult{Removed: removed}, nil
}

// Close releases what the legacy target holds, and is a no-op for one that holds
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

// manifest converts desired state to the legacy shape. Root does not survive: it is
// ambient local context that the legacy interface excludes from the checksum and from
// the wire, so a target reached through this adapter resolves from Spec the
// same way a plugin-backed one always has.
func manifest(ctx context.Context, d targetv1.DesiredState) v1.Manifest {
	return v1.Manifest{
		Root:     targetv1.LocalRoot(ctx),
		Kind:     d.Kind,
		Spec:     d.Spec,
		Labels:   d.Labels,
		Checksum: d.Checksum,
		Rendered: d.Rendered,
	}
}
