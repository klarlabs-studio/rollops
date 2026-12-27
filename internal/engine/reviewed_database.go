package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/rollout"
)

// DatabaseReview pins the command registrations for a release on one target.
type DatabaseReview struct {
	Hooks         release.DatabaseHooks
	ForwardDigest string
	ReverseDigest string
}

// ReviewDatabase resolves hook identities without executing any commands.
func ReviewDatabase(target string, hooks release.DatabaseHooks) (*DatabaseReview, error) {
	if hooks == (release.DatabaseHooks{}) {
		return nil, nil
	}
	if err := hooks.Validate(); err != nil {
		return nil, err
	}
	review := &DatabaseReview{Hooks: hooks}
	for _, entry := range []struct {
		command release.DatabaseCommand
		digest  *string
	}{{hooks.Forward, &review.ForwardDigest}, {hooks.Reverse, &review.ReverseDigest}} {
		if entry.command.Command != "" {
			_, observed, err := config.ResolveDatabaseCommand(target, entry.command)
			if err != nil {
				return nil, err
			}
			*entry.digest = observed.String()
		}
	}
	return review, nil
}

type databaseStatus string

const (
	databaseStarted   databaseStatus = "started"
	databaseCompleted databaseStatus = "completed"
)

type reviewedDatabaseProgress struct {
	Review  DatabaseReview
	Forward databaseStatus
	Reverse databaseStatus
	// ForwardRun and ReverseRun describe the latest run of each hook (#423).
	// A checkpoint written before they existed has neither.
	ForwardRun *hookRun `json:",omitempty"`
	ReverseRun *hookRun `json:",omitempty"`
}

// hookRun records one run of a reviewed hook, so that a hook which may still
// be running in another process is not started a second time (#423).
type hookRun struct {
	// RunID binds every checkpoint write to this run: a late write of a run
	// that another has superseded changes nothing.
	RunID     string    `json:"runId"`
	StartedAt time.Time `json:"startedAt,omitzero"`
	// Returned is set when the runner came back without confirming: the hook
	// is known to have stopped, so it may run again at once.
	Returned bool `json:"returned,omitempty"`
	// StartUnrecorded marks a run whose start nobody recorded: the hook
	// started under a version without run records (v1.5.0). StartedAt is
	// then the rollout's last change before recovery, the earliest the hook
	// can have started (#428).
	StartUnrecorded bool `json:"startUnrecorded,omitempty"`
	// EndConfirmed is set when a person confirmed that this run, which
	// nobody saw return, has ended (#428).
	EndConfirmed bool `json:"endConfirmed,omitempty"`
	// ConfirmedBy and ConfirmedReason name the person who confirmed that a
	// run nobody saw return had ended, and why.
	ConfirmedBy     string `json:"confirmedBy,omitempty"`
	ConfirmedReason string `json:"confirmedReason,omitempty"`
}

// hookWindow is the time in which a hook nobody saw return may still run.
type hookWindow struct {
	stage string
	// start is the run's recorded start or, when none was recorded, the
	// earliest it can have started.
	start, until  time.Time
	startRecorded bool
	// runID is the open run's id; empty for a run interrupted before runs
	// had ids, until recovery pins one.
	runID string
}

const (
	defaultHookTimeout = 5 * time.Minute
	maxHookTimeout     = 30 * time.Minute
)

// mayStillRun reports whether the hook of this stage may still be running
// somewhere, and until when: its own timeout stops it at the latest, and one
// lease period covers its last save. A run nobody saw return counts from its
// start; a checkpoint without a start time counts from the rollout's last
// change with the longest timeout a hook may have.
func (p reviewedDatabaseProgress) mayStillRun(reverse bool, lastChange time.Time, leaseTTL time.Duration) (hookWindow, bool) {
	status, run, command := p.Forward, p.ForwardRun, p.Review.Hooks.Forward
	if reverse {
		status, run, command = p.Reverse, p.ReverseRun, p.Review.Hooks.Reverse
	}
	if status != databaseStarted || run != nil && (run.Returned || run.EndConfirmed) {
		return hookWindow{}, false
	}
	w := hookWindow{stage: stageName(reverse), start: lastChange}
	if run != nil {
		w.runID = run.RunID
	}
	timeout := maxHookTimeout
	switch {
	case run != nil && run.StartUnrecorded:
		w.start = run.StartedAt
	case run != nil && !run.StartedAt.IsZero():
		w.start, w.startRecorded, timeout = run.StartedAt, true, command.Timeout
		if timeout == 0 {
			timeout = defaultHookTimeout
		}
	}
	// Never shorter than the hook's own timeout plus one lease period.
	timeout = max(timeout, command.Timeout)
	w.until = w.start.Add(timeout + leaseTTL)
	return w, true
}

func stageName(reverse bool) string {
	if reverse {
		return "reverse"
	}
	return "forward"
}

// HookStillRunningError refuses to start a reviewed database hook, or a
// deployment over it, while an earlier run of the hook may still be running
// (#423). It is an ErrTargetBusy that says until when.
type HookStillRunningError struct {
	Stage string
	// StartedAt is the hook's recorded start or, when StartRecorded is false,
	// the deployment's last change before it was interrupted.
	StartedAt     time.Time
	StartRecorded bool
	Until         time.Time
	// RunID is the run a confirmation may name (#430); empty when the run
	// has none yet.
	RunID string
}

func (e *HookStillRunningError) Error() string {
	start := "started at " + e.StartedAt.UTC().Format(time.RFC3339)
	if !e.StartRecorded {
		start = "recorded no start time; the deployment last changed at " + e.StartedAt.UTC().Format(time.RFC3339) + ", and the hook"
	}
	run := ""
	if e.RunID != "" {
		run = ", run " + e.RunID
	}
	return fmt.Sprintf("the reviewed database hook (%s%s) %s may still be running; it is repeated after %s, or earlier when a person confirms it ended",
		e.Stage, run, start, e.Until.UTC().Format(time.RFC3339))
}

// hookRunIDShape is the shape of the run ids the engine gives a hook run.
var hookRunIDShape = regexp.MustCompile(`^ro-[0-9]{8}T[0-9]{6}\.[0-9]{9}$`)

// ValidHookRunID reports whether id has the shape of a hook run id, so that
// callers can refuse anything else at the boundary.
func ValidHookRunID(id string) bool { return hookRunIDShape.MatchString(id) }

// HookRunChangedError refuses a confirmation that names another run than the
// open one (#430): the person confirmed a run they saw, which is not the one
// that may still be running now. They look again.
type HookRunChangedError struct {
	Stage, Named, Open string
}

func (e *HookRunChangedError) Error() string {
	return fmt.Sprintf("the confirmation names run %s of the reviewed database hook (%s), but the open run is %s; look at it before confirming",
		e.Named, e.Stage, runLabel(e.Open))
}

// runLabel names a hook run for people: "run <id>", or "a run without an id"
// for one interrupted before runs had ids (v1.5.0) and not yet pinned.
func runLabel(id string) string {
	if id == "" {
		return "a run without an id"
	}
	return "run " + id
}

func (e *HookRunChangedError) Unwrap() error { return ErrTargetBusy }

func (e *HookStillRunningError) Unwrap() error { return ErrTargetBusy }

func errHookMayStillRun(w hookWindow) error {
	return &HookStillRunningError{Stage: w.stage, StartedAt: w.start, StartRecorded: w.startRecorded, Until: w.until, RunID: w.runID}
}

type hookEndedKey struct{}

// WithDatabaseHookEndedConfirmed marks an apply, promote or rollback in
// which a person confirms that a reviewed database hook nobody saw return
// has ended, so that the hook, or a new deployment over it, need not wait
// for its timeout window. The reason is required and recorded with the
// person's name. Only a person or CI may confirm; the API refuses agents.
func WithDatabaseHookEndedConfirmed(ctx context.Context, reason string) context.Context {
	return context.WithValue(ctx, hookEndedKey{}, &hookConfirmation{reason: reason})
}

// WithDatabaseHookRunEndedConfirmed is WithDatabaseHookEndedConfirmed for one
// named run (#430): if the open run is another, the confirmation is refused.
func WithDatabaseHookRunEndedConfirmed(ctx context.Context, reason, runID string) context.Context {
	return context.WithValue(ctx, hookEndedKey{}, &hookConfirmation{reason: reason, runID: runID})
}

type hookConfirmation struct{ by, reason, runID string }

// withHookConfirmer names the person of a confirmed command.
func withHookConfirmer(ctx context.Context, actor rollout.Identity) context.Context {
	if c, ok := ctx.Value(hookEndedKey{}).(*hookConfirmation); ok && c.by == "" {
		return context.WithValue(ctx, hookEndedKey{}, &hookConfirmation{by: actor.Kind + ":" + actor.Name, reason: c.reason, runID: c.runID})
	}
	return ctx
}

// hookConfirmer returns who confirmed a hook's end, why, and the run they
// named, if any. A confirmation without a reason is refused.
func hookConfirmer(ctx context.Context) (by, reason, runID string, ok bool, err error) {
	c, found := ctx.Value(hookEndedKey{}).(*hookConfirmation)
	if !found || c.by == "" {
		return "", "", "", false, nil
	}
	if strings.TrimSpace(c.reason) == "" {
		return "", "", "", false, errors.Join(ErrDeploymentState, errors.New("confirming that a database hook ended needs a reason"))
	}
	return c.by, c.reason, c.runID, true, nil
}

func loadReviewedDatabase(r rollout.Rollout) (*reviewedDatabaseProgress, error) {
	if len(r.ReviewedDatabase) == 0 {
		return nil, nil
	}
	var state reviewedDatabaseProgress
	if err := json.Unmarshal(r.ReviewedDatabase, &state); err != nil || state.Review.Hooks == (release.DatabaseHooks{}) || state.Review.Hooks.Validate() != nil ||
		!validDatabaseCheckpoint(state.Review.Hooks.Forward, state.Review.ForwardDigest, state.Forward) ||
		!validDatabaseCheckpoint(state.Review.Hooks.Reverse, state.Review.ReverseDigest, state.Reverse) {
		return nil, ErrDeploymentState
	}
	return &state, nil
}

func validDatabaseCheckpoint(command release.DatabaseCommand, expected string, status databaseStatus) bool {
	if command.Command == "" {
		return expected == "" && status == ""
	}
	d, err := digest.Parse(expected)
	return err == nil && d.Algorithm() == digest.SHA256 && (status == "" || status == databaseStarted || status == databaseCompleted)
}

// errHookSuperseded reports a hook run whose checkpoint another run has
// replaced. Callers treat it like a lost lease: no transition, no target
// write, no phase change.
var errHookSuperseded = fmt.Errorf("%w: another run of the reviewed database hook has superseded this one", ErrTargetBusy)

// writeCheckpoint stores the hook checkpoint, and nothing else of the
// rollout, only while the run recorded for stage is still expectedRunID.
func (e *Engine) writeCheckpoint(ctx context.Context, r *rollout.Rollout, state reviewedDatabaseProgress, stage, expectedRunID string) error {
	encoded, err := json.Marshal(state)
	if err != nil {
		return err
	}
	written, err := e.store.SaveDatabaseCheckpoint(ctx, r.ID, encoded, stage, expectedRunID)
	if err != nil {
		return err
	}
	if !written {
		return errHookSuperseded
	}
	r.ReviewedDatabase = encoded
	return nil
}

func runID(run *hookRun) string {
	if run == nil {
		return ""
	}
	return run.RunID
}

type databaseOperationKey struct{}
type databaseForwardOperationKey struct{}

const (
	databaseOperationEnv        = "ROLLOPS_DATABASE_OPERATION_ID"
	databaseForwardOperationEnv = "ROLLOPS_DATABASE_FORWARD_OPERATION_ID"
)

func resolveReviewedDatabase(target string, command release.DatabaseCommand, expected string) ([]string, error) {
	args, current, err := config.ResolveDatabaseCommand(target, command)
	if err != nil || current.String() != expected {
		return nil, errors.Join(ErrDeploymentState, errors.New("reviewed database command registration changed"))
	}
	return args, nil
}

func databaseKey(id, stage string) string {
	return digest.Of([]byte("database\x00" + id + "\x00" + stage)).String()
}

func (e *Engine) runReviewedDatabase(ctx context.Context, r *rollout.Rollout, state *reviewedDatabaseProgress, reverse bool) error {
	command, expected, status, stage := state.Review.Hooks.Forward, state.Review.ForwardDigest, &state.Forward, "forward"
	if reverse {
		command, expected, status, stage = state.Review.Hooks.Reverse, state.Review.ReverseDigest, &state.Reverse, "reverse"
	}
	if command.Command == "" || *status == databaseCompleted {
		return nil
	}
	args, err := resolveReviewedDatabase(r.TargetRef, command, expected)
	if err != nil {
		return err
	}
	run := &state.ForwardRun
	if reverse {
		run = &state.ReverseRun
	}
	var confirmed *hookRun
	if window, running := state.mayStillRun(reverse, r.UpdatedAt, e.leaseTTL); running && e.now().Before(window.until) {
		by, reason, named, ok, err := hookConfirmer(ctx)
		if err != nil {
			return err
		}
		if !ok {
			return errHookMayStillRun(window)
		}
		if named != "" && named != window.runID {
			return &HookRunChangedError{Stage: stage, Named: named, Open: window.runID}
		}
		confirmed = &hookRun{ConfirmedBy: by, ConfirmedReason: reason}
		e.record(audit.Entry{Action: audit.ActionApply, RolloutID: r.ID, TargetRef: r.TargetRef, Phase: string(r.Phase),
			Actor: rollout.Identity{Name: by}, Detail: "operator confirmed that " + runLabel(window.runID) + " of the reviewed database hook (" + stage + ") ended: " + reason})
	}
	previous := runID(*run)
	*status = databaseStarted
	*run = &hookRun{RunID: e.newID(), StartedAt: e.now()}
	if confirmed != nil {
		(*run).ConfirmedBy, (*run).ConfirmedReason = confirmed.ConfirmedBy, confirmed.ConfirmedReason
	}
	mine := (*run).RunID
	if err := e.writeCheckpoint(ctx, r, *state, stage, previous); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, databaseOperationKey{}, databaseKey(r.ID, stage))
	forwardKey := ""
	if reverse && state.Review.Hooks.Forward.Command != "" {
		forwardKey = databaseKey(r.ID, "forward")
	}
	ctx = context.WithValue(ctx, databaseForwardOperationKey{}, forwardKey)
	timeout := command.Timeout
	if timeout == 0 {
		timeout = defaultHookTimeout
	}
	hookCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := e.dbRollback.Run(hookCtx, args); err != nil {
		// Only a hook that ended by itself has returned and may run again at
		// once. One stopped by its timeout or a cancelled caller did not: the
		// database may still finish its statement, so the window or an
		// operator's confirmation decides (#423).
		(*run).Returned = !errors.Is(err, errCommandStopped) && hookCtx.Err() == nil
		// Record the outcome for this run even if the caller has gone. A
		// superseded run records nothing.
		if saveErr := e.writeCheckpoint(context.WithoutCancel(ctx), r, *state, stage, mine); saveErr != nil {
			return e.hookSuperseded(r, stage, mine, "ended without confirming", saveErr)
		}
		return errors.Join(ErrTargetUnavailable, errors.New("reviewed database command did not confirm completion"))
	}
	*status = databaseCompleted
	if err := e.writeCheckpoint(context.WithoutCancel(ctx), r, *state, stage, mine); err != nil {
		return e.hookSuperseded(r, stage, mine, "completed", err)
	}
	return nil
}

// hookSuperseded records, for a run another has superseded, what it did:
// a late completion is a fact about the database, kept in the audit even
// though the newer run's own result decides the deployment.
func (e *Engine) hookSuperseded(r *rollout.Rollout, stage, run, outcome string, err error) error {
	if !errors.Is(err, errHookSuperseded) {
		return err
	}
	e.record(audit.Entry{Action: audit.ActionApply, RolloutID: r.ID, TargetRef: r.TargetRef, Phase: string(r.Phase),
		Detail: "the reviewed database hook (" + stage + ") run " + run + " " + outcome + " after a newer run superseded it"})
	return err
}

func (p *reviewedDatabaseProgress) promotionStarted() bool {
	return p != nil && p.Review.Hooks.When == release.DatabasePostPromote && p.Forward != ""
}

func (p reviewedDatabaseProgress) checkRollback(target string) (needsReverse bool, err error) {
	hooks := p.Review.Hooks
	if hooks.Forward.Command != "" && p.Forward == "" {
		return false, nil
	}
	if hooks.Reverse.Command == "" {
		if !hooks.BackwardCompatible {
			return false, errors.Join(ErrDeploymentState, errors.New("database rollback requires a reviewed reverse command"))
		}
		return false, nil
	}
	if p.Reverse != databaseCompleted {
		_, err := resolveReviewedDatabase(target, hooks.Reverse, p.Review.ReverseDigest)
		return true, err
	}
	return true, nil
}

// checkHookSettled refuses a new deployment while the target's latest
// rollout has a reviewed hook that may still be running, or a post-promote
// hook whose outcome nobody has confirmed (#423). The checkpoint is stored,
// so this holds after a crash too, which no lease can cover.
func (e *Engine) checkHookSettled(ctx context.Context, ref string) error {
	history, err := e.targetHistory(ctx, ref)
	if err != nil || len(history) == 0 {
		return err
	}
	latest := history[0]
	database, err := loadReviewedDatabase(latest)
	if err != nil || database == nil {
		return err
	}
	for _, reverse := range []bool{false, true} {
		if window, running := database.mayStillRun(reverse, latest.UpdatedAt, e.leaseTTL); running && e.now().Before(window.until) {
			if err := e.confirmHookEnded(ctx, &latest, database, reverse, window); err != nil {
				return err
			}
		}
	}
	if latest.Phase == rollout.PhaseVerifying && database.Review.Hooks.When == release.DatabasePostPromote && database.Forward == databaseStarted {
		return fmt.Errorf("%w: deployment %s has a post-promote database hook without a confirmed outcome; promote or roll it back first",
			ErrTargetBusy, latest.ID)
	}
	return nil
}

// confirmHookEnded records, on the interrupted run itself, that a person
// confirmed its end (#428). Without a confirmation the hook may still run,
// and the deployment over it is refused. The caller holds the target lease.
func (e *Engine) confirmHookEnded(ctx context.Context, r *rollout.Rollout, database *reviewedDatabaseProgress, reverse bool, window hookWindow) error {
	by, reason, named, ok, err := hookConfirmer(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return errHookMayStillRun(window)
	}
	if named != "" && named != window.runID {
		return &HookRunChangedError{Stage: window.stage, Named: named, Open: window.runID}
	}
	run := &database.ForwardRun
	if reverse {
		run = &database.ReverseRun
	}
	previous := runID(*run)
	ended := hookRun{RunID: previous, StartedAt: window.start, StartUnrecorded: !window.startRecorded}
	if *run != nil {
		ended = **run
	}
	if ended.RunID == "" {
		ended.RunID = e.newID()
	}
	ended.EndConfirmed, ended.ConfirmedBy, ended.ConfirmedReason = true, by, reason
	*run = &ended
	if err := e.writeCheckpoint(ctx, r, *database, window.stage, previous); err != nil {
		return err
	}
	e.record(audit.Entry{Action: audit.ActionApply, RolloutID: r.ID, TargetRef: r.TargetRef, Phase: string(r.Phase),
		Actor: rollout.Identity{Name: by}, Detail: "confirmed that " + runLabel(previous) + " of the reviewed database hook (" + window.stage + ") of this deployment ended: " + reason})
	return nil
}

// pinUnrecordedStart gives a hook that started before run records existed
// a run whose start is the rollout's last change, before recovery changes
// it (#428): the window of such a hook counts from there, not from the
// recovery. The caller holds the target lease.
func (e *Engine) pinUnrecordedStart(ctx context.Context, r *rollout.Rollout) error {
	database, err := loadReviewedDatabase(*r)
	if err != nil || database == nil {
		return err
	}
	for _, reverse := range []bool{false, true} {
		status, run := database.Forward, &database.ForwardRun
		if reverse {
			status, run = database.Reverse, &database.ReverseRun
		}
		if status != databaseStarted || *run != nil {
			continue
		}
		*run = &hookRun{RunID: e.newID(), StartedAt: r.UpdatedAt, StartUnrecorded: true}
		if err := e.writeCheckpoint(ctx, r, *database, stageName(reverse), ""); err != nil {
			return err
		}
	}
	return nil
}
