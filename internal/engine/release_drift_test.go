package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store"
	"go.klarlabs.de/rollops/internal/store/sqlite"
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
			// #353: the check's result is what the drift report shows:
			// drifted as the check found it, whether the payload was compared,
			// and provider-safe digests only.
			checks, err := db.WatchObservations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			check, recorded := checks[cfg.Spec.Target.Ref]
			switch {
			case tt.diffError:
				if recorded {
					t.Fatalf("a failed check recorded a result: %+v", check)
				}
			case !recorded:
				t.Fatal("the check recorded no result")
			case check.Drifted != tt.wantDrift || check.Expected != got.Expected || check.Observed != got.Observed:
				t.Fatalf("recorded %+v, want the check's result %+v", check, got)
			case check.PayloadCompared != (tt.marker == "desired" && !tt.markerOnly):
				t.Fatalf("recorded payloadCompared=%t for %q", check.PayloadCompared, tt.name)
			case check.Observed == fake.fp.Value || check.Expected == m.Checksum:
				t.Fatalf("a raw fingerprint reached the record: %+v", check)
			}
			history, err := db.History(ctx, cfg.Spec.Target.Ref)
			if err != nil || len(history) != 0 {
				t.Fatalf("observation wrote deployment history: %d rows, %v", len(history), err)
			}
		})
	}
}

// A drift check whose result cannot be recorded still stands: the watch
// gets the comparison, and the failure to record it, to log (#353).
func TestObserveReleaseDriftKeepsItsResultWhenRecordingFails(t *testing.T) {
	fake := &fakeTarget{}
	e, db := newEngine(t, fake)
	e.store = failingWatchStore{Store: db}
	fake.fp = rollout.Fingerprint{Value: "other"}
	got, err := e.ObserveReleaseDrift(context.Background(), loadConfig(t), nil, true)
	if err != nil {
		t.Fatalf("a failed record failed the check: %v", err)
	}
	if !got.Drifted || got.RecordErr == nil || !strings.Contains(got.RecordErr.Error(), "disk full") {
		t.Fatalf("result = %+v, want the drift found and the record error returned", got)
	}
}

type failingWatchStore struct{ *sqlite.Store }

func (failingWatchStore) SaveWatchObservation(context.Context, rollout.WatchObservation) (bool, error) {
	return false, errors.New("disk full")
}
