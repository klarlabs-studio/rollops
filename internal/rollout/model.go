// Package rollout holds the core runtime entities of a rollout — the state
// the engine drives through the statekit lifecycle and persists via the Store.
//
// Git holds *desired* state; these entities are *runtime* state (in-flight
// rollouts, observed fingerprints, schedules, history). Desired state is
// always reconstructable from Git, so losing the Store degrades history but
// never corrupts what should be deployed.
package rollout

import (
	"time"
)

// Phase is the statekit lifecycle state of a rollout.
//
//	pending → validating → [risk gate] → deploying → verifying → promoted
//	                           │                                    │
//	                           ▼                                    ▼
//	                     awaiting-approval                     rolled-back
type Phase string

const (
	PhasePending          Phase = "pending"
	PhaseValidating       Phase = "validating"
	PhaseAwaitingApproval Phase = "awaiting-approval"
	PhaseDeploying        Phase = "deploying"
	PhasePaused           Phase = "paused"
	PhaseVerifying        Phase = "verifying"
	PhasePromoted         Phase = "promoted"
	PhaseRollingBack      Phase = "rolling-back"
	PhaseRolledBack       Phase = "rolled-back"
	PhaseCancelled        Phase = "cancelled"
	PhaseFailed           Phase = "failed"
)

// Settled reports whether the phase asserts its Desired as the live baseline —
// the two terminal states (promoted and rolled-back; rollback persists the
// restored manifest as Desired). Drift detection only fires for settled phases.
func (p Phase) Settled() bool {
	return p == PhasePromoted || p == PhaseRolledBack
}

// Active reports whether a rollout is in flight — moving through the lifecycle
// or held mid-rollout (a paused canary). Drives in-flight UI and attention.
func (p Phase) Active() bool {
	switch p {
	case PhasePending, PhaseValidating, PhaseDeploying, PhasePaused, PhaseVerifying, PhaseRollingBack:
		return true
	default:
		return false
	}
}

// Degraded reports whether a rollout failed or was rolled back.
func (p Phase) Degraded() bool {
	return p == PhaseRolledBack || p == PhaseFailed
}

// Strategy is the progressive-delivery shape of a rollout.
type Strategy string

const (
	StrategyRolling   Strategy = "rolling"
	StrategyCanary    Strategy = "canary"
	StrategyBlueGreen Strategy = "blue-green"
	StrategyDirect    Strategy = "direct"
)

// Rollout is a single in-flight or completed deployment of one target.
type Rollout struct {
	ID        string
	TargetRef string   // stable identity of the target being deployed
	Phase     Phase    // current statekit state
	Strategy  Strategy // progressive-delivery strategy
	Desired   Manifest // desired state pulled from Git
	RiskScore float64  // decision-kit blast-radius score
	Initiator Identity // who/what started this (full attribution)
	Note      string   // latest transition note, persisted on the row + to history
	// Progressive step progress, persisted per health-gated step so operator
	// surfaces can show "canary 2/3 (50%)" while a rollout bakes. Zero values
	// mean the strategy has not started stepping (or predates this field).
	StepIndex  int // 1-based step currently passed
	StepTotal  int // total steps in the resolved plan
	StepWeight int // traffic percentage of the current step
	// Database hooks captured at deploy time so any later rollback — manual or
	// agent-driven, not only the auto path that still holds the config — can run
	// them, and so a rollback can be gated on migration backward-compatibility.
	// Mirror config without coupling this model to the config package.
	DBRollbackCmd        []string // reverse (down) command; empty means no hook
	DBRollbackTimeout    string
	DBMigrateCmd         []string // forward migration command; empty means none
	DBMigrateTimeout     string
	DBMigrateWhen        string // pre-deploy (default) | post-promote
	DBBackwardCompatible bool   // migration declared safe for the previous app version
	// Progressive-delivery descriptors captured at deploy time as opaque JSON
	// (config.TrafficRouting / config.FeatureFlags), so a later rollback — auto,
	// manual, or agent-driven — can reset the delivery plane (traffic → stable,
	// flag disabled) without the config in hand. Empty means that delivery
	// mechanism was not configured. Opaque bytes keep this model decoupled from
	// the config package, mirroring the DB-hook capture above.
	DeliveryTraffic []byte
	DeliveryFlag    []byte
	// ReviewedDatabase holds the v1 hook names, exact digests and execution state.
	ReviewedDatabase []byte
	// ReviewedPrune holds exact target identities and the cleanup write checkpoint.
	ReviewedPrune []byte
	// Analysis holds the captured metric-analysis descriptor (config.Analysis)
	// as JSON for the post-deploy verification check.
	Analysis []byte
	// RollbackBlocked says why auto-rollback must not run for this rollout, or
	// is empty when it may. Decided before deploying, while the prior state is
	// still observable: auto-rollback restores the last manifest rollops
	// recorded, and when the target was changed outside rollops that manifest
	// was not what was running — restoring it would replace a working service
	// with an old one. A blocked rollout that fails is left for a human.
	RollbackBlocked string
	// SmokeTest holds the captured smoke-test descriptor (config.SmokeTest)
	// as JSON for the post-deploy verification check.
	SmokeTest []byte
	// StepperSnap is opaque JSON of an in-flight canary machine (resolved plan,
	// statekit snapshot, step entered-at). Empty when the rollout is not
	// tick-driven — settled, awaiting approval, or predating the stepper.
	StepperSnap []byte
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Identity is the immutable attribution of who initiated an action —
// a human, a CI run, or a named agent. Captured for every transition.
type Identity struct {
	Kind   string   // "human" | "agent" | "ci"
	Name   string   // user id, agent name, or pipeline id
	Groups []string // external identity groups, when supplied by an IdP
}

// TargetState is the last observed fingerprint for a target, used for drift.
type TargetState struct {
	TargetRef  string
	Observed   Fingerprint
	ObservedAt time.Time
}

// WatchObservation is the result of one drift check by a watch: what the
// drift report, the dashboard, the API and the alerts show for the target.
// Expected and Observed are provider-safe digests, never raw fingerprints.
type WatchObservation struct {
	TargetRef string
	Drifted   bool
	// PayloadCompared is true when the live payload was compared as well as
	// the fingerprint (not a marker-only check).
	PayloadCompared bool
	Expected        string
	Observed        string
	// StartedAt is when the check began. A check that began before a rollout
	// settled says nothing about that rollout.
	StartedAt time.Time
}

// PhaseSince is a rollout's current phase and when it entered it.
type PhaseSince struct {
	Phase Phase
	Since time.Time
}

// RolloutRecord is an audit/history entry — believed-vs-actual over time.
type RolloutRecord struct {
	Sequence  int64 `json:"-"`
	RolloutID string
	TargetRef string
	Phase     Phase
	Note      string
	Initiator Identity
	At        time.Time
}

// Dependency is a directed edge in the deployment DAG: From must complete
// before To. The same graph feeds the blast-radius risk signal.
type Dependency struct {
	From string // target ref that must complete first
	To   string // target ref that depends on From
}
