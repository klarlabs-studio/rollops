package reconcile

import (
	"sync"
	"time"
)

// imageReports decides which image automation results are worth a log line.
// Image automation runs on every poll, so logging each result repeated the
// same line for every declaration that could not advance (#182's lesson,
// relearned). Per declaration:
//
//   - a failure is named once, escalated once after stuckAfterCycles identical
//     polls, reminded of every failureReminderEvery, and otherwise quiet until
//     its text changes or the declaration succeeds (the failStreak rule
//     reconcile errors follow);
//   - a steady status (pending, awaiting-release, refused) is said once per
//     change;
//   - an event (bumped, proposed) is always said;
//   - current is never said.
//
// Webhook ticks report from their own goroutine, so the state is guarded.
type imageReports struct {
	mu       sync.Mutex
	failures *failStreak
	status   map[string]string
}

func newImageReports() *imageReports {
	return &imageReports{failures: newFailStreak(stuckAfterCycles), status: map[string]string{}}
}

// reportImageAutomation records one declaration's image automation result on
// the failing gauge, and logs it when it is news.
func (w *Watcher) reportImageAutomation(r *watched, outcome ImageOutcome, err error, reason ...string) {
	key := r.spec.Name + "/" + r.spec.Ref.Path
	if w.metrics != nil {
		w.metrics.SetImageAutomationFailing(key, err != nil)
	}
	if w.logf == nil || w.imageReports == nil {
		return
	}
	declaration := r.spec.Name
	if r.spec.Ref.Path != "" {
		declaration += ": " + r.spec.Ref.Path
	}
	reports := w.imageReports
	reports.mu.Lock()
	defer reports.mu.Unlock()
	if err != nil {
		delete(reports.status, key)
		switch reports.failures.noteError(key, err) {
		case failFresh:
			// failFresh holds until the escalation; only its first sighting is news.
			if reports.failures.n[key] == 1 {
				w.logf("image automation %s: %v", declaration, err)
			}
		case failEscalate:
			w.logf("image automation %s: still failing after %d identical polls — %v", declaration, stuckAfterCycles, err)
		case failRemind:
			w.logf("image automation %s: still failing for %s — %v", declaration, reports.failures.failingFor(key).Round(time.Minute), err)
		case failQuiet:
		}
		return
	}
	reports.failures.clear(key)
	switch outcome {
	case ImageOutcomeCurrent, "":
		delete(reports.status, key)
	case ImageOutcomeBumped, ImageOutcomeProposed:
		delete(reports.status, key)
		w.logf("image automation %s: %s", declaration, outcome)
	default:
		status := string(outcome)
		if len(reason) > 0 && reason[0] != "" {
			status += " (" + reason[0] + ")"
		}
		if reports.status[key] != status {
			reports.status[key] = status
			w.logf("image automation %s: %s", declaration, status)
		}
	}
}
