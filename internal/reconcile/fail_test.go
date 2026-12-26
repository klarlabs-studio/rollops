package reconcile

import (
	"errors"
	"testing"
	"time"
)

func TestPermanentFailureClassification(t *testing.T) {
	cases := []struct {
		err  string
		want bool
	}{
		{`Forbidden: middlewares.traefik.io "x" is forbidden`, true},
		{`kubectl apply -f -: exit status 1: Error from server (Forbidden): ...`, true},
		{`Unauthorized`, true},
		{`connection refused`, false},
		{`i/o timeout`, false},
		{`Conflict: apply conflict`, false},
		{"", false},
	}
	for _, tc := range cases {
		if got := permanentFailure(tc.err); got != tc.want {
			t.Errorf("permanentFailure(%q) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// Forbidden escalates on the FIRST tick and stays quiet afterwards — that is
// the whole point of #182 suggestion 3. Retrying it every 60s cannot heal RBAC.
func TestFailStreak_ForbiddenEscalatesImmediatelyThenQuiets(t *testing.T) {
	f := newFailStreak(10)
	const msg = `Forbidden: middlewares.traefik.io "security-headers" is forbidden`

	if v := f.noteError("repo", errors.New(msg)); v != failEscalate {
		t.Fatalf("first Forbidden: %v, want escalate", v)
	}
	held, ok := f.held("repo")
	if !ok || held != msg {
		t.Fatalf("held after escalate: %q ok=%v", held, ok)
	}
	for i := 0; i < 5; i++ {
		if v := f.noteError("repo", errors.New(msg)); v != failQuiet {
			t.Fatalf("tick %d after escalate: %v, want quiet", i+2, v)
		}
	}
}

// Transient failures keep retrying and only escalate once they have been the
// SAME error for `after` consecutive ticks — mirroring driftStreak.
func TestFailStreak_TransientEscalatesAtThreshold(t *testing.T) {
	f := newFailStreak(3)
	const msg = "connection refused"

	if v := f.noteError("a", errors.New(msg)); v != failFresh {
		t.Fatalf("tick 1: %v, want fresh", v)
	}
	if v := f.noteError("a", errors.New(msg)); v != failFresh {
		t.Fatalf("tick 2: %v, want fresh", v)
	}
	if v := f.noteError("a", errors.New(msg)); v != failEscalate {
		t.Fatalf("tick 3: %v, want escalate", v)
	}
	if _, ok := f.held("a"); ok {
		t.Fatal("transient failures must not enter the permanent hold")
	}
	if v := f.noteError("a", errors.New(msg)); v != failQuiet {
		t.Fatalf("tick 4: %v, want quiet", v)
	}
}

// A changed error text resets the streak: a new failure is a new problem.
func TestFailStreak_ResetsWhenErrorChanges(t *testing.T) {
	f := newFailStreak(2)
	f.noteError("a", errors.New("connection refused"))
	f.noteError("a", errors.New("connection refused")) // escalated
	if v := f.noteError("a", errors.New("i/o timeout")); v != failFresh {
		t.Fatalf("changed error: %v, want fresh", v)
	}
	if v := f.noteError("a", errors.New("i/o timeout")); v != failEscalate {
		t.Fatalf("second tick of new error: %v, want escalate", v)
	}
}

// Success clears; a later failure is judged afresh.
func TestFailStreak_ClearOnSuccess(t *testing.T) {
	f := newFailStreak(2)
	f.noteError("a", errors.New("connection refused"))
	f.noteError("a", nil) // success
	if v := f.noteError("a", errors.New("connection refused")); v != failFresh {
		t.Fatalf("after success: %v, want fresh", v)
	}
}

// A Git change for the repo must reopen a permanent hold — desired state moved,
// so the previously-known Forbidden deserves another look.
func TestFailStreak_ClearRepoReleasesHold(t *testing.T) {
	f := newFailStreak(10)
	f.noteError("acme", errors.New("Forbidden: no"))
	f.noteError("acme/app.yaml", errors.New("Forbidden: no"))
	f.noteError("other", errors.New("Forbidden: no"))
	f.clearRepo("acme")
	if _, ok := f.held("acme"); ok {
		t.Fatal("repo key still held after clearRepo")
	}
	if _, ok := f.held("acme/app.yaml"); ok {
		t.Fatal("target key still held after clearRepo")
	}
	if _, ok := f.held("other"); !ok {
		t.Fatal("clearRepo must not touch a different repo")
	}
}

func TestFailStreak_ScopesPerKey(t *testing.T) {
	f := newFailStreak(2)
	f.noteError("a", errors.New("connection refused"))
	if v := f.noteError("b", errors.New("connection refused")); v != failFresh {
		t.Fatalf("b escalated on its first tick: %v", v)
	}
}

// A permanent refusal was held until Git changed or the process restarted.
// One 401 during a token rotation therefore stopped the target, and any
// canary in flight on it, indefinitely. The hold now expires, rollops tries
// once more, and a refusal that repeats is held again without a new log line.
func TestFailStreak_PermanentHoldExpires(t *testing.T) {
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	f := newFailStreak(3)
	f.now = func() time.Time { return now }
	const msg = "apply: Unauthorized"

	if v := f.noteError("repo/a", errors.New(msg)); v != failEscalate {
		t.Fatalf("first permanent failure = %v, want escalate", v)
	}
	if _, held := f.held("repo/a"); !held {
		t.Fatal("not held right after a permanent failure")
	}
	now = now.Add(permanentHoldFor + time.Minute)
	if _, held := f.held("repo/a"); held {
		t.Fatal("still held after the hold expired; a transient 401 would block forever")
	}
	if v := f.noteError("repo/a", errors.New(msg)); v != failQuiet {
		t.Fatalf("same refusal after the retry = %v, want quiet (already reported)", v)
	}
	if _, held := f.held("repo/a"); !held {
		t.Fatal("a refusal that repeats after the retry must be held again")
	}
}

// #397: an expired registry credential was named ten times and then never
// again; days later the log held only healthy lines. Silence about an
// identical failure stays (#182), but a failure that lasts is said again
// hourly, with how long it has lasted.
func TestFailStreak_RemindsHourlyOfALastingFailure(t *testing.T) {
	start := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	clock := start
	f := newFailStreak(3)
	f.now = func() time.Time { return clock }
	tick := func(err error) failVerdict {
		v := f.noteError("repo", err)
		clock = clock.Add(time.Minute)
		return v
	}
	listTags := errors.New("image automation could not list registry tags: DENIED: denied")

	for i, want := range []failVerdict{failFresh, failFresh, failEscalate, failQuiet} {
		if got := tick(listTags); got != want {
			t.Fatalf("tick %d = %v, want %v", i+1, got, want)
		}
	}
	escalated := start.Add(2 * time.Minute)

	clock = escalated.Add(failureReminderEvery - time.Second)
	if got := tick(listTags); got != failQuiet {
		t.Fatalf("just under an hour after the escalation = %v, want quiet", got)
	}
	clock = escalated.Add(failureReminderEvery)
	if got := f.failingFor("repo"); got != failureReminderEvery+2*time.Minute {
		t.Fatalf("failingFor = %s, want %s since the first sighting", got, failureReminderEvery+2*time.Minute)
	}
	if got := tick(listTags); got != failRemind {
		t.Fatalf("an hour after the escalation = %v, want a reminder", got)
	}
	if got := tick(listTags); got != failQuiet {
		t.Fatalf("right after a reminder = %v, want quiet", got)
	}
	clock = clock.Add(failureReminderEvery)
	if got := tick(listTags); got != failRemind {
		t.Fatalf("another hour on = %v, want a second reminder", got)
	}

	// A changed text is news, but the target has not stopped failing.
	before := f.failingFor("repo")
	if got := tick(errors.New("signature does not verify")); got != failFresh {
		t.Fatalf("changed text = %v, want fresh", got)
	}
	if got := f.failingFor("repo"); got < before {
		t.Fatalf("failingFor after a changed text = %s, want it to keep counting from %s", got, before)
	}

	f.noteError("repo", nil)
	if got := f.failingFor("repo"); got != 0 {
		t.Fatalf("failingFor after a success = %s, want 0", got)
	}
}

// A permanent refusal escalates on its first sighting and is retried only after
// its hold; the retry an hour on is the reminder.
func TestFailStreak_RemindsOfALastingPermanentFailure(t *testing.T) {
	clock := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	f := newFailStreak(10)
	f.now = func() time.Time { return clock }
	forbidden := errors.New(`Forbidden: deployments.apps "shop" is forbidden`)
	if got := f.noteError("repo", forbidden); got != failEscalate {
		t.Fatalf("first Forbidden = %v, want escalate", got)
	}
	clock = clock.Add(permanentHoldFor + time.Second)
	if got := f.noteError("repo", forbidden); got != failQuiet {
		t.Fatalf("retry after the hold = %v, want quiet", got)
	}
	clock = clock.Add(failureReminderEvery)
	if got := f.noteError("repo", forbidden); got != failRemind {
		t.Fatalf("retry an hour on = %v, want a reminder", got)
	}
}
