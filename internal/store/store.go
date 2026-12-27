// Package store defines the persistence boundary for runtime state.
//
// The Store is NOT the source of truth for desired state — Git is. It holds
// observed state, in-flight rollouts, schedules, freeze, and history. The
// shipped backend is SQLite (single-file, single-binary friendly). Postgres
// and mnemos backends are not implemented.
package store

import (
	"context"
	"errors"
	"time"

	"go.klarlabs.de/rollops/internal/rollout"
)

// ErrNotFound is returned by lookups when the requested record does not exist.
var ErrNotFound = errors.New("store: not found")

// Store persists runtime rollout state behind a single interface so a
// future backend can swap without changing callers. SQLite is the only
// shipped implementation.
type Store interface {
	// SaveRollout persists a rollout's current statekit state. Called on every
	// transition so an interrupted rollout resumes or rolls back deterministically.
	SaveRollout(ctx context.Context, r rollout.Rollout) error

	// SaveDatabaseCheckpoint replaces a rollout's reviewed database hook
	// checkpoint, and nothing else, only if the run recorded for stage
	// ("forward" or "reverse") is still expectedRunID ("" for none). It
	// reports whether it wrote; false means another run superseded it.
	SaveDatabaseCheckpoint(ctx context.Context, rolloutID string, checkpoint []byte, stage, expectedRunID string) (bool, error)
	// LoadRollout retrieves a rollout by id.
	LoadRollout(ctx context.Context, id string) (rollout.Rollout, error)

	// ListRollouts returns the most recent rollouts, newest first (limit<=0 → all).
	ListRollouts(ctx context.Context, limit int) ([]rollout.Rollout, error)

	// SaveObservedState records the fingerprint the reconciler observed for a
	// target, upserting by target ref. Observed state is runtime truth; desired
	// state always comes from Git, never the Store.
	SaveObservedState(ctx context.Context, s rollout.TargetState) error

	// ObservedState returns the last observed fingerprint for a target,
	// against which the reconciler diffs desired state to detect drift.
	// Returns ErrNotFound if the target has never been observed.
	ObservedState(ctx context.Context, targetRef string) (rollout.Fingerprint, error)

	// SaveWatchObservation records the result of a watch's drift check for a
	// target, unless a check that started later is already recorded. It
	// reports whether it was stored.
	SaveWatchObservation(ctx context.Context, o rollout.WatchObservation) (bool, error)

	// WatchObservations returns the latest recorded watch check of every
	// target, keyed by target ref. It backs whole-fleet drift reporting.
	WatchObservations(ctx context.Context) (map[string]rollout.WatchObservation, error)

	// PhaseEnteredAt returns, per rollout ID, its latest phase and when it
	// entered that phase: the first history record of the latest unbroken run
	// of that phase. Later saves in the same phase do not move it.
	PhaseEnteredAt(ctx context.Context, rollouts []rollout.Rollout) (map[string]rollout.PhaseSince, error)

	// LatestRollouts returns the most recently updated rollout of every
	// target, newest first.
	LatestRollouts(ctx context.Context) ([]rollout.Rollout, error)

	// History returns the audit/history records for a target, newest first.
	History(ctx context.Context, targetRef string) ([]rollout.RolloutRecord, error)

	// SaveFreeze persists the emergency kill-switch. A restart must restore
	// this row — an in-memory freeze that dies with the process is not a freeze.
	SaveFreeze(ctx context.Context, f FreezeState) error

	// LoadFreeze returns the persisted kill-switch. Missing row is inactive
	// (zero value), not ErrNotFound, so boot can restore unconditionally.
	LoadFreeze(ctx context.Context) (FreezeState, error)
}

// FreezeState is the durable emergency kill-switch. Git does not hold this —
// it is operator runtime state, like an in-flight rollout.
type FreezeState struct {
	Active bool
	Reason string
	By     rollout.Identity
	At     time.Time
}

// LeaseStore is an optional runtime coordination extension for stores that can
// provide cross-process leases. It is deliberately separate from Store so simple
// backends can remain lean while SQLite (and a future shared backend) can
// coordinate multiple rollopsd instances.
type LeaseStore interface {
	AcquireLease(ctx context.Context, key, owner string, ttl time.Duration, now time.Time) (bool, error)
	// RenewLease extends a lease owner still holds without a break: it fails
	// for a lease that expired, or that another owner took, even if that
	// owner has released it since.
	RenewLease(ctx context.Context, key, owner string, ttl time.Duration, now time.Time) (bool, error)
	ReleaseLease(ctx context.Context, key, owner string) error
}
