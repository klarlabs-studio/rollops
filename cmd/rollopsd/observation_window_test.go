package main

import (
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/engine"
)

// #353: with polls further apart than the default window, every target would
// read unobserved between two polls.
func TestObservationWindowCoversThreePolls(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want time.Duration
	}{
		{"", engine.UnobservedAfter},
		{"60s", engine.UnobservedAfter},
		{"5m", engine.UnobservedAfter},
		{"10m", 30 * time.Minute},
		{"not-a-duration", engine.UnobservedAfter},
	} {
		got := observationWindow(reconcileInterval(func(string) string { return tc.env }))
		if got != tc.want {
			t.Errorf("ROLLOPS_RECONCILE_INTERVAL=%q: window %s, want %s", tc.env, got, tc.want)
		}
	}
}
