package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/notify"
	"go.klarlabs.de/rollops/internal/progressive"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/trafficrouting"
	"go.klarlabs.de/rollops/pkg/plugin"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
	"go.klarlabs.de/statekit"
)

// stepperPersist is the opaque JSON stored on Rollout.StepperSnap.
type stepperPersist struct {
	Plan      progressive.Plan                           `json:"plan"`
	Snap      statekit.Snapshot[progressive.StepContext] `json:"snap"`
	EnteredAt time.Time                                  `json:"entered_at"`
	// UnclearSince is set while the rollout is paused because its checks
	// were inconclusive. Past UnclearTimeout that pause counts as a failure
	// (ADR-0011 item 2). A person's pause leaves it zero and never expires.
	//
	// It is carried while the canary stays on the same step, also after a
	// passing re-check resumed it: a pass that does not survive the fresh
	// bake keeps the first deadline, so flapping cannot extend it.
	UnclearSince time.Time `json:"unclear_since,omitzero"`
	// UnclearCheckedAt is when the hold was last measured again.
	UnclearCheckedAt time.Time `json:"unclear_checked_at,omitzero"`
}

// carriedUnclear returns the unclear marks of the stored snapshot while the
// stepper is still on the step they belong to, and zero once it moved on.
func carriedUnclear(r *rollout.Rollout, s *progressive.Stepper) (since, checked time.Time) {
	var prior stepperPersist
	if len(r.StepperSnap) == 0 || json.Unmarshal(r.StepperSnap, &prior) != nil || prior.UnclearSince.IsZero() {
		return time.Time{}, time.Time{}
	}
	if prior.Snap.Context.Index != s.Context().Index {
		return time.Time{}, time.Time{}
	}
	return prior.UnclearSince, prior.UnclearCheckedAt
}

// persistStepper encodes the stepper state, carrying the unclear marks of
// the current step.
func persistStepper(r *rollout.Rollout, s *progressive.Stepper, plan progressive.Plan, enteredAt time.Time) ([]byte, error) {
	since, checked := carriedUnclear(r, s)
	return json.Marshal(stepperPersist{Plan: plan, Snap: s.Snapshot(), EnteredAt: enteredAt, UnclearSince: since, UnclearCheckedAt: checked})
}

// canaryFailure is the failure a failing check of the given gate records.
func canaryFailure(gate string) error {
	switch gate {
	case GateHTTP:
		return errCanaryHTTP
	case GateTCP:
		return errCanaryTCP
	case GateSmoke:
		return errCanaryCommand
	}
	return errCanaryAnalysis
}

// UnclearTimeout is how long a canary may hold its weight on inconclusive
// checks before that counts as a failure, unless its binding sets another
// limit (ADR-0011 item 2). There is no way to switch it off.
const UnclearTimeout = deployment.DefaultCanaryInconclusiveTimeout

// unclearLimit is the limit the canary was admitted with.
func unclearLimit(plan progressive.Plan) time.Duration {
	if plan.InconclusiveTimeout > 0 {
		return plan.InconclusiveTimeout
	}
	return UnclearTimeout
}

// Tick advances an in-flight canary one due step. The target lease is
// re-acquired for this call and released when it returns; occupancy between
// ticks is the deploying/paused phase. A pause that has not elapsed is a
// no-op (still deploying). Operator-paused rollouts are not advanced (C2).
func (e *Engine) Tick(ctx context.Context, rolloutID string, cfg *config.Config) (*rollout.Rollout, error) {
	if _, err := identity.ParsePlanID(rolloutID); err == nil {
		return nil, fmt.Errorf("%w: admitted canaries use stored deployment recovery", ErrDeploymentState)
	}
	r, err := e.store.LoadRollout(ctx, rolloutID)
	if err != nil {
		return nil, err
	}
	switch r.Phase {
	case rollout.PhaseDeploying:
		// continue
	case rollout.PhasePaused:
		return &r, nil
	default:
		return &r, nil
	}
	if cfg.Spec.Target.Ref != r.TargetRef {
		return &r, fmt.Errorf("engine: tick: config target %q does not match rollout %q", cfg.Spec.Target.Ref, r.TargetRef)
	}

	// The lease comes first, recovery included. A deploying rollout without a
	// snapshot is also what an Apply looks like while it is still waiting on
	// its first step; only a free lease (a crashed holder's expires on its
	// own) proves nothing is mid-flight.
	release, ok, err := e.acquireTarget(ctx, r.TargetRef)
	if err != nil {
		return &r, err
	}
	if !ok {
		return &r, ErrTargetBusy
	}
	defer release()
	if err := e.checkConfigTarget(ctx, r.TargetRef); err != nil {
		return &r, err
	}

	r, err = e.store.LoadRollout(ctx, rolloutID)
	if err != nil {
		return nil, err
	}
	if err := requireReviewedDelivery(r, cfg); err != nil {
		return &r, err
	}
	if usesMetricPlugin(cfg.Spec.Analysis) {
		return &r, errUnreviewedMetricPlugin
	}
	if err := checkUnreviewedMetricPlugin(r); err != nil {
		return &r, err
	}
	return e.tickLocked(ctx, r, cfg)
}

// tickLocked advances an existing lease holder's rollout. Stored deployments
// resume against the admitted target in the manifest snapshot.
func (e *Engine) tickLocked(ctx context.Context, r rollout.Rollout, cfg *config.Config) (*rollout.Rollout, error) {
	if r.Phase != rollout.PhaseDeploying {
		return &r, nil
	}
	if len(r.StepperSnap) == 0 {
		return e.recoverInterrupted(ctx, r, "the rollout was interrupted before it recorded progress")
	}

	var tgt *targetv1.Bound
	var err error
	if cfg == nil {
		tgt, err = e.buildTarget(ctx, r.TargetRef, r.Desired)
		cfg = &config.Config{}
	} else {
		tgt, err = e.build(ctx, cfg.Spec.Target)
	}
	if err != nil {
		return &r, err
	}
	defer closeTarget(tgt)

	var persisted stepperPersist
	// An unusable snapshot leaves progress as unknown as a missing one, and
	// erroring here kept the target busy on every tick.
	if err := json.Unmarshal(r.StepperSnap, &persisted); err != nil {
		return e.recoverInterrupted(ctx, r, "its stepper snapshot could not be decoded ("+err.Error()+")")
	}
	_, planIDErr := identity.ParsePlanID(r.ID)
	admitted := planIDErr == nil
	var healthErr error
	health := e.stepHealth(ctx, tgt, admitted, &healthErr)
	machine, err := progressive.BuildStepMachine(persisted.Plan, health)
	if err != nil {
		return e.recoverInterrupted(ctx, r, "its stepper plan could not be rebuilt ("+err.Error()+")")
	}
	persisted.Snap.PendingTimers = nil // re-arm After() on the FakeClock
	clk := statekit.NewFakeClock(e.now())
	s, err := progressive.RestoreStepper(machine, persisted.Snap, statekit.WithClock[progressive.StepContext](clk))
	if err != nil {
		return e.recoverInterrupted(ctx, r, "its stepper snapshot could not be restored ("+err.Error()+")")
	}

	lc, err := rollout.ResumeLifecycle(r.Phase, rollout.LifeContext{PlanProduced: true})
	if err != nil {
		s.Stop()
		return &r, err
	}

	if !s.Complete() && !s.Aborted() {
		idx := s.Context().Index
		if idx >= 0 && idx < len(persisted.Plan.Steps) {
			pause := persisted.Plan.Steps[idx].Pause
			baking := r.StepIndex == idx+1 && pause > 0 && e.now().Sub(persisted.EnteredAt) < pause
			if admitted || baking {
				switch health(idx, s.Context().Weight) {
				case verifyv1.VerdictFail:
					s.Stop()
					return e.failProgressive(ctx, lc, &r, cfg, r.Desired, healthErr, r.Initiator)
				case verifyv1.VerdictInconclusive:
					defer s.Stop()
					return e.holdForInconclusiveHealth(ctx, &r, lc, s, persisted.Plan, persisted.EnteredAt)
				}
			}
			if baking {
				s.Stop()
				return &r, nil
			}
		}
	}
	return e.driveStepper(ctx, lc, &r, cfg, persisted.Plan, s, clk, persisted.EnteredAt, &healthErr, r.Initiator)
}

// recoverInterrupted finishes a rollout that is deploying with no stepper
// snapshot. That combination means one thing: the process driving it died
// before it could record any progress — between saving the rollout and saving
// its first step.
//
// It used to be a hard error, which wedged the target permanently. Nothing
// clears a rollout the engine refuses to touch, and while it sits in
// `deploying` it is in flight, so every Apply is refused as ErrTargetBusy. The
// daemon hit this the first time it deployed itself: the apply it was running
// replaced its own pod mid-rollout.
//
// The rollout is handed to the post-deploy gate instead, because the gate
// answers exactly the open question — it looks at the live target rather than
// at what we recorded. Rollback is blocked on the way through: we do not know
// what reached the target, so the recorded prior state is not a verified
// baseline, and restoring one of those over a healthy service is the 2026-09-19
// incident. If the gate then fails, the rollout stays in `verifying`, which is
// not in flight: the next reconcile applies desired if it differs from live,
// and otherwise runs the gate again (reconcile.stuckVerifying).
//
// The caller MUST hold the target lease. why says how progress was lost: no
// snapshot, or one that could not be decoded or restored.
func (e *Engine) recoverInterrupted(ctx context.Context, r rollout.Rollout, why string) (*rollout.Rollout, error) {
	if _, err := identity.ParsePlanID(r.ID); err == nil {
		if err := e.pinUnrecordedStart(ctx, &r); err != nil {
			return &r, err
		}
		r.Phase = rollout.PhaseFailed
		r.StepperSnap = nil
		r.UpdatedAt = e.now()
		r.Note = "deployment execution was interrupted; target state is unknown"
		return &r, e.saveTransition(ctx, r, r.Initiator, event.DeploymentFailed)
	}
	r.Phase = rollout.PhaseVerifying
	if r.RollbackBlocked == "" {
		r.RollbackBlocked = why + ": what reached the target is unknown, so the recorded prior state is not a verified baseline"
	}
	r.UpdatedAt = e.now()
	if err := e.saveTransition(ctx, r, r.Initiator, event.DeploymentVerificationStarted); err != nil {
		return &r, fmt.Errorf("engine: tick: recover interrupted rollout %s: %w", r.ID, err)
	}
	e.record(audit.Entry{
		Action:    audit.ActionApply,
		RolloutID: r.ID,
		TargetRef: r.TargetRef,
		Actor:     r.Initiator,
		Detail:    "interrupted rollout (" + why + ") handed to the post-deploy gate; rollback blocked",
	})
	return &r, nil
}

// InFlight returns the newest deploying, held, or restoring rollout for targetRef.
func (e *Engine) InFlight(ctx context.Context, targetRef string) (rollout.Rollout, bool, error) {
	rs, err := e.store.ListRollouts(ctx, 0)
	if err != nil {
		return rollout.Rollout{}, false, err
	}
	for _, r := range rs {
		if r.TargetRef == targetRef && (r.Phase == rollout.PhaseDeploying || r.Phase == rollout.PhasePaused || r.Phase == rollout.PhaseRollingBack) {
			return r, true, nil
		}
	}
	return rollout.Rollout{}, false, nil
}

func checkCanaryHealthCapability(cfg *config.Config, tgt *targetv1.Bound) error {
	if cfg.Spec.Strategy.Type == "canary" && !tgt.Can(targetv1.CapabilityHealthObservation) {
		return fmt.Errorf("%w: canary requires target health observations", ErrUnsupported)
	}
	return nil
}

var (
	errTargetUnhealthy = errors.New("target is unhealthy")
	errCanaryAnalysis  = errors.New("canary metrics exceeded the reviewed failure limit")
	errCanaryTCP       = errors.New("canary TCP probe connection was refused")
	errCanaryHTTP      = errors.New("canary HTTP probe returned an unexpected status")
	errCanaryCommand   = errors.New("canary smoke command returned an unexpected exit code")
	errCanaryUnclear   = errors.New("canary checks stayed inconclusive past the time limit")
)

func (e *Engine) stepHealth(ctx context.Context, tgt *targetv1.Bound, admitted bool, healthErr *error) progressive.StepHealth {
	return func(stepIndex, weight int) verifyv1.Verdict {
		hs, err := e.healthWithRetry(ctx, tgt)
		if err != nil {
			if admitted {
				return verifyv1.VerdictInconclusive
			}
			*healthErr = err
			return verifyv1.VerdictFail
		}
		switch hs.State {
		case targetv1.HealthHealthy, targetv1.HealthDegraded:
			return verifyv1.VerdictPass
		case targetv1.HealthUnhealthy:
			*healthErr = errTargetUnhealthy
			if !admitted {
				*healthErr = fmt.Errorf("unhealthy: %s", hs.Reason)
			}
			return verifyv1.VerdictFail
		default:
			if admitted {
				return verifyv1.VerdictInconclusive
			}
			return verifyv1.VerdictPass
		}
	}
}

// deployOnce applies one step of a progressive rollout. Every step of one
// rollout shares a key, because they are one intent converging rather than
// several: a step that repeats after a lost response must not land as a second
// deploy.
func (e *Engine) deployOnce(ctx context.Context, cfg *config.Config, tgt *targetv1.Bound, rolloutID string, m rollout.Manifest) error {
	if mig := cfg.Spec.DatabaseMigrate(); mig != nil && cfg.Spec.DatabaseMigrateWhen() == config.MigratePreDeploy {
		if err := e.runDatabaseCommand(ctx, mig); err != nil {
			return fmt.Errorf("database migrate: %w", err)
		}
	}
	_, err := tgt.Apply(WithRoot(ctx, m.Root), applyOf(rolloutID, m))
	return err
}

func (e *Engine) startStepper(ctx context.Context, lc *rollout.Lifecycle, r *rollout.Rollout, cfg *config.Config, tgt *targetv1.Bound, actor rollout.Identity) (*rollout.Rollout, error) {
	plan := progressive.PlanFor(cfg.Spec.Strategy)
	_, planIDErr := identity.ParsePlanID(r.ID)
	var healthErr error
	health := e.stepHealth(ctx, tgt, planIDErr == nil, &healthErr)
	machine, err := progressive.BuildStepMachine(plan, health)
	if err != nil {
		return e.failProgressive(ctx, lc, r, cfg, r.Desired, err, actor)
	}
	clk := statekit.NewFakeClock(e.now())
	s := progressive.NewStepper(machine, statekit.WithClock[progressive.StepContext](clk))
	return e.driveStepper(ctx, lc, r, cfg, plan, s, clk, e.now(), &healthErr, actor)
}

func (e *Engine) driveStepper(ctx context.Context, lc *rollout.Lifecycle, r *rollout.Rollout, cfg *config.Config, plan progressive.Plan, s *progressive.Stepper, clk *statekit.FakeClock, enteredAt time.Time, healthErr *error, actor rollout.Identity) (*rollout.Rollout, error) {
	defer s.Stop()

	flag, err := loadReviewedFlag(*r)
	if err != nil {
		return r, err
	}
	flagAtStep := flag != nil && flag.Review.Control.At != deployment.FlagAtPromote
	gateway, err := loadReviewedGateway(*r)
	if err != nil {
		return r, err
	}
	gatewayAtStep := gateway != nil && r.Strategy != rollout.StrategyBlueGreen
	controlStep := flagAtStep || gatewayAtStep

	recordStep := func() error {
		cur := s.Context()
		i, total, w := cur.Index+1, len(plan.Steps), cur.Weight
		if r.StepIndex == i && r.StepWeight == w {
			return nil // already persisted this step (Tick restore)
		}
		if controlStep {
			if err := e.checkpointControlledStep(ctx, r, s, plan, enteredAt); err != nil {
				return err
			}
			stage := fmt.Sprintf("step:%d", i)
			if gatewayAtStep {
				weights := make([]trafficrouting.GatewayWeights, len(gateway.Current.Weights))
				for n := range weights {
					weights[n] = trafficrouting.GatewayWeights{Stable: 100 - w, Canary: w}
				}
				if err := e.setReviewedGateway(ctx, r, gateway, stage, weights, audit.ActionApply, actor); err != nil {
					return err
				}
			}
			if flagAtStep {
				if err := e.setReviewedFlag(ctx, r, flag, stage, plugin.FlagValue{Percentage: w}, audit.ActionApply, actor); err != nil {
					return err
				}
			}
			enteredAt = e.now()
			r.StepIndex, r.StepTotal, r.StepWeight = i, total, w
			return e.checkpointControlledStep(ctx, r, s, plan, enteredAt)
		}
		r.StepIndex, r.StepTotal, r.StepWeight = i, total, w
		r.Note = fmt.Sprintf("%s step %d/%d (%d%%) passed health gate", plan.Strategy, i, total, w)
		r.UpdatedAt = e.now()
		_ = e.store.SaveRollout(ctx, *r)
		r.Note = ""
		return nil
	}

	if s.Aborted() {
		err := *healthErr
		if err == nil {
			err = fmt.Errorf("progressive: %s aborted", plan.Strategy)
		}
		return e.failProgressive(ctx, lc, r, cfg, r.Desired, err, actor)
	}
	if s.Context().Inconclusive {
		return e.holdForInconclusiveHealth(ctx, r, lc, s, plan, enteredAt)
	}
	failStep := func(err error) (*rollout.Rollout, error) {
		if controlStep {
			return r, err
		}
		return e.failProgressive(ctx, lc, r, cfg, r.Desired, err, actor)
	}
	if err := recordStep(); err != nil {
		return failStep(err)
	}

	_, planIDErr := identity.ParsePlanID(r.ID)
	checkCanary := planIDErr == nil && r.Strategy == rollout.StrategyCanary && (len(r.Analysis) > 0 || len(r.SmokeTest) > 0)
	for !s.Complete() && !s.Aborted() {
		idx := s.Context().Index
		if idx < 0 || idx >= len(plan.Steps) {
			break
		}
		pause := plan.Steps[idx].Pause
		if pause > 0 && e.now().Sub(enteredAt) < pause {
			break
		}
		if flagAtStep {
			if err := e.checkReviewedFlag(ctx, *r, flag); err != nil {
				return r, err
			}
		}
		if gateway != nil {
			if err := e.checkReviewedGateway(ctx, gateway); err != nil {
				return r, err
			}
		}
		// The declared checks run at the end of every step's bake, and only a
		// pass raises the weight (#399, ADR-0011 item 1.4). They ran at the
		// last step only, so a version whose figures failed took every
		// earlier step's weight first.
		if checkCanary {
			gate, verdict, err := e.observeCanaryChecks(ctx, r, s, plan, enteredAt)
			if err != nil {
				return r, err
			}
			switch verdict {
			case verifyv1.VerdictPass:
			case verifyv1.VerdictFail:
				return e.failProgressive(ctx, lc, r, cfg, r.Desired, canaryFailure(gate), actor)
			default:
				reason := "canary metrics are inconclusive"
				switch gate {
				case GateHTTP:
					reason = "canary HTTP probe is inconclusive"
				case GateTCP:
					reason = "canary TCP probe is inconclusive"
				case GateSmoke:
					reason = "canary smoke command is inconclusive"
				}
				worker := rollout.Identity{Kind: "system", Name: "rollops"}
				paused, err := e.saveProgressivePause(withCommandReason(ctx, reason), r, lc, s, plan, enteredAt, worker, reason, true)
				return &paused, err
			}
		}
		if pause == 0 {
			s.Next()
		} else {
			clk.Advance(pause)
		}
		// A step entered with a failing health gate records Failed, and its
		// eventless "failed -> aborted" transition does not fire when the step
		// was entered from a restored timer. Its "ok"-guarded timer then never
		// fires either, so the canary sat in deploying forever. Failed on the
		// current step is the abort it was meant to be.
		if s.Aborted() || s.Context().Failed {
			err := *healthErr
			if err == nil {
				err = fmt.Errorf("progressive: %s step %d/%d health gate failed", plan.Strategy, idx+1, len(plan.Steps))
			}
			return e.failProgressive(ctx, lc, r, cfg, r.Desired, err, actor)
		}
		if s.Context().Inconclusive {
			return e.holdForInconclusiveHealth(ctx, r, lc, s, plan, e.now())
		}
		if s.Complete() || s.Context().Index != idx {
			enteredAt = e.now()
			if !s.Complete() {
				if err := recordStep(); err != nil {
					return failStep(err)
				}
			}
			continue
		}
		break
	}

	if s.Aborted() {
		err := *healthErr
		if err == nil {
			err = fmt.Errorf("progressive: %s aborted", plan.Strategy)
		}
		return e.failProgressive(ctx, lc, r, cfg, r.Desired, err, actor)
	}

	blob, err := persistStepper(r, s, plan, enteredAt)
	if err != nil {
		return nil, fmt.Errorf("engine: stepper snapshot: %w", err)
	}
	r.StepperSnap = blob
	r.UpdatedAt = e.now()

	if s.Complete() {
		if _, err := lc.Send(rollout.EventDeployed); err != nil {
			return nil, err
		}
		r.Phase = lc.Phase()
		if err := e.saveTransition(ctx, *r, actor, event.DeploymentVerificationStarted); err != nil {
			return nil, err
		}
		e.record(audit.Entry{Action: audit.ActionApply, RolloutID: r.ID, TargetRef: r.TargetRef, Phase: string(r.Phase), Actor: actor, Detail: "deployed (" + plan.Strategy + ")"})
		return r, nil
	}

	r.Phase = lc.Phase()
	if err := e.store.SaveRollout(ctx, *r); err != nil {
		return nil, err
	}
	return r, nil
}

// checkpointControlledStep ties a delivery control request to the exact stepper state, even
// when the process loses the first write response before a bake has begun.
func (e *Engine) checkpointControlledStep(ctx context.Context, r *rollout.Rollout, s *progressive.Stepper, plan progressive.Plan, enteredAt time.Time) error {
	checkpoint, err := persistStepper(r, s, plan, enteredAt)
	if err != nil {
		return err
	}
	r.StepperSnap = checkpoint
	r.UpdatedAt = e.now()
	return e.store.SaveRollout(ctx, *r)
}

// observeCanaryChecks checkpoints the due bake before contacting a provider so
// recovery can retry an interrupted observation without applying again.
func (e *Engine) observeCanaryChecks(ctx context.Context, r *rollout.Rollout, s *progressive.Stepper, plan progressive.Plan, enteredAt time.Time) (string, verifyv1.Verdict, error) {
	checkpoint, err := persistStepper(r, s, plan, enteredAt)
	if err != nil {
		return "", "", err
	}
	if !bytes.Equal(checkpoint, r.StepperSnap) {
		r.StepperSnap = checkpoint
		r.UpdatedAt = e.now()
		if err := e.store.SaveRollout(ctx, *r); err != nil {
			return "", "", err
		}
	}
	req := verifyv1.VerificationRequest{DeploymentID: r.ID, TargetRef: r.TargetRef}
	smoke, err := e.smokeChecks(*r)
	if err != nil {
		return GateSmoke, verifyv1.VerdictError, nil
	}
	for _, check := range smoke {
		if check.run == nil {
			continue
		}
		if err := e.renewTargetLease(ctx, r.TargetRef); err != nil {
			return check.name, "", err
		}
		result := executeCheck(ctx, req, check)
		if result.Verdict != verifyv1.VerdictPass {
			return check.name, result.Verdict, ctx.Err()
		}
	}
	metrics, err := e.analysisCheck(*r, true)
	if err != nil {
		return GateAnalysis, verifyv1.VerdictError, nil
	}
	if metrics.run != nil {
		if err := e.renewTargetLease(ctx, r.TargetRef); err != nil {
			return GateAnalysis, "", err
		}
		result := executeCheck(ctx, req, metrics)
		return GateAnalysis, result.Verdict, ctx.Err()
	}
	return "", verifyv1.VerdictPass, ctx.Err()
}

// failProgressive is the deploy-step failure path: auto-rollback to a prior
// good manifest when configured, otherwise mark rolled-back. The caller MUST
// already hold the target lock (Apply and Tick both do).
func (e *Engine) failProgressive(ctx context.Context, lc *rollout.Lifecycle, r *rollout.Rollout, cfg *config.Config, m rollout.Manifest, runErr error, actor rollout.Identity) (*rollout.Rollout, error) {
	if cfg.Spec.Rollback.Auto && r.RollbackBlocked != "" {
		runErr = fmt.Errorf("%w; auto-rollback was not attempted: %s", runErr, r.RollbackBlocked)
	} else if cfg.Spec.Rollback.Auto {
		if prior, ok := e.priorManifest(ctx, r.TargetRef, m.Checksum); ok {
			prior.Root = m.Root
			rb, rbErr := e.applyRollback(ctx, r, prior, "auto-rollback on deploy failure: "+runErr.Error(), cfg.Spec.DatabaseRollbackHook(), true, actor)
			if rbErr == nil {
				e.record(audit.Entry{Action: audit.ActionRollback, RolloutID: rb.ID, TargetRef: r.TargetRef, Phase: string(rb.Phase), Actor: actor, Detail: "auto-rollback: " + runErr.Error()})
				e.notifyDeployment(ctx, notify.RolledBack, rb, runErr.Error())
				return &rb, fmt.Errorf("engine: apply: %w (auto-rolled back to prior manifest)", runErr)
			}
			if r.Phase == rollout.PhaseRolledBack {
				return r, errors.Join(fmt.Errorf("engine: apply: %w", runErr), rbErr)
			}
		}
	}
	_, _ = lc.Send(rollout.EventError)
	r.Phase = lc.Phase()
	if _, err := identity.ParsePlanID(r.ID); err == nil {
		r.Phase = rollout.PhaseFailed
		if r.Strategy == rollout.StrategyCanary {
			switch {
			case errors.Is(runErr, errTargetUnhealthy):
				ctx = context.WithValue(ctx, deploymentFailureCauseKey{}, event.FailureCauseCanaryHealth)
			case errors.Is(runErr, errCanaryAnalysis):
				ctx = context.WithValue(ctx, deploymentFailureCauseKey{}, event.FailureCauseCanaryAnalysis)
			case errors.Is(runErr, errCanaryHTTP):
				ctx = context.WithValue(ctx, deploymentFailureCauseKey{}, event.FailureCauseCanaryHTTP)
			case errors.Is(runErr, errCanaryTCP):
				ctx = context.WithValue(ctx, deploymentFailureCauseKey{}, event.FailureCauseCanaryTCP)
			case errors.Is(runErr, errCanaryCommand):
				ctx = context.WithValue(ctx, deploymentFailureCauseKey{}, event.FailureCauseCanaryCommand)
			case errors.Is(runErr, errCanaryUnclear):
				ctx = context.WithValue(ctx, deploymentFailureCauseKey{}, event.FailureCauseCanaryUnclear)
			}
		} else if errors.Is(runErr, errTargetUnhealthy) {
			switch r.Strategy {
			case rollout.StrategyRolling, rollout.StrategyDirect, rollout.StrategyBlueGreen:
				ctx = context.WithValue(ctx, deploymentFailureCauseKey{}, candidateFailureCause(r.Strategy))
			}
		}
	}
	r.UpdatedAt = e.now()
	// The rollout row and its history are the durable record; the audit line
	// below only reaches the container log, which rotates within hours.
	r.Note = appendNote(r.Note, "deploy failed: "+runErr.Error())
	saveErr := e.saveTransition(ctx, *r, actor, event.DeploymentFailed)
	e.record(audit.Entry{Action: audit.ActionRollback, RolloutID: r.ID, TargetRef: r.TargetRef, Phase: string(r.Phase), Actor: actor, Detail: runErr.Error()})
	e.notifyDeployment(ctx, notify.Failed, *r, runErr.Error())
	return r, errors.Join(fmt.Errorf("engine: apply: %w", runErr), saveErr)
}

// Pause holds an in-flight canary at its current step. Tick is a no-op until
// Resume. Authorized as apply on the surfaces; this method is the engine core.
func (e *Engine) Pause(ctx context.Context, rolloutID string, by rollout.Identity) (rollout.Rollout, error) {
	if _, err := identity.ParsePlanID(rolloutID); err == nil {
		return rollout.Rollout{}, fmt.Errorf("%w: use the deployment pause command", ErrDeploymentState)
	}
	r, release, err := e.holdTarget(ctx, rolloutID)
	if err != nil {
		return r, err
	}
	defer release()
	return e.pauseCanary(ctx, r, by)
}

func (e *Engine) pauseCanary(ctx context.Context, r rollout.Rollout, by rollout.Identity) (rollout.Rollout, error) {
	if r.Phase != rollout.PhaseDeploying {
		return r, fmt.Errorf("engine: pause: rollout %s is %s, want deploying", r.ID, r.Phase)
	}
	s, persisted, err := e.restoreControlStepper(r)
	if err != nil {
		return r, err
	}
	defer s.Stop()
	lc, err := rollout.ResumeLifecycle(r.Phase, rollout.LifeContext{PlanProduced: true})
	if err != nil {
		return r, err
	}
	return e.saveProgressivePause(ctx, &r, lc, s, persisted.Plan, persisted.EnteredAt, by, "paused", false)
}

func (e *Engine) holdForInconclusiveHealth(ctx context.Context, r *rollout.Rollout, lc *rollout.Lifecycle, s *progressive.Stepper, plan progressive.Plan, enteredAt time.Time) (*rollout.Rollout, error) {
	if err := ctx.Err(); err != nil {
		return r, err
	}
	reason := string(r.Strategy) + " health is inconclusive"
	cur := s.Context()
	r.StepIndex, r.StepTotal, r.StepWeight = cur.Index+1, len(plan.Steps), cur.Weight
	actor := rollout.Identity{Kind: "system", Name: "rollops"}
	paused, err := e.saveProgressivePause(withCommandReason(ctx, reason), r, lc, s, plan, enteredAt, actor, reason, true)
	return &paused, err
}

// saveProgressivePause holds the canary at its weight. unclear marks a pause
// for inconclusive checks, which expires after the canary's limit. Only an
// admitted (v1) deployment pauses on inconclusive evidence (stepHealth).
func (e *Engine) saveProgressivePause(ctx context.Context, r *rollout.Rollout, lc *rollout.Lifecycle, s *progressive.Stepper, plan progressive.Plan, enteredAt time.Time, actor rollout.Identity, reason string, unclear bool) (rollout.Rollout, error) {
	s.Pause()
	if _, err := lc.Send(rollout.EventPause); err != nil {
		return *r, err
	}
	var since time.Time
	note := reason
	if unclear {
		if since, _ = carriedUnclear(r, s); since.IsZero() {
			since = e.now()
		}
		note = fmt.Sprintf("%s; counts as failed at %s unless the checks clear or it is resumed",
			reason, since.Add(unclearLimit(plan)).UTC().Format(time.RFC3339))
	}
	return e.saveControlSince(ctx, r, lc, s, plan, enteredAt, since, actor, event.DeploymentPaused, note)
}

// Resume continues an operator-paused canary. The current-step bake restarts
// from now so a hold does not silently consume the pause duration.
func (e *Engine) Resume(ctx context.Context, rolloutID string, by rollout.Identity) (rollout.Rollout, error) {
	if _, err := identity.ParsePlanID(rolloutID); err == nil {
		return rollout.Rollout{}, fmt.Errorf("%w: use the deployment resume command", ErrDeploymentState)
	}
	r, release, err := e.holdTarget(ctx, rolloutID)
	if err != nil {
		return r, err
	}
	defer release()
	if err := requireReviewedDelivery(r, nil); err != nil {
		return r, err
	}
	if err := checkUnreviewedMetricPlugin(r); err != nil {
		return r, err
	}
	return e.resumeProgressive(ctx, r, by)
}

func (e *Engine) resumeProgressive(ctx context.Context, r rollout.Rollout, by rollout.Identity) (rollout.Rollout, error) {
	if r.Phase != rollout.PhasePaused {
		return r, fmt.Errorf("engine: resume: rollout %s is %s, want paused", r.ID, r.Phase)
	}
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
	return e.saveControl(ctx, &r, lc, s, persisted.Plan, e.now(), by, event.DeploymentResumed, "resumed")
}

// Abort stops an in-flight canary and rolls it back. A prior distinct manifest
// is re-applied when one exists; otherwise the rollout is marked rolled-back
// without a second apply. Not valid from verifying/promoted — those use
// Rollback / RollbackLast.
func (e *Engine) Abort(ctx context.Context, rolloutID string, by rollout.Identity) (rollout.Rollout, error) {
	if _, err := identity.ParsePlanID(rolloutID); err == nil {
		return rollout.Rollout{}, fmt.Errorf("%w: use the deployment cancel command", ErrDeploymentState)
	}
	r, release, err := e.holdConfigTarget(ctx, rolloutID)
	if err != nil {
		return r, err
	}
	defer release()
	switch r.Phase {
	case rollout.PhaseDeploying, rollout.PhasePaused:
	default:
		return r, fmt.Errorf("engine: abort: rollout %s is %s, not an in-flight canary", r.ID, r.Phase)
	}
	if len(r.StepperSnap) > 0 {
		s, _, rerr := e.restoreControlStepper(r)
		if rerr == nil {
			s.Abort()
			s.Stop()
		}
	}
	r.StepperSnap = nil
	// When the recorded prior was not live as this rollout started, re-applying
	// it is not an abort but a deploy of something that was not running. Halt
	// the canary and leave the target as it is; the note says why.
	if r.RollbackBlocked != "" {
		lc, err := rollout.ResumeLifecycle(r.Phase, rollout.LifeContext{PlanProduced: true})
		if err != nil {
			return r, err
		}
		if _, err := lc.Send(rollout.EventRollback); err != nil {
			return r, err
		}
		r.Phase = lc.Phase()
		r.Note = appendNote("aborted by operator; nothing re-applied because "+r.RollbackBlocked, configDeliveryRecovery(r))
		r.UpdatedAt = e.now()
		if err := e.saveTransition(ctx, r, by, event.DeploymentCancelled); err != nil {
			return r, err
		}
		e.record(audit.Entry{Action: audit.ActionRollback, RolloutID: r.ID, TargetRef: r.TargetRef, Phase: string(r.Phase), Actor: by, Detail: r.Note})
		e.notifyDeployment(ctx, notify.RolledBack, r, r.Note)
		return r, nil
	}
	if prior, ok := e.priorManifest(ctx, r.TargetRef, r.Desired.Checksum); ok {
		prior.Root = r.Desired.Root
		rb, rbErr := e.applyRollback(ctx, &r, prior, "aborted by operator", nil, true, by)
		if rbErr != nil {
			return rb, rbErr
		}
		e.record(audit.Entry{Action: audit.ActionRollback, RolloutID: rb.ID, TargetRef: rb.TargetRef, Phase: string(rb.Phase), Actor: by, Detail: "aborted"})
		e.notifyDeployment(ctx, notify.RolledBack, rb, "aborted by operator")
		return rb, nil
	}
	lc, err := rollout.ResumeLifecycle(r.Phase, rollout.LifeContext{PlanProduced: true})
	if err != nil {
		return r, err
	}
	if _, err := lc.Send(rollout.EventRollback); err != nil {
		return r, err
	}
	r.Phase = lc.Phase()
	r.Note = appendNote("aborted by operator", configDeliveryRecovery(r))
	r.UpdatedAt = e.now()
	if err := e.saveTransition(ctx, r, by, event.DeploymentCancelled); err != nil {
		return r, err
	}
	e.record(audit.Entry{Action: audit.ActionRollback, RolloutID: r.ID, TargetRef: r.TargetRef, Phase: string(r.Phase), Actor: by, Detail: "aborted"})
	e.notifyDeployment(ctx, notify.RolledBack, r, "aborted by operator")
	return r, nil
}

func (e *Engine) holdTarget(ctx context.Context, rolloutID string) (rollout.Rollout, func(), error) {
	r, err := e.store.LoadRollout(ctx, rolloutID)
	if err != nil {
		return r, nil, err
	}
	release, ok, err := e.acquireTarget(ctx, r.TargetRef)
	if err != nil {
		return r, nil, err
	}
	if !ok {
		return r, nil, ErrTargetBusy
	}
	return r, release, nil
}

// restoreControlStepper rebuilds the canary machine with a nil health gate so
// operator pause/resume/abort cannot be diverted by a health check.
func (e *Engine) restoreControlStepper(r rollout.Rollout) (*progressive.Stepper, stepperPersist, error) {
	if len(r.StepperSnap) == 0 {
		return nil, stepperPersist{}, fmt.Errorf("engine: rollout %s has no stepper snapshot", r.ID)
	}
	var persisted stepperPersist
	if err := json.Unmarshal(r.StepperSnap, &persisted); err != nil {
		return nil, persisted, fmt.Errorf("engine: stepper snapshot: %w", err)
	}
	machine, err := progressive.BuildStepMachine(persisted.Plan, nil)
	if err != nil {
		return nil, persisted, err
	}
	persisted.Snap.PendingTimers = nil
	clk := statekit.NewFakeClock(e.now())
	s, err := progressive.RestoreStepper(machine, persisted.Snap, statekit.WithClock[progressive.StepContext](clk))
	if err != nil {
		return nil, persisted, fmt.Errorf("engine: restore stepper: %w", err)
	}
	return s, persisted, nil
}

func (e *Engine) saveControl(ctx context.Context, r *rollout.Rollout, lc *rollout.Lifecycle, s *progressive.Stepper, plan progressive.Plan, enteredAt time.Time, by rollout.Identity, kind event.Type, detail string) (rollout.Rollout, error) {
	return e.saveControlSince(ctx, r, lc, s, plan, enteredAt, time.Time{}, by, kind, detail)
}

func (e *Engine) saveControlSince(ctx context.Context, r *rollout.Rollout, lc *rollout.Lifecycle, s *progressive.Stepper, plan progressive.Plan, enteredAt, unclearSince time.Time, by rollout.Identity, kind event.Type, detail string) (rollout.Rollout, error) {
	blob, err := json.Marshal(stepperPersist{Plan: plan, Snap: s.Snapshot(), EnteredAt: enteredAt, UnclearSince: unclearSince})
	if err != nil {
		return *r, fmt.Errorf("engine: stepper snapshot: %w", err)
	}
	r.StepperSnap = blob
	r.Phase = lc.Phase()
	r.Note = detail
	r.UpdatedAt = e.now()
	if err := e.saveTransition(ctx, *r, by, kind); err != nil {
		return *r, err
	}
	e.record(audit.Entry{Action: audit.ActionApply, RolloutID: r.ID, TargetRef: r.TargetRef, Phase: string(r.Phase), Actor: by, Detail: detail})
	return *r, nil
}

// CanaryHold says why a paused canary holds its weight and until when.
type CanaryHold struct {
	// Unclear is true when the checks were inconclusive, false for a
	// person's pause.
	Unclear bool
	// FailsAt is when an unclear hold counts as a failed check; zero when
	// there is no time limit.
	FailsAt time.Time
	Summary string
}

// CanaryHoldOf reads the hold of a paused canary from its stored state. It
// changes nothing. A pause stored before v1.5.0 has no start, so it has no
// time limit; it is recognised by the reason it was paused with.
func CanaryHoldOf(r rollout.Rollout) (CanaryHold, bool) {
	if r.Phase != rollout.PhasePaused || r.Strategy != rollout.StrategyCanary || len(r.StepperSnap) == 0 {
		return CanaryHold{}, false
	}
	var persisted stepperPersist
	if err := json.Unmarshal(r.StepperSnap, &persisted); err != nil {
		return CanaryHold{}, false
	}
	if !persisted.UnclearSince.IsZero() {
		failsAt := persisted.UnclearSince.Add(unclearLimit(persisted.Plan))
		return CanaryHold{Unclear: true, FailsAt: failsAt,
			Summary: "checks inconclusive; fails at " + failsAt.UTC().Format(time.RFC3339) + " unless they clear or it is resumed"}, true
	}
	if strings.HasSuffix(r.Note, " is inconclusive") || strings.HasSuffix(r.Note, " are inconclusive") {
		return CanaryHold{Unclear: true, Summary: "paused before 1.5, no time limit"}, true
	}
	return CanaryHold{Summary: "paused by a person; no time limit"}, true
}
