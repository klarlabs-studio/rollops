// Package flagconformance checks the reviewed feature flag provider contract.
package flagconformance

import (
	"context"
	"strconv"
	"testing"

	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/pkg/plugin"
)

// ReviewedFactory opens a new provider process or instance against the same
// authoritative test backend. It must preserve the backend between calls.
type ReviewedFactory func(*testing.T) plugin.ReviewedFlagProvider

// RunReviewed checks the v1 flag contract. setup creates a fresh disposable
// backend per subtest and returns a factory for reopening its provider. The
// named flag must exist, accept mutations, and be isolated to the test.
func RunReviewed(t *testing.T, setup func(*testing.T) ReviewedFactory, ref plugin.FlagRef) {
	t.Helper()
	for _, check := range []struct {
		name string
		run  func(*testing.T, ReviewedFactory, plugin.FlagRef)
	}{
		{"CanaryAndRestore", checkCanaryAndRestore},
		{"ReplayAndStale", checkReplayAndStale},
		{"ConcurrentWriters", checkConcurrentWriters},
		{"ConcurrentReplay", checkConcurrentReplay},
		{"CancelledApply", checkCancelledApply},
	} {
		t.Run(check.name, func(t *testing.T) {
			check.run(t, setup(t), ref)
		})
	}
}

func checkCanaryAndRestore(t *testing.T, open ReviewedFactory, ref plugin.FlagRef) {
	t.Helper()
	p := open(t)
	initial := inspectFlag(t, p, ref)
	current := initial
	for _, pct := range []int{0, 1, 25, 50, 100} {
		value := plugin.FlagValue{Percentage: pct}
		if current.Value != value {
			current = commitFlag(t, p, flagUpdate(t, ref, current, strconv.Itoa(pct), value))
		}
	}
	disabled := plugin.FlagValue{Disabled: true}
	current = commitFlag(t, p, flagUpdate(t, ref, current, "disable", disabled))
	if current.Value != initial.Value {
		current = commitFlag(t, p, flagUpdate(t, ref, current, "restore", initial.Value))
	}
	assertFlag(t, p, ref, current)
}

func checkReplayAndStale(t *testing.T, open ReviewedFactory, ref plugin.FlagRef) {
	t.Helper()
	p := open(t)
	initial := inspectFlag(t, p, ref)
	first := flagUpdate(t, ref, initial, "first", plugin.FlagValue{Percentage: (initial.Value.Percentage + 1) % 101})
	receipt := commitFlag(t, p, first)

	stale := flagUpdate(t, ref, initial, "stale", initial.Value)
	result, err := p.ApplyReviewedFlag(t.Context(), stale)
	if err != nil || !result.Conflict || result.Snapshot != nil {
		t.Fatalf("stale revision must return an explicit conflict, got %+v, error %v", result, err)
	}
	assertFlag(t, p, ref, receipt)

	second := commitFlag(t, p, flagUpdate(t, ref, receipt, "second", initial.Value))
	p = open(t)
	replay, err := p.ApplyReviewedFlag(t.Context(), first)
	if err != nil || replay.Conflict || replay.Snapshot == nil || *replay.Snapshot != receipt {
		t.Fatalf("reopened provider must replay the original receipt, got %+v, error %v", replay, err)
	}
	assertFlag(t, p, ref, second)

	first.ExpectedRevision = second.Revision
	first.Desired = plugin.FlagValue{Percentage: first.Desired.Percentage, Disabled: true}
	result, err = p.ApplyReviewedFlag(t.Context(), first)
	if err == nil && (!result.Conflict || result.Snapshot != nil) {
		t.Fatalf("reused key must refuse different intent, got %+v", result)
	}
	assertFlag(t, p, ref, second)
}

func checkConcurrentWriters(t *testing.T, open ReviewedFactory, ref plugin.FlagRef) {
	t.Helper()
	p, peer := open(t), open(t)
	initial := inspectFlag(t, p, ref)
	type outcome struct {
		intent plugin.FlagValue
		result plugin.FlagUpdateResult
		err    error
	}
	outcomes := make(chan outcome, 2)
	start := make(chan struct{})
	for i, provider := range []plugin.ReviewedFlagProvider{p, peer} {
		value := plugin.FlagValue{Percentage: (initial.Value.Percentage + i + 1) % 101}
		update := flagUpdate(t, ref, initial, strconv.Itoa(i), value)
		go func() {
			<-start
			result, err := provider.ApplyReviewedFlag(t.Context(), update)
			outcomes <- outcome{value, result, err}
		}()
	}
	close(start)
	var winner *plugin.FlagSnapshot
	conflicts := 0
	for range 2 {
		out := <-outcomes
		if out.err != nil || out.result.Validate(out.intent) != nil {
			t.Errorf("concurrent update returned %+v, error %v", out.result, out.err)
			continue
		}
		if out.result.Conflict {
			conflicts++
			continue
		}
		winner = out.result.Snapshot
	}
	if conflicts != 1 || winner == nil || winner.Revision == initial.Revision {
		t.Fatal("two independent writers using one revision must produce one new revision and one conflict")
	}
	assertFlag(t, p, ref, *winner)
}

func checkConcurrentReplay(t *testing.T, open ReviewedFactory, ref plugin.FlagRef) {
	t.Helper()
	p, peer := open(t), open(t)
	initial := inspectFlag(t, p, ref)
	value := plugin.FlagValue{Percentage: (initial.Value.Percentage + 1) % 101}
	update := flagUpdate(t, ref, initial, "retry", value)

	type outcome struct {
		result plugin.FlagUpdateResult
		err    error
	}
	start := make(chan struct{})
	outcomes := make(chan outcome, 2)
	for _, provider := range []plugin.ReviewedFlagProvider{p, peer} {
		go func() {
			<-start
			result, err := provider.ApplyReviewedFlag(t.Context(), update)
			outcomes <- outcome{result, err}
		}()
	}
	close(start)

	first, second := <-outcomes, <-outcomes
	for _, out := range []outcome{first, second} {
		if out.err != nil || out.result.Conflict || out.result.Validate(value) != nil ||
			out.result.Snapshot.Revision == initial.Revision {
			t.Fatalf("concurrent retry must return a committed receipt, got %+v, error %v", out.result, out.err)
		}
	}
	if *first.result.Snapshot != *second.result.Snapshot {
		t.Fatal("two independent providers replaying one request returned different receipts")
	}
	assertFlag(t, open(t), ref, *first.result.Snapshot)
}

func checkCancelledApply(t *testing.T, open ReviewedFactory, ref plugin.FlagRef) {
	t.Helper()
	p := open(t)
	initial := inspectFlag(t, p, ref)
	update := flagUpdate(t, ref, initial, "cancel", plugin.FlagValue{Percentage: (initial.Value.Percentage + 1) % 101})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.ApplyReviewedFlag(ctx, update); err == nil {
		t.Error("provider returned no error for a cancelled write")
	}
	assertFlag(t, p, ref, initial)
}

func flagUpdate(t *testing.T, ref plugin.FlagRef, current plugin.FlagSnapshot, id string, value plugin.FlagValue) plugin.FlagUpdate {
	key := digest.Of([]byte(t.Name() + "/" + id)).String()
	return plugin.FlagUpdate{Ref: ref, ExpectedRevision: current.Revision, Key: key, Desired: value}
}

func commitFlag(t *testing.T, p plugin.ReviewedFlagProvider, update plugin.FlagUpdate) plugin.FlagSnapshot {
	t.Helper()
	result, err := p.ApplyReviewedFlag(t.Context(), update)
	if err != nil || result.Validate(update.Desired) != nil || result.Conflict || result.Snapshot.Revision == update.ExpectedRevision {
		t.Fatalf("expected committed value with a new revision, got %+v, error %v", result, err)
	}
	assertFlag(t, p, update.Ref, *result.Snapshot)
	return *result.Snapshot
}

func inspectFlag(t *testing.T, p plugin.ReviewedFlagProvider, ref plugin.FlagRef) plugin.FlagSnapshot {
	t.Helper()
	current, err := p.InspectFlag(t.Context(), ref)
	if err != nil || current.Validate() != nil {
		t.Fatalf("invalid flag observation %+v, error %v", current, err)
	}
	return current
}

func assertFlag(t *testing.T, p plugin.ReviewedFlagProvider, ref plugin.FlagRef, want plugin.FlagSnapshot) {
	t.Helper()
	if got := inspectFlag(t, p, ref); got != want {
		t.Fatalf("flag changed unexpectedly: got %+v, want %+v", got, want)
	}
}
