package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/rollout"
	pt "go.klarlabs.de/rollops/pkg/target"
)

// TestManifestFromConfig_RootThreadedNotChecksummed proves Root is carried on
// the manifest but excluded from the drift checksum — the same config yields the
// same identity regardless of which checkout dir it renders from.
func TestManifestFromConfig_RootThreadedNotChecksummed(t *testing.T) {
	c := loadConfig(t)

	a, err := manifestFromConfig(c, "/checkout/a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := manifestFromConfig(c, "/checkout/b")
	if err != nil {
		t.Fatal(err)
	}
	if a.Root != "/checkout/a" {
		t.Errorf("Root = %q, want /checkout/a", a.Root)
	}
	if a.Checksum != b.Checksum {
		t.Errorf("checksum must not depend on Root: %q != %q", a.Checksum, b.Checksum)
	}
	if a.Checksum == "" {
		t.Error("checksum must be set")
	}
}

// TestWithRoot_RoundTrip proves the context carrier used to thread the root
// through Plan (whose signature is fixed by the Operations boundary).
func TestWithRoot_RoundTrip(t *testing.T) {
	ctx := WithRoot(context.Background(), "/checkout/x")
	if got := rootFromContext(ctx); got != "/checkout/x" {
		t.Errorf("rootFromContext = %q, want /checkout/x", got)
	}
	// Empty root must not shadow — it stays absent so callers fall through.
	if got := rootFromContext(WithRoot(context.Background(), "")); got != "" {
		t.Errorf("empty root should not be carried, got %q", got)
	}
}

// TestPlan_ReferencedSource_ChecksumsRenderedOutput proves decision 3: when the
// target resolves a referenced source, the drift checksum keys off the RENDERED
// bytes (so an edit to a referenced file is detected even under shallow
// verification), and the rendered bytes are surfaced on the plan for preview.
func TestPlan_ReferencedSource_ChecksumsRenderedOutput(t *testing.T) {
	rendered := []byte("kind: Deployment\nmetadata: {name: rendered}\n")
	fake := &fakeTarget{referenced: true, rendered: rendered}
	e, _ := newEngine(t, fake)

	p, err := e.Plan(context.Background(), loadConfig(t))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	sum := sha256.Sum256(rendered)
	want := hex.EncodeToString(sum[:])
	if p.Desired.Checksum != want {
		t.Errorf("referenced checksum = %q, want sha256(rendered) %q", p.Desired.Checksum, want)
	}
	if string(p.Rendered) != string(rendered) {
		t.Errorf("plan must carry the rendered preview, got %q", p.Rendered)
	}
}

// TestPlan_InlineSource_KeepsSpecChecksum proves the inline path is unchanged:
// a non-referenced target keeps its spec-derived checksum and no preview.
func TestPlan_InlineSource_KeepsSpecChecksum(t *testing.T) {
	fake := &fakeTarget{} // referenced defaults to false
	e, _ := newEngine(t, fake)

	specSum, err := manifestFromConfig(loadConfig(t), "")
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.Plan(context.Background(), loadConfig(t))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if p.Desired.Checksum != specSum.Checksum {
		t.Errorf("inline checksum = %q, want spec checksum %q", p.Desired.Checksum, specSum.Checksum)
	}
	if p.Rendered != nil {
		t.Errorf("inline plan must have no rendered preview, got %q", p.Rendered)
	}
}

// TestPlan_AsksTheTargetOnce is a cost bound, not a behaviour. Plan reaches the
// target twice for two different reasons — to re-key the checksum over the
// rendered bytes, and to live-diff an in-sync target — and in the typed contract both arrive on
// the same verb. Asking for it twice is correct (§9.5 makes Plan side-effect
// free) and it is what reconcile pays for, once per in-sync target per tick, in
// renders and diffs against real infrastructure.
func TestPlan_AsksTheTargetOnce(t *testing.T) {
	rendered := []byte("kind: Deployment\nmetadata: {name: rendered}\n")
	fake := &fakeTarget{referenced: true, rendered: rendered}
	e, _ := newEngine(t, fake)
	c, err := config.Load([]byte(fullVerifyYAML))
	if err != nil {
		t.Fatal(err)
	}
	// Make the shallow stamp match the rendered checksum, so the live diff runs
	// — the most expensive path, and the one a reconcile tick takes.
	sum := sha256.Sum256(rendered)
	fake.fp = pt.Fingerprint{Value: hex.EncodeToString(sum[:])}

	if _, err := e.Plan(context.Background(), c); err != nil {
		t.Fatalf("Plan: %v", err)
	}

	if fake.renders != 1 {
		t.Errorf("the target rendered %d times, want 1", fake.renders)
	}
	if fake.diffs != 1 {
		t.Errorf("the target diffed %d times, want 1", fake.diffs)
	}
}

// TestApply_ReferencedSource_StampsRenderedChecksum proves Apply stamps the
// rendered checksum (the annotation the target records) before applying.
func TestApply_ReferencedSource_StampsRenderedChecksum(t *testing.T) {
	rendered := []byte("kind: Service\nmetadata: {name: rendered}\n")
	fake := &fakeTarget{referenced: true, rendered: rendered}
	e, _ := newEngine(t, fake)

	_, err := e.Apply(context.Background(), ApplyRequest{Config: loadConfig(t), Initiator: rollout.Identity{Kind: "human", Name: "x"}})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	sum := sha256.Sum256(rendered)
	want := hex.EncodeToString(sum[:])
	if len(fake.applied) != 1 || fake.applied[0].Checksum != want {
		t.Errorf("applied checksum = %q, want sha256(rendered) %q", fake.applied[0].Checksum, want)
	}
}

// TestApply_ReferencedSource_PersistsRenderedForRollback proves the rollback
// fix at the engine level: Apply captures the rendered bytes onto the manifest
// it applies AND persists, so a prior manifest loaded from history carries them
// and a rollback restores exactly what was deployed — no re-render, no Root.
func TestApply_ReferencedSource_PersistsRenderedForRollback(t *testing.T) {
	rendered := []byte("kind: Deployment\nmetadata: {name: rendered}\n")
	fake := &fakeTarget{referenced: true, rendered: rendered}
	e, _ := newEngine(t, fake)

	rl, err := e.Apply(context.Background(), ApplyRequest{Config: loadConfig(t), Initiator: rollout.Identity{Kind: "human", Name: "x"}})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	// The manifest handed to the target carries the rendered bytes.
	if len(fake.applied) != 1 || string(fake.applied[0].Rendered) != string(rendered) {
		t.Fatalf("applied manifest must carry rendered bytes for persistence, got %q", func() string {
			if len(fake.applied) == 1 {
				return string(fake.applied[0].Rendered)
			}
			return "<none>"
		}())
	}
	// And they survive on the persisted rollout's desired state, so a prior
	// manifest from history restores them verbatim on rollback (no Root needed).
	prior, ok := e.PriorManifest(context.Background(), rl.TargetRef, "")
	if !ok {
		t.Fatal("expected a prior manifest for the target")
	}
	if string(prior.Rendered) != string(rendered) {
		t.Errorf("persisted prior.Rendered = %q, want %q", prior.Rendered, rendered)
	}
	if prior.Root != "" {
		t.Errorf("Root must not be persisted, got %q", prior.Root)
	}
}
