// Package stamped implements typed file deployments using a remote checksum marker.
package stamped

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"

	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// Backend supplies the transport operations for a file deployment.
type Backend struct {
	Read     func(context.Context, string) ([]byte, error)
	Write    func(context.Context, string, []byte) error
	Health   func(context.Context) (targetv1.HealthStatus, error)
	Closer   io.Closer
	NotFound error
}

// Target deploys a payload and records its checksum through a Backend.
type Target struct {
	meta       targetv1.Metadata
	backend    Backend
	deployPath string
	stampPath  string

	// Serialize applies so two requests on one binding cannot interleave their
	// payload and stamp writes. Readers and health checks use the transport directly.
	applying chan struct{}
	replays  map[string]applyRecord
}

type applyRecord struct {
	digest   [sha256.Size]byte
	result   targetv1.ApplyResult
	complete bool
}

// New binds a file deployment to a transport and its configured paths.
func New(meta targetv1.Metadata, deployPath, stampPath string, backend Backend) *Target {
	return &Target{
		meta: meta, backend: backend, deployPath: deployPath, stampPath: stampPath,
		applying: make(chan struct{}, 1), replays: make(map[string]applyRecord),
	}
}

// Bind resolves the capabilities of this file deployment.
func (t *Target) Bind() *targetv1.Bound { return targetv1.NewBound(t, capabilities) }

var capabilities = targetv1.Capabilities{HealthObservation: true}

func (t *Target) Metadata() targetv1.Metadata { return t.meta }

func (t *Target) Capabilities(ctx context.Context) (targetv1.Capabilities, error) {
	if err := targetv1.Abandoned(ctx, "Capabilities"); err != nil {
		return targetv1.Capabilities{}, err
	}
	return capabilities, nil
}

func (t *Target) Inspect(ctx context.Context, _ targetv1.InspectRequest) (targetv1.ObservedState, error) {
	checksum, err := t.checksum(ctx, "Inspect")
	return targetv1.ObservedState{Fingerprint: checksum}, err
}

func (t *Target) Plan(ctx context.Context, req targetv1.PlanRequest) (targetv1.PlanResult, error) {
	if err := targetv1.Abandoned(ctx, "Plan"); err != nil {
		return targetv1.PlanResult{}, err
	}
	if err := req.Validate(); err != nil {
		return targetv1.PlanResult{}, err
	}
	// The stamp records the last applied payload. It cannot provide a live diff.
	return targetv1.PlanResult{Changes: true}, nil
}

func (t *Target) Apply(ctx context.Context, req targetv1.ApplyRequest) (targetv1.ApplyResult, error) {
	if err := targetv1.Abandoned(ctx, "Apply"); err != nil {
		return targetv1.ApplyResult{}, err
	}
	if err := req.Validate(); err != nil {
		return targetv1.ApplyResult{}, err
	}
	select {
	case t.applying <- struct{}{}:
		defer func() { <-t.applying }()
	case <-ctx.Done():
		return targetv1.ApplyResult{}, targetv1.Abandoned(ctx, "Apply")
	}
	if err := targetv1.Abandoned(ctx, "Apply"); err != nil {
		return targetv1.ApplyResult{}, err
	}

	encoded, err := json.Marshal(req.Desired)
	if err != nil {
		return targetv1.ApplyResult{}, failure("Apply", "encode desired state", err)
	}
	digest := sha256.Sum256(encoded)
	key := req.IdempotencyKey
	if prior, ok := t.replays[key]; ok {
		switch {
		case prior.digest != digest:
			return targetv1.ApplyResult{}, targetv1.IdempotencyConflict("Apply", key)
		case !prior.complete:
			return targetv1.ApplyResult{}, &targetv1.Error{
				Kind: targetv1.KindConflict, Op: "Apply", IdempotencyKey: key,
				Message: "previous apply outcome could not be established",
			}
		default:
			return prior.result, nil
		}
	}

	checksum, err := t.checksum(ctx, "Apply")
	if err != nil {
		return targetv1.ApplyResult{}, err
	}
	if req.Desired.Checksum != "" && checksum == req.Desired.Checksum {
		result := targetv1.ApplyResult{Detail: "already at desired checksum"}
		t.replays[key] = applyRecord{digest: digest, result: result, complete: true}
		return result, nil
	}
	if err := targetv1.Abandoned(ctx, "Apply"); err != nil {
		return targetv1.ApplyResult{}, err
	}

	// Reserve the key before the first write. A failed transfer can leave
	// remote state uncertain, so replay on this binding reports a conflict.
	t.replays[key] = applyRecord{digest: digest}
	// Clear a previous stamp before replacing its payload. If an interruption
	// leaves a partial payload, a subsequent rollback must rewrite the file.
	if checksum != "" {
		if err := t.backend.Write(ctx, t.stampPath, nil); err != nil {
			return targetv1.ApplyResult{}, failure("Apply", "clear checksum stamp", err)
		}
		if err := targetv1.Abandoned(ctx, "Apply"); err != nil {
			return targetv1.ApplyResult{}, err
		}
	}
	if err := t.backend.Write(ctx, t.deployPath, req.Desired.Spec); err != nil {
		return targetv1.ApplyResult{}, failure("Apply", "write payload", err)
	}
	if err := targetv1.Abandoned(ctx, "Apply"); err != nil {
		return targetv1.ApplyResult{}, err
	}
	if err := t.backend.Write(ctx, t.stampPath, []byte(req.Desired.Checksum)); err != nil {
		return targetv1.ApplyResult{}, failure("Apply", "write checksum stamp", err)
	}
	result := targetv1.ApplyResult{Changed: true, Detail: "deployed " + t.meta.Kind + " payload"}
	t.replays[key] = applyRecord{digest: digest, result: result, complete: true}
	return result, nil
}

func (t *Target) Observe(ctx context.Context, req targetv1.ObserveRequest) (targetv1.Observation, error) {
	var checksum string
	if !req.HealthOnly {
		var err error
		checksum, err = t.checksum(ctx, "Observe")
		if err != nil {
			return targetv1.Observation{}, err
		}
	}
	if err := targetv1.Abandoned(ctx, "Observe"); err != nil {
		return targetv1.Observation{}, err
	}
	health, err := t.backend.Health(ctx)
	if err != nil {
		return targetv1.Observation{}, failure("Observe", "check health", err)
	}
	return targetv1.Observation{Fingerprint: checksum, Health: health}, nil
}

func (t *Target) Rollback(ctx context.Context, _ targetv1.RollbackRequest) (targetv1.RollbackResult, error) {
	if err := targetv1.Abandoned(ctx, "Rollback"); err != nil {
		return targetv1.RollbackResult{}, err
	}
	return targetv1.RollbackResult{}, targetv1.Unsupported("Rollback", targetv1.CapabilityNativeRollback)
}

func (t *Target) Close() error {
	if t.backend.Closer == nil {
		return nil
	}
	return t.backend.Closer.Close()
}

func (t *Target) checksum(ctx context.Context, op string) (string, error) {
	if err := targetv1.Abandoned(ctx, op); err != nil {
		return "", err
	}
	stamp, err := t.backend.Read(ctx, t.stampPath)
	if err != nil && !errors.Is(err, t.backend.NotFound) {
		return "", failure(op, "read checksum stamp", err)
	}
	return string(stamp), nil
}

func failure(op, action string, err error) error {
	return targetv1.Failf(targetv1.KindOf(err), op, err, "%s failed", action)
}
