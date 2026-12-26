package catalog

import (
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

// #353: the API carries what is known about each target's live state, so
// a client can tell a target nothing has observed from one in sync.
func TestTargetDriftViewCarriesTheObservation(t *testing.T) {
	for _, tc := range []struct {
		item    engine.DriftItem
		drifted bool
		want    string
	}{
		{engine.DriftItem{Phase: rollout.PhasePromoted, Observation: engine.ObservationMissing}, false, "unobserved"},
		{engine.DriftItem{Phase: rollout.PhasePromoted, Observation: engine.ObservationAwaited}, false, "awaiting_observation"},
		{engine.DriftItem{Phase: rollout.PhasePromoted, Observed: "b", Desired: "a", Drifted: true, Observation: engine.ObservationDrifted}, true, "drifted"},
		{engine.DriftItem{Phase: rollout.PhasePromoted, Observed: "a", Desired: "a", Observation: engine.ObservationInSync}, false, "in_sync"},
		{engine.DriftItem{Phase: rollout.PhaseVerifying}, false, ""},
	} {
		row := targetDriftView(tc.item)
		if row.GetObservation() != tc.want || row.GetDrifted() != tc.drifted {
			t.Errorf("%+v: observation=%q drifted=%t, want %q and %t", tc.item, row.GetObservation(), row.GetDrifted(), tc.want, tc.drifted)
		}
	}
}

// A check's age belongs to what it says: the view carries when it started.
func TestTargetDriftViewCarriesWhenTheCheckStarted(t *testing.T) {
	at := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	row := targetDriftView(engine.DriftItem{Phase: rollout.PhasePromoted, Observation: engine.ObservationInSync, ObservedAt: at})
	if !row.GetObservedAt().AsTime().Equal(at) {
		t.Errorf("observed_at = %v, want %s", row.GetObservedAt(), at)
	}
	if row = targetDriftView(engine.DriftItem{Phase: rollout.PhasePromoted, Observation: engine.ObservationMissing}); row.GetObservedAt() != nil {
		t.Errorf("observed_at = %v for a target with no counted check, want unset", row.GetObservedAt())
	}
}
