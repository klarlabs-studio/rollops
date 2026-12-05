package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/pkg/plugin/rollopspluginv1"
)

type reviewingFlags struct {
	current FlagSnapshot
	updates map[string]FlagUpdateResult
	writes  int
}

func (f *reviewingFlags) InspectFlag(context.Context, FlagRef) (FlagSnapshot, error) {
	return f.current, nil
}

func (f *reviewingFlags) ApplyReviewedFlag(_ context.Context, update FlagUpdate) (FlagUpdateResult, error) {
	if previous, ok := f.updates[update.Key]; ok {
		return previous, nil
	}
	if update.ExpectedRevision != f.current.Revision {
		return FlagUpdateResult{Conflict: true}, nil
	}
	f.writes++
	f.current = FlagSnapshot{Revision: "sha256:" + strings.Repeat("b", 64), Value: update.Desired}
	result := FlagUpdateResult{Snapshot: &f.current}
	f.updates[update.Key] = result
	return result, nil
}

func TestReviewedFlagTool_ValidatesAndReplays(t *testing.T) {
	t.Parallel()
	revision := "sha256:" + strings.Repeat("a", 64)
	provider := &reviewingFlags{
		current: FlagSnapshot{Revision: revision, Value: FlagValue{Percentage: 10}},
		updates: make(map[string]FlagUpdateResult),
	}
	server := newReviewedFlagServer("test/flags", "1.0.0", provider, Safety{RiskClass: RiskActive})
	manifest, err := server.GetManifest(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, tool := range manifest.GetCapabilities()[0].GetTools() {
		if tool.GetMutating() != (i == 1) {
			t.Fatalf("incorrect declaration for %s", tool.GetName())
		}
	}
	invoke := func(tool string, input, output any) error {
		t.Helper()
		payload, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		got, err := server.InvokeTool(t.Context(), &rollopspluginv1.InvokeToolRequest{
			Capability: CapabilityFeatureFlag, Tool: tool, Input: payload,
		})
		if err != nil {
			return err
		}
		return json.Unmarshal(got.GetOutput(), output)
	}
	ref := FlagRef{Flag: "checkout", Environment: "prod"}
	var observed FlagSnapshot
	if err := invoke(ToolInspectFlag, ref, &observed); err != nil || observed != provider.current {
		t.Fatalf("observed %+v, error %v", observed, err)
	}
	update := FlagUpdate{Ref: ref, ExpectedRevision: revision, Key: "sha256:" + strings.Repeat("1", 64), Desired: FlagValue{Percentage: 40}}
	for range 2 {
		var result FlagUpdateResult
		if err := invoke(ToolApplyReviewedFlag, update, &result); err != nil || result.Snapshot == nil || result.Snapshot.Value != update.Desired || result.Conflict {
			t.Fatalf("reviewed result %+v, error %v", result, err)
		}
	}
	update.Key = "sha256:" + strings.Repeat("2", 64)
	var conflict FlagUpdateResult
	if err := invoke(ToolApplyReviewedFlag, update, &conflict); err != nil || !conflict.Conflict || conflict.Snapshot != nil {
		t.Fatalf("expected a stale update conflict, got %+v, error %v", conflict, err)
	}
	update.Desired.Percentage = 110
	if err := invoke(ToolApplyReviewedFlag, update, &conflict); err == nil {
		t.Fatal("invalid flag update was accepted")
	}
	if provider.writes != 1 {
		t.Fatalf("provider wrote %d times, want one", provider.writes)
	}
}

type failingReviewedFlagProvider struct{}

func (failingReviewedFlagProvider) InspectFlag(context.Context, FlagRef) (FlagSnapshot, error) {
	return FlagSnapshot{}, errors.New("provider response contains secret fixture")
}

func (failingReviewedFlagProvider) ApplyReviewedFlag(context.Context, FlagUpdate) (FlagUpdateResult, error) {
	return FlagUpdateResult{}, errors.New("provider response contains secret fixture")
}

func TestReviewedFlagTool_RedactsProviderFailure(t *testing.T) {
	t.Parallel()
	server := newReviewedFlagServer("test/flags", "1.0.0", failingReviewedFlagProvider{}, Safety{RiskClass: RiskActive})
	ref := FlagRef{Flag: "checkout", Environment: "prod"}
	update := FlagUpdate{Ref: ref, ExpectedRevision: "sha256:" + strings.Repeat("a", 64), Key: "sha256:" + strings.Repeat("b", 64)}
	for _, tc := range []struct {
		tool string
		in   any
	}{{ToolInspectFlag, ref}, {ToolApplyReviewedFlag, update}} {
		payload, err := json.Marshal(tc.in)
		if err != nil {
			t.Fatal(err)
		}
		_, err = server.InvokeTool(t.Context(), &rollopspluginv1.InvokeToolRequest{
			Capability: CapabilityFeatureFlag, Tool: tc.tool, Input: payload,
		})
		if err == nil || strings.Contains(err.Error(), "secret fixture") {
			t.Fatalf("%s: provider error was exposed or lost: %v", tc.tool, err)
		}
	}
}
