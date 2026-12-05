package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func compileOnce(dir, pkg string) func() (string, error) {
	return sync.OnceValues(func() (string, error) {
		bin := filepath.Join(dir, filepath.Base(pkg))
		cmd := exec.Command("go", "build", "-o", bin, pkg)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", &exec.ExitError{ProcessState: cmd.ProcessState, Stderr: out}
		}
		return bin, nil
	})
}

var buildTestPlugin, buildTestTypedPlugin func() (string, error)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "rollops-testplugin-")
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Fatal(err)
		}
	}()

	buildTestPlugin = compileOnce(dir, "./testdata/testplugin")
	buildTestTypedPlugin = compileOnce(dir, "./testdata/testplugintyped")
	m.Run()
}

func testPluginBinary(t *testing.T) string {
	t.Helper()
	bin, err := buildTestPlugin()
	if err != nil {
		t.Fatalf("build testplugin: %v", err)
	}
	return bin
}

func testTypedPluginBinary(t *testing.T) string {
	t.Helper()
	bin, err := buildTestTypedPlugin()
	if err != nil {
		t.Fatalf("build testplugintyped: %v", err)
	}
	return bin
}

func spec(t *testing.T, bin string) map[string]any {
	t.Helper()
	return map[string]any{"binary": bin, "sha256": sha256Of(t, bin)}
}

func sha256Of(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestBuild_RejectsBadPinAndMissingBinary(t *testing.T) {
	bin := testTypedPluginBinary(t)
	if _, err := BuildTyped(config.Target{Kind: "plugin", Ref: "x", Spec: map[string]any{"binary": bin, "sha256": strings.Repeat("0", 64)}}); err == nil {
		t.Error("wrong pin must be rejected")
	}
	if _, err := BuildTyped(config.Target{Kind: "plugin", Ref: "x", Spec: map[string]any{"binary": bin}}); err == nil {
		t.Error("missing pin must be rejected")
	}
	if _, err := BuildTyped(config.Target{Kind: "plugin", Ref: "x", Spec: map[string]any{}}); err == nil {
		t.Error("missing binary must be rejected")
	}
}

// TestBuildTyped_TypedContractEndToEnd drives the whole typed path: handshake,
// manifest, declared contract, typed RPC. The plugin is a real subprocess, so
// what is exercised is the wire rather than an in-process stand-in.
func TestBuildTyped_TypedContractEndToEnd(t *testing.T) {
	ctx := context.Background()
	tgt, err := BuildTyped(config.Target{Kind: "plugin", Ref: "x/prod/exotic", Spec: spec(t, testTypedPluginBinary(t))})
	if err != nil {
		t.Fatalf("BuildTyped: %v", err)
	}
	defer func() { _ = tgt.Close() }()

	desired := targetv1.DesiredState{Kind: "mem", Spec: []byte(`{"x":1}`), Checksum: "sha:abc"}

	plan, err := tgt.Plan(ctx, targetv1.PlanRequest{Desired: desired})
	if err != nil || !plan.Changes {
		t.Fatalf("plan = %+v err=%v, want changes", plan, err)
	}

	res, err := tgt.Apply(ctx, targetv1.ApplyRequest{Desired: desired, IdempotencyKey: "d1/op1"})
	if err != nil || !res.Changed {
		t.Fatalf("apply = %+v err=%v", res, err)
	}
	// The same key must not apply twice. The plugin replays its stored result,
	// so a second Changed:true here would mean the key never reached it.
	replay, err := tgt.Apply(ctx, targetv1.ApplyRequest{Desired: desired, IdempotencyKey: "d1/op1"})
	if err != nil || replay != res {
		t.Errorf("replay = %+v err=%v, want %+v", replay, err, res)
	}
	if _, err := tgt.Apply(ctx, targetv1.ApplyRequest{Desired: desired}); err == nil {
		t.Error("an apply with no idempotency key was accepted")
	}

	obs, err := tgt.Observe(ctx, targetv1.ObserveRequest{Handle: res.Handle})
	if err != nil || obs.Health.State != targetv1.HealthHealthy || obs.Fingerprint != desired.Checksum {
		t.Errorf("observe = %+v err=%v", obs, err)
	}

	state, err := tgt.Inspect(ctx, targetv1.InspectRequest{})
	if err != nil || len(state.Resources) != 1 || state.Meta["backend"] != "mem" {
		t.Errorf("inspect = %+v err=%v", state, err)
	}

	drift, err := tgt.DetectDrift(ctx, targetv1.DriftRequest{Desired: desired})
	if err != nil || drift.Drifted {
		t.Errorf("drift = %+v err=%v, want no drift after apply", drift, err)
	}
}

// TestBuildTyped_TheCeilingRefusesAnOverclaimedCapability is the intersection
// doing its job. testplugintyped claims Prune at runtime while its manifest
// declares only health observation and drift — the operator never authorized
// pruning, so claiming it louder must not reach the plugin.
func TestBuildTyped_TheCeilingRefusesAnOverclaimedCapability(t *testing.T) {
	tgt, err := BuildTyped(config.Target{Kind: "plugin", Ref: "x", Spec: spec(t, testTypedPluginBinary(t))})
	if err != nil {
		t.Fatalf("BuildTyped: %v", err)
	}
	defer func() { _ = tgt.Close() }()

	if tgt.Can(targetv1.CapabilityPrune) {
		t.Error("a capability the plugin was not installed with survived the narrowing")
	}
	if _, err := tgt.Prune(context.Background(), targetv1.PruneRequest{}); err == nil {
		t.Error("prune was reachable")
	} else if got := targetv1.KindOf(err); got != targetv1.KindUnsupported {
		t.Errorf("prune failed with kind %q, want %q", got, targetv1.KindUnsupported)
	}
	if len(tgt.Overclaimed()) != 1 || tgt.Overclaimed()[0] != targetv1.CapabilityPrune {
		t.Errorf("overclaimed = %v, want [%s]", tgt.Overclaimed(), targetv1.CapabilityPrune)
	}
}

func TestBuildTyped_RequiresTargetV1Contract(t *testing.T) {
	tgt, err := BuildTyped(config.Target{Kind: "plugin", Ref: "x", Spec: spec(t, testPluginBinary(t))})
	if tgt != nil {
		_ = tgt.Close()
		t.Fatal("loaded a target plugin that did not declare the typed contract")
	}
	if err == nil || !strings.Contains(err.Error(), "must declare target contract v1") {
		t.Fatalf("expected upgrade guidance, got %v", err)
	}
}

func TestBuild_ResolvesSymlink(t *testing.T) {
	bin := testTypedPluginBinary(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	tgt, err := BuildTyped(config.Target{Kind: "plugin", Ref: "x", Spec: map[string]any{"binary": link, "sha256": sha256Of(t, bin)}})
	if err != nil {
		t.Fatalf("Build via symlink: %v", err)
	}
	_ = tgt.Close()
}

func TestBuildTypedCatalogUsesOnlyInstalledArtifactPlugins(t *testing.T) {
	binary := testTypedPluginBinary(t)
	root := t.TempDir()
	t.Setenv("ROLLOPS_PLUGIN_DIR", root)
	payload, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "typed"), payload, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(binary, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	pin := sha256Of(t, binary)
	for _, tc := range []struct {
		name, plugin, pin string
		wantError         string
	}{
		{name: "installed", plugin: "typed", pin: pin},
		{name: "absolute", plugin: binary, pin: pin, wantError: "installed plugin name"},
		{name: "escape", plugin: "escape", pin: pin, wantError: "installation directory"},
		{name: "wrong pin", plugin: "typed", pin: strings.Repeat("0", 64), wantError: "sha256 mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Target{Kind: "plugin", Ref: "demo/prod/app", Spec: map[string]any{
				"installedBinary": tc.plugin, "sha256": tc.pin,
			}}
			bound, err := BuildTyped(cfg)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("BuildTyped error = %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = bound.Close() })
			if !bound.Can(targetv1.Capability("file-artifact")) {
				t.Fatal("installed plugin did not declare file artifact support")
			}
		})
	}
}
