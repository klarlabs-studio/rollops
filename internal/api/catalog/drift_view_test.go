package catalog

import (
	"testing"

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
