package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store"
)

func TestObserveReleaseDrift(t *testing.T) {
	for _, tt := range []struct {
		name       string
		markerOnly bool
		marker     string
		deepDrift  bool
		diffError  bool
		wantDrift  bool
		wantDiffs  int
	}{
		{name: "missing marker", wantDrift: true},
		{name: "unexpected marker", marker: "provider-token-containing-secret", wantDrift: true},
		{name: "matching marker", marker: "desired", wantDiffs: 1},
		{name: "live fields differ despite matching marker", marker: "desired", deepDrift: true, wantDrift: true, wantDiffs: 1},
		{name: "live diff failed", marker: "desired", diffError: true, wantDiffs: 1},
		{name: "marker-only skips a diverged payload", marker: "desired", markerOnly: true, deepDrift: true},
		{name: "marker-only spots a changed marker", marker: "wrong", markerOnly: true, wantDrift: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			fake := &fakeTarget{liveAwareDiff: !tt.deepDrift, referenced: true, rendered: []byte("reviewed manifest")}
			e, db := newEngine(t, fake)
			cfg := loadConfig(t)
			m, err := manifestFromConfig(cfg, "")
			if err != nil {
				t.Fatal(err)
			}
			bound, err := e.build(ctx, cfg.Spec.Target)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.stampReferencedChecksum(ctx, bound, &m, false); err != nil {
				t.Fatal(err)
			}
			closeTarget(bound)
			fake.applied = []rollout.Manifest{m}
			fake.renders = 0
			if tt.marker == "desired" {
				fake.fp.Value = m.Checksum
			} else {
				fake.fp.Value = tt.marker
			}
			if tt.diffError {
				fake.diffErr = errors.New("provider-token-containing-secret")
			}
			got, err := e.ObserveReleaseDrift(ctx, cfg, nil, tt.markerOnly)
			if tt.diffError {
				if !errors.Is(err, ErrTargetUnavailable) || strings.Contains(err.Error(), fake.diffErr.Error()) {
					t.Fatalf("expected redacted observation error, got %v", err)
				}
			} else if err != nil || got.Drifted != tt.wantDrift || got.Expected != observedDigest(m.Checksum) || got.Observed != observedDigest(fake.fp.Value) {
				t.Fatalf("observation = %+v, error = %v", got, err)
			}
			if fake.diffs != tt.wantDiffs || len(fake.applied) != 1 {
				t.Fatalf("live diffs = %d, applies = %d", fake.diffs, len(fake.applied))
			}
			if _, err := db.ObservedState(ctx, cfg.Spec.Target.Ref); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("observation wrote cached state: %v", err)
			}
			history, err := db.History(ctx, cfg.Spec.Target.Ref)
			if err != nil || len(history) != 0 {
				t.Fatalf("observation wrote deployment history: %d rows, %v", len(history), err)
			}
		})
	}
}
