package engine

import (
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/domain/release"
)

// When a started hook may still be running, and so may not start again
// (#423).
func TestHookRunWindow(t *testing.T) {
	lastChange := time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)
	started := lastChange.Add(-time.Minute)
	const ttl = 2 * time.Minute
	hooks := release.DatabaseHooks{Forward: release.DatabaseCommand{Command: "contract", Timeout: 10 * time.Minute}}
	for _, tc := range []struct {
		name      string
		progress  reviewedDatabaseProgress
		running   bool
		wantStart time.Time
		wantUntil time.Time
	}{
		{name: "never started", progress: reviewedDatabaseProgress{}},
		{name: "completed", progress: reviewedDatabaseProgress{Forward: databaseCompleted, ForwardRun: &hookRun{RunID: "a", StartedAt: started}}},
		{name: "returned", progress: reviewedDatabaseProgress{Forward: databaseStarted, ForwardRun: &hookRun{RunID: "a", StartedAt: started, Returned: true}}},
		{name: "running: its own timeout plus a lease period", running: true,
			progress:  reviewedDatabaseProgress{Forward: databaseStarted, ForwardRun: &hookRun{RunID: "a", StartedAt: started}},
			wantStart: started, wantUntil: started.Add(10*time.Minute + ttl)},
		{name: "old checkpoint: the longest timeout from the last change", running: true,
			progress:  reviewedDatabaseProgress{Forward: databaseStarted},
			wantStart: lastChange, wantUntil: lastChange.Add(maxHookTimeout + ttl)},
		{name: "unrecorded start pinned before recovery: the longest timeout from there", running: true,
			progress:  reviewedDatabaseProgress{Forward: databaseStarted, ForwardRun: &hookRun{RunID: "a", StartedAt: started, StartUnrecorded: true}},
			wantStart: started, wantUntil: started.Add(maxHookTimeout + ttl)},
		{name: "a person confirmed the end",
			progress: reviewedDatabaseProgress{Forward: databaseStarted, ForwardRun: &hookRun{RunID: "a", StartedAt: started, EndConfirmed: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.progress.Review.Hooks = hooks
			w, running := tc.progress.mayStillRun(false, lastChange, ttl)
			if running != tc.running || !w.start.Equal(tc.wantStart) || !w.until.Equal(tc.wantUntil) {
				t.Fatalf("mayStillRun = %+v %v, want %v %v %v", w, running, tc.wantStart, tc.wantUntil, tc.running)
			}
			if running && w.startRecorded != (tc.progress.ForwardRun != nil && !tc.progress.ForwardRun.StartUnrecorded) {
				t.Fatalf("startRecorded = %v for %+v", w.startRecorded, tc.progress.ForwardRun)
			}
		})
	}

	unset := reviewedDatabaseProgress{Forward: databaseStarted, ForwardRun: &hookRun{RunID: "a", StartedAt: started}}
	unset.Review.Hooks = release.DatabaseHooks{Forward: release.DatabaseCommand{Command: "contract"}}
	if w, _ := unset.mayStillRun(false, lastChange, ttl); !w.until.Equal(started.Add(defaultHookTimeout + ttl)) {
		t.Fatalf("a hook without a timeout runs at most the default %s: until = %v", defaultHookTimeout, w.until)
	}
}
