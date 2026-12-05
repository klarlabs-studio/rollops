package plugin

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

// Reviewed feature flag tools use the existing v1 plugin protocol.
const (
	ToolInspectFlag       = "inspect_flag"
	ToolApplyReviewedFlag = "apply_reviewed_flag"
)

// FlagRef identifies a flag in a provider environment. Both identifiers must
// be safe to display in a deployment plan.
type FlagRef struct {
	Flag        string `json:"flag"`
	Environment string `json:"environment"`
}

func (r FlagRef) valid() bool {
	return r.Flag != "" && r.Environment != "" &&
		strings.TrimSpace(r.Flag) == r.Flag && strings.TrimSpace(r.Environment) == r.Environment
}

// FlagValue is the exposure state a plan can review and restore.
type FlagValue struct {
	Percentage int  `json:"percentage"`
	Disabled   bool `json:"disabled"`
}

func (v FlagValue) valid() bool { return v.Percentage >= 0 && v.Percentage <= 100 }

// FlagSnapshot is the exact observed exposure state and a provider revision
// represented by a nonsecret SHA-256 digest. The provider must derive it from
// the authoritative revision and change it when a flag is edited or recreated,
// even when the new exposure value equals the observed value.
type FlagSnapshot struct {
	Revision string    `json:"revision"`
	Value    FlagValue `json:"value"`
}

// Validate checks the snapshot values that can be persisted in a plan.
func (s FlagSnapshot) Validate() error {
	if !flagDigest(s.Revision) || !s.Value.valid() {
		return errors.New("plugin: invalid flag snapshot")
	}
	return nil
}

// FlagUpdate changes one flag only if its authoritative revision matches.
// Key is a SHA-256 idempotency key scoped to Ref. A provider must atomically
// compare the revision, update the value, and record the result. A replay of
// the exact request returns the original snapshot, including after process
// restart. A reused key with different intent must be rejected.
type FlagUpdate struct {
	Ref              FlagRef   `json:"ref"`
	ExpectedRevision string    `json:"expectedRevision"`
	Key              string    `json:"key"`
	Desired          FlagValue `json:"desired"`
}

func (u FlagUpdate) valid() bool {
	return u.Ref.valid() && flagDigest(u.ExpectedRevision) && flagDigest(u.Key) && u.Desired.valid()
}

// FlagUpdateResult is either the update's committed snapshot or a conflict
// indicating that the provider made no changes.
type FlagUpdateResult struct {
	Snapshot *FlagSnapshot `json:"snapshot,omitempty"`
	Conflict bool          `json:"conflict"`
}

// Validate checks that a successful result confirms the exact requested value.
func (r FlagUpdateResult) Validate(value FlagValue) error {
	if r.Conflict && r.Snapshot == nil {
		return nil
	}
	if r.Conflict || r.Snapshot == nil || r.Snapshot.Value != value {
		return errors.New("plugin: invalid flag update result")
	}
	return r.Snapshot.Validate()
}

func flagDigest(value string) bool {
	encoded, ok := strings.CutPrefix(value, "sha256:")
	if !ok || len(encoded) != 64 || strings.ToLower(encoded) != encoded {
		return false
	}
	_, err := hex.DecodeString(encoded)
	return err == nil
}

// ReviewedFlagProvider observes flags and commits conditional, replay-safe
// updates. Providers that cannot enforce these guarantees should omit this
// capability.
type ReviewedFlagProvider interface {
	InspectFlag(context.Context, FlagRef) (FlagSnapshot, error)
	ApplyReviewedFlag(context.Context, FlagUpdate) (FlagUpdateResult, error)
}

// ServeReviewedFlagProvider serves a reviewed flag provider over the v1
// Rollops plugin protocol.
func ServeReviewedFlagProvider(name, version string, p ReviewedFlagProvider, safety Safety) error {
	return Serve(newReviewedFlagServer(name, version, p, safety))
}

func newReviewedFlagServer(name, version string, p ReviewedFlagProvider, safety Safety) *Server {
	manifest := NewManifest(name, version).
		Capability(CapabilityFeatureFlag, "Reviewed feature flag provider").
		ToolRisk(ToolInspectFlag, "Observe a flag's exposure and revision", false, RiskPassive).
		ToolRisk(ToolApplyReviewedFlag, "Conditionally update a flag's exposure", true, RiskActive).
		Done().
		Safety(safety).
		Build()
	return NewServer(manifest).
		HandleTool(CapabilityFeatureFlag, ToolInspectFlag, func(ctx context.Context, input []byte) ([]byte, error) {
			var ref FlagRef
			if json.Unmarshal(input, &ref) != nil || !ref.valid() {
				return nil, errors.New("plugin: invalid flag reference")
			}
			snapshot, err := p.InspectFlag(ctx, ref)
			if err != nil {
				return nil, errors.New("plugin: flag observation failed")
			}
			if err := snapshot.Validate(); err != nil {
				return nil, err
			}
			return json.Marshal(snapshot)
		}).
		HandleTool(CapabilityFeatureFlag, ToolApplyReviewedFlag, func(ctx context.Context, input []byte) ([]byte, error) {
			var update FlagUpdate
			if json.Unmarshal(input, &update) != nil || !update.valid() {
				return nil, errors.New("plugin: invalid flag update")
			}
			result, err := p.ApplyReviewedFlag(ctx, update)
			if err != nil {
				return nil, errors.New("plugin: flag update failed")
			}
			if err := result.Validate(update.Desired); err != nil {
				return nil, err
			}
			return json.Marshal(result)
		})
}
