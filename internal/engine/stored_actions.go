package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

// ErrDeploymentState reports a typed command the current rollout cannot take.
var ErrDeploymentState = errors.New("deployment is not in the required state")

// ControlStoredDeployment serializes a typed deployment command with other
// writes to the same target, then re-reads the rollout under that lease.
func (e *Engine) ControlStoredDeployment(ctx context.Context, id identity.PlanID,
	op func(rollout.Rollout) (rollout.Rollout, error)) (rollout.Rollout, error) {
	r, release, err := e.holdTarget(ctx, string(id))
	if err != nil {
		return r, err
	}
	defer release()
	current, err := e.Status(ctx, string(id))
	if err != nil {
		return current, err
	}
	if current.TargetRef != r.TargetRef {
		return current, ErrDeploymentState
	}
	return op(current)
}

// ControlCurrentStoredDeployment only runs the command for the latest deployment
// on the target. A historical deployment cannot describe the live workload.
func (e *Engine) ControlCurrentStoredDeployment(ctx context.Context, id identity.PlanID,
	op func(rollout.Rollout) (rollout.Rollout, error)) (rollout.Rollout, error) {
	return e.ControlStoredDeployment(ctx, id, func(r rollout.Rollout) (rollout.Rollout, error) {
		history, err := e.targetHistory(ctx, r.TargetRef)
		if err != nil {
			return r, err
		}
		if len(history) == 0 || history[0].ID != r.ID {
			return r, ErrDeploymentState
		}
		return op(r)
	})
}

// CancelAdmitted stops future rollout work without undoing completed changes.
func (e *Engine) CancelAdmitted(ctx context.Context, id identity.PlanID, actor rollout.Identity, reason string) (rollout.Rollout, error) {
	ctx = withCommandReason(ctx, reason)
	return e.ControlStoredDeployment(ctx, id, func(r rollout.Rollout) (rollout.Rollout, error) {
		switch r.Phase {
		case rollout.PhaseCancelled:
			return r, nil
		case rollout.PhaseDeploying, rollout.PhasePaused, rollout.PhaseVerifying, rollout.PhaseRollingBack:
		default:
			return r, ErrDeploymentState
		}
		if r.Phase == rollout.PhaseVerifying && r.Strategy == rollout.StrategyBlueGreen {
			gateway, err := loadReviewedGateway(r)
			if err != nil {
				return r, err
			}
			if gateway != nil && (gateway.Pending != nil || gateway.LastKey == reviewedGatewayKey(r.ID, "promote")) {
				return r, ErrDeploymentState
			}
		}
		prune, err := loadReviewedPrune(r)
		if err != nil || prune != nil && prune.Started {
			return r, errors.Join(ErrDeploymentState, err)
		}
		database, err := loadReviewedDatabase(r)
		if err != nil {
			return r, err
		}
		if database != nil && (database.Forward == databaseStarted || database.Reverse == databaseStarted ||
			database.Forward == databaseCompleted && !database.Review.Hooks.BackwardCompatible) {
			return r, ErrDeploymentState
		}
		if err := e.checkRolloutGovernance(ctx, "cancel", r, actor); err != nil {
			return r, err
		}
		r.Phase = rollout.PhaseCancelled
		r.StepperSnap = nil
		r.UpdatedAt = e.now()
		if err := e.saveTransition(ctx, r, actor, event.DeploymentCancelled); err != nil {
			return r, err
		}
		e.record(audit.Entry{Action: audit.ActionApply, Actor: actor, RolloutID: r.ID, TargetRef: r.TargetRef, Phase: string(r.Phase)})
		return r, nil
	})
}

// PauseAdmitted holds a canary at its currently applied step.
func (e *Engine) PauseAdmitted(ctx context.Context, id identity.PlanID, actor rollout.Identity, reason string) (rollout.Rollout, error) {
	return e.controlProgressive(ctx, id, actor, reason, "pause", rollout.PhaseDeploying, rollout.PhasePaused, e.pauseCanary)
}

// ResumeAdmitted resumes a held deployment and restarts any current bake. A
// canary paused on inconclusive checks past its limit fails instead: the
// limit holds without a daemon too (INV-008).
func (e *Engine) ResumeAdmitted(ctx context.Context, id identity.PlanID, actor rollout.Identity, reason string) (rollout.Rollout, error) {
	failed, expired, err := e.reviewUnclearPause(ctx, id, false)
	if expired {
		return failed, errors.Join(fmt.Errorf("%w: the canary's checks stayed inconclusive past its time limit, so it failed instead of resuming",
			ErrDeploymentState), err)
	}
	return e.controlProgressive(ctx, id, actor, reason, "resume", rollout.PhasePaused, rollout.PhaseDeploying, e.resumeProgressive)
}

func (e *Engine) controlProgressive(ctx context.Context, id identity.PlanID, actor rollout.Identity, reason string,
	action audit.Action, before, after rollout.Phase, run func(context.Context, rollout.Rollout, rollout.Identity) (rollout.Rollout, error)) (rollout.Rollout, error) {
	ctx = withCommandReason(ctx, reason)
	return e.ControlCurrentStoredDeployment(ctx, id, func(r rollout.Rollout) (rollout.Rollout, error) {
		supported := r.Strategy == rollout.StrategyCanary || action == "resume" && (r.Strategy == rollout.StrategyRolling || r.Strategy == rollout.StrategyDirect || r.Strategy == rollout.StrategyBlueGreen)
		if !supported || len(r.StepperSnap) == 0 {
			return r, ErrDeploymentState
		}
		if r.Phase == after {
			return r, nil
		}
		if r.Phase != before {
			return r, ErrDeploymentState
		}
		if err := e.checkRolloutGovernance(ctx, action, r, actor); err != nil {
			return r, err
		}
		return run(ctx, r, actor)
	})
}

// PromoteAdmitted applies the existing verification and promotion gates under
// the target lease for the named deployment.
func (e *Engine) PromoteAdmitted(ctx context.Context, id identity.PlanID, actor rollout.Identity, reason string) (rollout.Rollout, error) {
	return e.PromoteAdmittedChecked(ctx, id, actor, reason, nil)
}

// PromoteAdmittedChecked checks a system caller's live desired-state intent
// under the target lease before verification and promotion.
func (e *Engine) PromoteAdmittedChecked(ctx context.Context, id identity.PlanID, actor rollout.Identity, reason string,
	check func(rollout.Rollout) error) (rollout.Rollout, error) {
	ctx = withHookConfirmer(withCommandReason(ctx, reason), actor)
	return e.ControlCurrentStoredDeployment(ctx, id, func(r rollout.Rollout) (rollout.Rollout, error) {
		if r.Phase == rollout.PhasePromoted {
			return r, nil
		}
		if r.Phase != rollout.PhaseVerifying {
			return r, ErrDeploymentState
		}
		if check != nil {
			if err := check(r); err != nil {
				return r, err
			}
		}
		return e.promote(ctx, r, actor, false)
	})
}

// RollbackAdmitted restores the previous distinct, promoted deployment on the
// target. The caller validates the baseline's plan and checksum under the lease.
func (e *Engine) RollbackAdmitted(ctx context.Context, id identity.PlanID, deployedChecksum string, actor rollout.Identity, reason string,
	validate func(identity.PlanID, string) error) (rollout.Rollout, error) {
	return e.controlAdmittedRollback(ctx, id, deployedChecksum, validate,
		func(r rollout.Rollout, prior rollout.Rollout) (rollout.Rollout, error) {
			if err := e.checkRolloutGovernance(ctx, audit.ActionRollback, r, actor); err != nil {
				return r, err
			}
			return e.restoreReviewed(withHookConfirmer(withCommandReason(ctx, reason), actor), r, deployedChecksum, prior.Desired, actor, true)
		})
}

// AutoRollbackAdmitted restores a reviewed baseline after a definitive
// verification failure. Authorization and evidence are checked under the lease.
func (e *Engine) AutoRollbackAdmitted(ctx context.Context, id identity.PlanID, deployedChecksum string, actor rollout.Identity,
	authorize func(rollout.Rollout) error, validate func(identity.PlanID, string) error) (rollout.Rollout, error) {
	return e.controlAdmittedRollback(ctx, id, deployedChecksum, validate,
		func(r rollout.Rollout, prior rollout.Rollout) (rollout.Rollout, error) {
			database, err := loadReviewedDatabase(r)
			if err != nil {
				return r, err
			}
			if database.promotionStarted() {
				return r, nil
			}
			if r.Strategy == rollout.StrategyRolling || r.Strategy == rollout.StrategyDirect || r.Strategy == rollout.StrategyBlueGreen {
				return e.observeAndRestoreCandidate(ctx, id, r, prior, deployedChecksum, actor, authorize)
			}
			if r.Phase != rollout.PhaseFailed || r.Strategy != rollout.StrategyCanary {
				return r, nil
			}
			failure, err := e.latestDeploymentEvent(ctx, id)
			if err != nil {
				return r, err
			}
			if failure.Type != event.DeploymentFailed {
				return r, nil
			}
			var reason string
			switch failure.Metadata[event.FailureCauseKey] {
			case event.FailureCauseCanaryHealth:
				reason = "automatic rollback after canary health failure"
			case event.FailureCauseCanaryAnalysis:
				reason = "automatic rollback after canary metrics failure"
			case event.FailureCauseCanaryHTTP:
				reason = "automatic rollback after canary HTTP probe failure"
			case event.FailureCauseCanaryTCP:
				reason = "automatic rollback after canary TCP probe failure"
			case event.FailureCauseCanaryCommand:
				reason = "automatic rollback after canary smoke command failure"
			case event.FailureCauseCanaryUnclear:
				reason = "automatic rollback after canary checks stayed inconclusive past the time limit"
			default:
				return r, nil
			}
			if err := authorize(r); err != nil {
				return r, err
			}
			if err := e.checkRolloutGovernance(ctx, audit.ActionRollback, r, actor); err != nil {
				return r, err
			}
			ctx := withCommandReason(ctx, reason)
			return e.restoreReviewed(ctx, r, deployedChecksum, prior.Desired, actor, true)
		})
}

// ResumeInterruptedRollback continues a checkpointed restore with its original
// principal and reason. Admission and recovery share the target lease.
func (e *Engine) ResumeInterruptedRollback(ctx context.Context, id identity.PlanID, deployedChecksum string,
	validate func(identity.PlanID, string) error) (rollout.Rollout, error) {
	return e.controlAdmittedRollback(ctx, id, deployedChecksum, validate,
		func(r rollout.Rollout, prior rollout.Rollout) (rollout.Rollout, error) {
			if r.Phase != rollout.PhaseRollingBack {
				return r, nil
			}
			intent, err := e.latestDeploymentEvent(ctx, id)
			if err != nil {
				return r, err
			}
			if intent.Type != event.RollbackStarted {
				return r, nil
			}
			actor := rollout.Identity{Kind: string(intent.Principal.Type), Name: intent.Principal.ID}
			return e.restoreReviewed(withCommandReason(ctx, intent.Metadata["reason"]), r, deployedChecksum, prior.Desired, actor, false)
		})
}

func (e *Engine) controlAdmittedRollback(ctx context.Context, id identity.PlanID, deployedChecksum string,
	validate func(identity.PlanID, string) error, execute func(rollout.Rollout, rollout.Rollout) (rollout.Rollout, error)) (rollout.Rollout, error) {
	return e.ControlStoredDeployment(ctx, id, func(r rollout.Rollout) (rollout.Rollout, error) {
		if r.Phase == rollout.PhaseRolledBack {
			return r, nil
		}
		switch r.Phase {
		case rollout.PhaseDeploying, rollout.PhasePaused:
			// Only a canary with saved progress can have a reviewed in-flight exposure.
			if r.Strategy != rollout.StrategyCanary || r.StepIndex == 0 || len(r.StepperSnap) == 0 {
				return r, ErrDeploymentState
			}
		case rollout.PhasePromoted, rollout.PhaseVerifying, rollout.PhaseFailed, rollout.PhaseRollingBack:
		default:
			return r, ErrDeploymentState
		}
		if r.Phase != rollout.PhaseRollingBack && (r.Desired.Checksum != deployedChecksum || r.RollbackBlocked != "") {
			return r, ErrDeploymentState
		}
		history, err := e.targetHistory(ctx, r.TargetRef)
		if err != nil {
			return r, err
		}
		if len(history) == 0 || history[0].ID != r.ID {
			return r, ErrDeploymentState
		}
		prior, ok := previousStoredBaseline(history[1:], deployedChecksum)
		if !ok {
			return r, ErrDeploymentState
		}
		if err := validate(identity.PlanID(prior.ID), prior.Desired.Checksum); err != nil {
			return r, err
		}
		return execute(r, prior)
	})
}

// StoredRollbackBaseline identifies the reviewed deployment that may represent
// the observed state. The caller still verifies its plan and catalog scope.
func (e *Engine) StoredRollbackBaseline(ctx context.Context, proposal Plan) (rollout.Rollout, bool, error) {
	history, err := e.targetHistory(ctx, proposal.TargetRef)
	if err != nil {
		return rollout.Rollout{}, false, err
	}
	baseline, ok := previousStoredBaseline(history, proposal.Desired.Checksum)
	if !ok || observedDigest(baseline.Desired.Checksum) != proposal.ObservedDigest() {
		return rollout.Rollout{}, false, nil
	}
	if validateStoredRollback(proposal.Desired, baseline.Desired) != nil ||
		e.compareRollbackBaseline(ctx, proposal.TargetRef, proposal.Desired, baseline.Desired) != "" {
		return rollout.Rollout{}, false, nil
	}
	return baseline, true, nil
}

// previousStoredBaseline selects the last settled state. After a restore, the
// promoted deployment that originally reviewed the restored bytes is the source.
func previousStoredBaseline(history []rollout.Rollout, desired string) (rollout.Rollout, bool) {
	if len(history) == 0 {
		return rollout.Rollout{}, false
	}
	active := history[0]
	checksum := active.Desired.Checksum
	if checksum == "" || checksum == desired {
		return rollout.Rollout{}, false
	}
	if _, err := identity.ParsePlanID(active.ID); err != nil {
		return rollout.Rollout{}, false
	}
	if active.Phase == rollout.PhasePromoted {
		return active, true
	}
	if active.Phase == rollout.PhaseRolledBack {
		for _, prior := range history[1:] {
			if prior.Phase == rollout.PhasePromoted && prior.Desired.Checksum == checksum {
				if _, err := identity.ParsePlanID(prior.ID); err == nil {
					return prior, true
				}
			}
		}
	}
	return rollout.Rollout{}, false
}

// LatestTargetRollout returns the same current deployment used for controls.
func (e *Engine) LatestTargetRollout(ctx context.Context, ref string) (rollout.Rollout, bool, error) {
	history, err := e.targetHistory(ctx, ref)
	if err != nil || len(history) == 0 {
		return rollout.Rollout{}, false, err
	}
	return history[0], true, nil
}

// PromotedTargetRollout returns the target's last promotion, including the
// restored promotion after a rollback.
func (e *Engine) PromotedTargetRollout(ctx context.Context, ref string) (rollout.Rollout, bool, error) {
	history, err := e.targetHistory(ctx, ref)
	if err != nil {
		return rollout.Rollout{}, false, err
	}
	for i, r := range history {
		if r.Phase == rollout.PhasePromoted || r.Phase == rollout.PhaseRolledBack {
			prior, ok := previousStoredBaseline(history[i:], "")
			return prior, ok, nil
		}
	}
	return rollout.Rollout{}, false, nil
}

func (e *Engine) targetHistory(ctx context.Context, ref string) ([]rollout.Rollout, error) {
	rs, err := e.store.ListRollouts(ctx, 0)
	if err != nil {
		return nil, err
	}
	rs = slices.DeleteFunc(rs, func(r rollout.Rollout) bool { return r.TargetRef != ref })
	slices.SortFunc(rs, func(a, b rollout.Rollout) int {
		if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
			return order
		}
		return cmp.Compare(b.ID, a.ID)
	})
	return rs, nil
}

// RecoverStoredDeployments resumes an admitted deployment's saved health gates.
// An interrupted deployment with no progress snapshot has unknown target
// state and fails without replaying target apply.
func (e *Engine) RecoverStoredDeployments(ctx context.Context) error {
	rs, err := e.store.ListRollouts(ctx, 0)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range rs {
		id, err := identity.ParsePlanID(r.ID)
		if err != nil {
			continue
		}
		switch r.Phase {
		case rollout.PhaseDeploying:
			_, err = e.advanceStoredDeployment(ctx, id)
		case rollout.PhasePaused:
			_, _, err = e.reviewUnclearPause(ctx, id, true)
		default:
			continue
		}
		if err != nil && !errors.Is(err, ErrTargetBusy) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// WaitStoredDeployment drives saved progress for the catalog worker. The
// persisted plan lets daemon recovery continue after shutdown.
func (e *Engine) WaitStoredDeployment(ctx context.Context, id identity.PlanID) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		r, err := e.advanceStoredDeployment(ctx, id)
		if !errors.Is(err, ErrTargetBusy) {
			canaryHeld := r.Strategy == rollout.StrategyCanary && r.Phase == rollout.PhasePaused
			if err != nil || r.Phase != rollout.PhaseDeploying && !canaryHeld {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (e *Engine) advanceStoredDeployment(ctx context.Context, id identity.PlanID) (rollout.Rollout, error) {
	return e.ControlStoredDeployment(ctx, id, func(current rollout.Rollout) (rollout.Rollout, error) {
		if current.Phase != rollout.PhaseDeploying {
			return current, nil
		}
		if len(current.StepperSnap) > 0 {
			next, err := e.tickLocked(ctx, current, nil)
			return *next, err
		}
		next, err := e.recoverInterrupted(ctx, current, "the rollout was interrupted before it recorded progress")
		return *next, err
	})
}

// reviewUnclearPause handles a canary that holds its weight because its
// checks were inconclusive (ADR-0011 item 2). It runs under the target lease
// and never touches a person's pause.
//
//   - Past the limit, the hold counts as a failed check.
//   - Before it, and only when recheck is set (the daemon), the checks run
//     again once the step's interval has passed: a pass resumes the SAME
//     step with a fresh bake, never the next weight; a failure takes the
//     failure path at once; an unclear reading keeps holding, and the first
//     UnclearSince stays, so the deadline cannot be extended.
//
// It reports whether this call failed the deployment.
func (e *Engine) reviewUnclearPause(ctx context.Context, id identity.PlanID, recheck bool) (rollout.Rollout, bool, error) {
	failedNow := false
	r, err := e.ControlStoredDeployment(ctx, id, func(current rollout.Rollout) (rollout.Rollout, error) {
		if current.Phase != rollout.PhasePaused || len(current.StepperSnap) == 0 {
			return current, nil
		}
		var persisted stepperPersist
		if err := json.Unmarshal(current.StepperSnap, &persisted); err != nil {
			return current, fmt.Errorf("engine: unclear pause %s: %w", id, err)
		}
		if persisted.UnclearSince.IsZero() {
			return current, nil // a person's pause, or one from before v1.5.0
		}
		limit := unclearLimit(persisted.Plan)
		worker := rollout.Identity{Kind: "system", Name: "rollops"}
		if e.now().Sub(persisted.UnclearSince) >= limit {
			cause := fmt.Errorf("%w: inconclusive for %s at step %d/%d (%d%%)", errCanaryUnclear,
				limit, current.StepIndex, current.StepTotal, current.StepWeight)
			failed, err := e.failUnclearHold(ctx, &current, cause, worker)
			failedNow = failed.Phase == rollout.PhaseFailed
			return failed, err
		}
		last := persisted.UnclearCheckedAt
		if last.IsZero() {
			last = persisted.UnclearSince
		}
		if !recheck || e.now().Sub(last) < recheckInterval(persisted, limit) {
			return current, nil
		}
		verdict, cause, err := e.measureHold(ctx, &current)
		if err != nil {
			return current, err
		}
		switch verdict {
		case verifyv1.VerdictPass:
			return e.resumeClearedHold(ctx, current, persisted.UnclearSince, worker)
		case verifyv1.VerdictFail:
			failed, err := e.failUnclearHold(ctx, &current, cause, worker)
			failedNow = failed.Phase == rollout.PhaseFailed
			return failed, err
		}
		return e.markHoldChecked(ctx, current)
	})
	return r, failedNow, err
}

// recheckInterval is the step's own bake time, at least a minute and at most
// half the limit, so a hold is measured again before it can expire.
func recheckInterval(persisted stepperPersist, limit time.Duration) time.Duration {
	interval := time.Minute
	if idx := persisted.Snap.Context.Index; idx >= 0 && idx < len(persisted.Plan.Steps) {
		interval = max(persisted.Plan.Steps[idx].Pause, time.Minute)
	}
	return min(interval, limit/2)
}

// measureHold runs the step's checks again: the target's health, then the
// reviewed checks. It returns the failure to record when one fails.
func (e *Engine) measureHold(ctx context.Context, r *rollout.Rollout) (verifyv1.Verdict, error, error) {
	s, persisted, err := e.restoreControlStepper(*r)
	if err != nil {
		return "", nil, err
	}
	defer s.Stop()
	tgt, err := e.buildTarget(ctx, r.TargetRef, r.Desired)
	if err != nil {
		return "", nil, err
	}
	defer closeTarget(tgt)
	var healthErr error
	switch e.stepHealth(ctx, tgt, true, &healthErr)(s.Context().Index, s.Context().Weight) {
	case verifyv1.VerdictFail:
		if healthErr == nil {
			healthErr = errors.New("canary health failed while the canary was held")
		}
		return verifyv1.VerdictFail, healthErr, nil
	case verifyv1.VerdictInconclusive:
		return verifyv1.VerdictInconclusive, nil, nil
	}
	if len(r.Analysis) == 0 && len(r.SmokeTest) == 0 {
		return verifyv1.VerdictPass, nil, nil
	}
	gate, verdict, err := e.observeCanaryChecks(ctx, r, s, persisted.Plan, persisted.EnteredAt)
	if err != nil {
		return "", nil, err
	}
	return verdict, canaryFailure(gate), nil
}

// resumeClearedHold continues the same step with a fresh bake. The first
// UnclearSince stays until the step's checks pass at the end of that bake.
func (e *Engine) resumeClearedHold(ctx context.Context, r rollout.Rollout, since time.Time, worker rollout.Identity) (rollout.Rollout, error) {
	s, persisted, err := e.restoreControlStepper(r)
	if err != nil {
		return r, err
	}
	defer s.Stop()
	lc, err := rollout.ResumeLifecycle(r.Phase, rollout.LifeContext{PlanProduced: true})
	if err != nil {
		return r, err
	}
	s.Resume()
	if _, err := lc.Send(rollout.EventResume); err != nil {
		return r, err
	}
	reason := "the canary checks cleared; the step's bake starts again"
	return e.saveControlSince(withCommandReason(ctx, reason), &r, lc, s, persisted.Plan, e.now(), since, worker, event.DeploymentResumed, reason)
}

// failUnclearHold takes a held canary down the failure path.
func (e *Engine) failUnclearHold(ctx context.Context, r *rollout.Rollout, cause error, worker rollout.Identity) (rollout.Rollout, error) {
	lc, err := rollout.ResumeLifecycle(r.Phase, rollout.LifeContext{PlanProduced: true})
	if err != nil {
		return *r, err
	}
	if _, err := lc.Send(rollout.EventResume); err != nil {
		return *r, err
	}
	failed, err := e.failProgressive(ctx, lc, r, &config.Config{}, r.Desired, cause, worker)
	if failed == nil {
		return *r, err
	}
	return *failed, err
}

// markHoldChecked records an unclear re-check; the deadline does not move.
func (e *Engine) markHoldChecked(ctx context.Context, r rollout.Rollout) (rollout.Rollout, error) {
	var persisted stepperPersist
	if err := json.Unmarshal(r.StepperSnap, &persisted); err != nil {
		return r, err
	}
	persisted.UnclearCheckedAt = e.now()
	blob, err := json.Marshal(persisted)
	if err != nil {
		return r, err
	}
	r.StepperSnap = blob
	r.UpdatedAt = e.now()
	return r, e.store.SaveRollout(ctx, r)
}
