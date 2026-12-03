package reconcile

import (
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/engine"
)

func TestConfigsForPreflightGate_SkipsContinueOnFailure(t *testing.T) {
	a := &config.Config{}
	a.Spec.Target.Ref = "a"
	b := &config.Config{}
	b.Spec.Target.Ref = "b"
	b.Spec.ContinueOnFailure = true
	c := &config.Config{}
	c.Spec.Target.Ref = "c"

	got := configsForPreflightGate([]engine.RootedConfig{{Config: a, Root: "a-root"}, {Config: b}, {Config: c, Root: "c-root"}})
	if len(got) != 2 {
		t.Fatalf("gate size = %d, want 2 (b excluded)", len(got))
	}
	if got[0].Config.Spec.Target.Ref != "a" || got[1].Config.Spec.Target.Ref != "c" {
		t.Fatalf("gate refs = [%s %s], want [a c]", got[0].Config.Spec.Target.Ref, got[1].Config.Spec.Target.Ref)
	}
	if got[0].Root != "a-root" || got[1].Root != "c-root" {
		t.Fatalf("gate roots = [%s %s], want [a-root c-root]", got[0].Root, got[1].Root)
	}
}

func TestConfigsForPreflightGate_AllContinueLeavesEmptyGate(t *testing.T) {
	a := &config.Config{}
	a.Spec.ContinueOnFailure = true
	got := configsForPreflightGate([]engine.RootedConfig{{Config: a}})
	if len(got) != 0 {
		t.Fatalf("gate size = %d, want 0", len(got))
	}
}

func TestConfigsForPreflightGate_NilSafe(t *testing.T) {
	if got := configsForPreflightGate(nil); len(got) != 0 {
		t.Fatalf("nil in → %v", got)
	}
}
