package reconcile

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/config"
)

// Image automation runs on every poll. A declaration that cannot advance used
// to log the same line every poll for every declaration (vorhut: seven lines a
// poll, ~29k in three days). Each declaration's result is now said once per
// change, and a persisting failure escalates once, as reconcile errors do.
func TestImageAutomationReportsEachDeclarationOncePerChange(t *testing.T) {
	var lines []string
	w, err := NewWatcher(t.Context(), nil, t.TempDir(), nil, WithLogger(func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}))
	mustWatch(t, err)
	lines = nil // the startup summary
	decl := func(path string) *watched {
		return &watched{spec: RepoSpec{Name: "vorhut", Ref: config.RepoRef{Path: path}}}
	}
	api, web := decl(".rollops/v1/vorhut-vorhut-api.json"), decl(".rollops/v1/vorhut-vorhut-web.json")
	bundle := errors.New("image automation requires an OCI image release: release rel_1 deploys a manifest-bundle artifact")
	since := func(n int) []string { return append([]string(nil), lines[n:]...) }

	for range stuckAfterCycles * 3 {
		w.reportImageAutomation(api, ImageOutcomeError, bundle)
		w.reportImageAutomation(web, ImageOutcomeError, bundle)
	}
	if len(lines) != 4 {
		t.Fatalf("%d polls of the same failure on two declarations logged %d lines, want 4 (named once, escalated once, each):\n%s",
			stuckAfterCycles*3, len(lines), strings.Join(lines, "\n"))
	}
	for i, want := range []string{"vorhut-vorhut-api.json", "vorhut-vorhut-web.json"} {
		if !strings.Contains(lines[i], "image automation vorhut") || !strings.Contains(lines[i], want) || !strings.Contains(lines[i], "manifest-bundle") {
			t.Errorf("line %d = %q, want the watch, %s and the cause", i, lines[i], want)
		}
		if !strings.Contains(lines[2+i], "still failing after") || !strings.Contains(lines[2+i], want) {
			t.Errorf("escalation %d = %q, want it to name %s", i, lines[2+i], want)
		}
	}

	n := len(lines)
	w.reportImageAutomation(api, ImageOutcomeError, errors.New("image automation could not list registry tags"))
	if got := since(n); len(got) != 1 || !strings.Contains(got[0], "could not list registry tags") {
		t.Fatalf("a different failure logged %q, want it named once", got)
	}

	n = len(lines)
	w.reportImageAutomation(api, ImageOutcomeCurrent, nil)
	w.reportImageAutomation(api, ImageOutcomeError, bundle)
	if got := since(n); len(got) != 1 || !strings.Contains(got[0], "manifest-bundle") {
		t.Fatalf("a failure returning after a success logged %q, want it named again", got)
	}

	n = len(lines)
	for range 5 {
		w.reportImageAutomation(web, ImageOutcomeAwaitingRelease, nil)
	}
	w.reportImageAutomation(web, ImageOutcomeCurrent, nil)
	w.reportImageAutomation(web, ImageOutcomeAwaitingRelease, nil)
	if got := since(n); len(got) != 2 || !strings.Contains(got[0], string(ImageOutcomeAwaitingRelease)) {
		t.Fatalf("a steady status logged %q, want it once per change", got)
	}

	n = len(lines)
	w.reportImageAutomation(api, ImageOutcomeProposed, nil)
	w.reportImageAutomation(api, ImageOutcomeProposed, nil)
	w.reportImageAutomation(api, ImageOutcomeCurrent, nil)
	if got := since(n); len(got) != 2 {
		t.Fatalf("proposals logged %q, want every proposal and nothing for current", got)
	}
}

// #397: the reminder reaches the log with the declaration, how long it has
// failed and why.
func TestImageAutomationRemindsOfALastingFailure(t *testing.T) {
	var lines []string
	w, err := NewWatcher(t.Context(), nil, t.TempDir(), nil, WithLogger(func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}))
	mustWatch(t, err)
	clock := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	w.imageReports.failures.now = func() time.Time { return clock }
	api := &watched{spec: RepoSpec{Name: "vorhut", Ref: config.RepoRef{Path: ".rollops/v1/api.json"}}}
	denied := errors.New("image automation could not list registry tags: DENIED: denied")
	for range stuckAfterCycles {
		w.reportImageAutomation(api, ImageOutcomeError, denied)
	}
	lines = nil
	clock = clock.Add(failureReminderEvery)
	w.reportImageAutomation(api, ImageOutcomeError, denied)
	if len(lines) != 1 {
		t.Fatalf("an hour into the failure logged %q, want one reminder", lines)
	}
	for _, want := range []string{"vorhut: .rollops/v1/api.json", "still failing for 1h0m", "DENIED: denied"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("reminder %q does not contain %q", lines[0], want)
		}
	}
}

// Image automation failures had no metric at all, so no alert could fire on
// them. The gauge is set whether or not a logger is configured.
func TestImageAutomationSetsTheFailingGauge(t *testing.T) {
	sink := newFakeSink()
	w, err := NewWatcher(t.Context(), nil, t.TempDir(), nil, WithMetrics(sink))
	mustWatch(t, err)
	api := &watched{spec: RepoSpec{Name: "vorhut", Ref: config.RepoRef{Path: ".rollops/v1/api.json"}}}
	w.reportImageAutomation(api, ImageOutcomeError, errors.New("could not list registry tags"))
	if got, ok := sink.imageFailing["vorhut/.rollops/v1/api.json"]; !ok || !got {
		t.Fatalf("image failing gauge = %v (set %v), want failing", got, ok)
	}
	w.reportImageAutomation(api, ImageOutcomeCurrent, nil)
	if sink.imageFailing["vorhut/.rollops/v1/api.json"] {
		t.Fatal("image failing gauge stayed set after a success")
	}
}

// #353: a drift check whose result cannot be recorded leaves the dashboard
// and the alerts without it. The watch goes on; the failure is named once,
// escalated once and reminded of hourly, like any lasting failure (#397).
func TestUnrecordedDriftChecksAreReported(t *testing.T) {
	var lines []string
	w, err := NewWatcher(t.Context(), nil, t.TempDir(), nil, WithLogger(func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}))
	mustWatch(t, err)
	lines = nil
	clock := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	w.recordFailures.now = func() time.Time { return clock }
	full := errors.New("record drift check: disk full")
	for range stuckAfterCycles + 2 {
		w.reportUnrecordedCheck("shop", full)
	}
	if len(lines) != 2 || !strings.Contains(lines[0], "shop") || !strings.Contains(lines[0], "disk full") {
		t.Fatalf("lasting record failure logged %q, want named once and escalated once", lines)
	}
	clock = clock.Add(failureReminderEvery)
	w.reportUnrecordedCheck("shop", full)
	if len(lines) != 3 || !strings.Contains(lines[2], "still failing for 1h") {
		t.Fatalf("an hour on logged %q, want a reminder", lines)
	}
	w.reportUnrecordedCheck("shop", nil)
	w.reportUnrecordedCheck("shop", full)
	if len(lines) != 4 {
		t.Fatalf("after a success the failure must be named again: %q", lines)
	}
}
