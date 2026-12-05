// Command testplugintyped is the in-memory target used by the launcher's typed
// end-to-end tests. It serves the rollops.target.v1 contract rather than the
// generic tool wire, so the whole subprocess path — handshake, manifest,
// declared contract, typed RPC — is exercised the way a real typed plugin is.
package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"sync"

	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/pkg/plugin"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// ceiling is what this plugin could ever be asked to do. Prune is deliberately
// left out while the target claims it at runtime, so a host test can see the
// intersection refuse a capability the plugin was not installed with.
var ceiling = targetv1.Capabilities{HealthObservation: true, DriftDetection: true, FileArtifact: true}

type memTarget struct {
	mu       sync.Mutex
	checksum string
	file     string
	applied  map[string]targetv1.ApplyResult
}

func (m *memTarget) Metadata() targetv1.Metadata {
	return targetv1.Metadata{Kind: "mem", Name: "rollops/testplugintyped", Version: "1.0.0"}
}

func (m *memTarget) Capabilities(context.Context) (targetv1.Capabilities, error) {
	return targetv1.Capabilities{HealthObservation: true, DriftDetection: true, FileArtifact: true, Prune: true}, nil
}

func (m *memTarget) Inspect(context.Context, targetv1.InspectRequest) (targetv1.ObservedState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return targetv1.ObservedState{
		Fingerprint: m.checksum,
		Resources:   []targetv1.Resource{{Kind: "Thing", Name: "one", Status: "ready"}},
		Meta:        map[string]string{"backend": "mem"},
	}, nil
}

func (m *memTarget) Plan(_ context.Context, req targetv1.PlanRequest) (targetv1.PlanResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.file != "" && !validArtifact(req.Desired) {
		return targetv1.PlanResult{Blockers: []string{"release digest mismatch"}}, nil
	}
	if m.checksum == req.Desired.Checksum {
		return targetv1.PlanResult{}, nil
	}
	return targetv1.PlanResult{Changes: true, Diff: "- " + m.checksum + "\n+ " + req.Desired.Checksum}, nil
}

func (m *memTarget) Apply(_ context.Context, req targetv1.ApplyRequest) (targetv1.ApplyResult, error) {
	if req.IdempotencyKey == "" {
		return targetv1.ApplyResult{}, targetv1.Failf(targetv1.KindInvalid, "Apply", nil,
			"an idempotency key is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if prior, seen := m.applied[req.IdempotencyKey]; seen {
		return prior, nil
	}
	res := targetv1.ApplyResult{
		Changed: m.checksum != req.Desired.Checksum,
		Detail:  "applied " + req.Desired.Checksum,
		Handle:  req.IdempotencyKey,
	}
	if m.file != "" {
		if !validArtifact(req.Desired) {
			return targetv1.ApplyResult{}, targetv1.Failf(targetv1.KindInvalid, "Apply", nil, "release digest mismatch")
		}
		if err := os.WriteFile(m.file, req.Desired.Rendered, 0600); err != nil {
			return targetv1.ApplyResult{}, err
		}
	}
	m.checksum = req.Desired.Checksum
	m.applied[req.IdempotencyKey] = res
	return res, nil
}

func (m *memTarget) Observe(context.Context, targetv1.ObserveRequest) (targetv1.Observation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return targetv1.Observation{
		Fingerprint: m.checksum,
		Health:      targetv1.HealthStatus{State: targetv1.HealthHealthy, Reason: "in-memory"},
	}, nil
}

func (m *memTarget) Rollback(context.Context, targetv1.RollbackRequest) (targetv1.RollbackResult, error) {
	return targetv1.RollbackResult{}, targetv1.Unsupported("Rollback", targetv1.CapabilityNativeRollback)
}

func (m *memTarget) DetectDrift(_ context.Context, req targetv1.DriftRequest) (targetv1.DriftResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return targetv1.DriftResult{Drifted: m.checksum != req.Desired.Checksum}, nil
}

func (m *memTarget) Prune(context.Context, targetv1.PruneRequest) (targetv1.PruneResult, error) {
	return targetv1.PruneResult{Removed: 1}, nil
}

func validArtifact(desired targetv1.DesiredState) bool {
	return bytes.Contains(desired.Spec, []byte(`"installedBinary"`)) && digest.Of(desired.Rendered).String() == desired.Checksum
}

func main() {
	t := &memTarget{applied: map[string]targetv1.ApplyResult{}, file: os.Getenv("ROLLOPS_TEST_PLUGIN_STATE")}
	if t.file != "" {
		if data, err := os.ReadFile(t.file); err == nil {
			t.checksum = digest.Of(data).String()
		}
	}
	err := plugin.ServeTargetV1("rollops/testplugintyped", "1.0.0", t, ceiling,
		plugin.Safety{RiskClass: plugin.RiskActive})
	if err != nil {
		fmt.Fprintln(os.Stderr, "testplugintyped:", err)
		os.Exit(1)
	}
}
