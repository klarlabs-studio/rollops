package engine

import (
	"context"

	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

// observeAndRestoreCandidate runs under the target lease for the current
// deployment and its validated rollback baseline.
func (e *Engine) observeAndRestoreCandidate(ctx context.Context, id identity.PlanID, r, prior rollout.Rollout,
	checksum string, actor rollout.Identity, authorize func(rollout.Rollout) error) (rollout.Rollout, error) {
	if r.Phase != rollout.PhaseVerifying && r.Phase != rollout.PhaseFailed {
		return r, nil
	}
	if err := authorize(r); err != nil {
		return r, err
	}
	if r.Strategy == rollout.StrategyBlueGreen {
		if err := e.checkUnexposedCandidate(ctx, r); err != nil {
			return r, err
		}
	}
	last, err := e.latestDeploymentEvent(ctx, id)
	if err != nil {
		return r, err
	}
	switch r.Phase {
	case rollout.PhaseVerifying:
		if last.Type == event.DeploymentVerificationDone {
			return r, nil
		}
		checked, err := e.checkCandidateForRestore(ctx, r, actor)
		if err != nil || checked.Phase != rollout.PhaseFailed {
			return checked, err
		}
		r = checked
	case rollout.PhaseFailed:
		if last.Type != event.DeploymentFailed || last.Metadata[event.FailureCauseKey] != candidateFailureCause(r.Strategy) {
			return r, nil
		}
	}
	if err := authorize(r); err != nil {
		return r, err
	}
	if err := e.checkRolloutGovernance(ctx, audit.ActionRollback, r, actor); err != nil {
		return r, err
	}
	current, err := e.candidatePayloadMatches(ctx, r, prior.Desired.Checksum)
	if err != nil || !current {
		return r, err
	}
	return e.restoreReviewed(withCommandReason(ctx, "automatic rollback after "+candidateVerificationLabel(r.Strategy)+" verification failed"), r, checksum, prior.Desired, actor, true)
}

func (e *Engine) checkCandidateForRestore(ctx context.Context, r rollout.Rollout, actor rollout.Identity) (rollout.Rollout, error) {
	current, err := e.candidatePayloadMatches(ctx, r, "")
	if err != nil || !current {
		return r, err
	}
	result, err := e.verifyRollout(ctx, r)
	if err != nil {
		return r, err
	}
	switch result.verdict {
	case verifyv1.VerdictPass:
		r.UpdatedAt = e.now()
		ctx := withCommandReason(ctx, candidateVerificationLabel(r.Strategy)+" deployment passed automatic verification")
		return r, e.saveTransition(ctx, r, actor, event.DeploymentVerificationDone)
	case verifyv1.VerdictFail:
		lc, err := rollout.ResumeLifecycle(r.Phase, rollout.LifeContext{PlanProduced: true})
		if err != nil {
			return r, err
		}
		phase, err := lc.Send(rollout.EventVerifyFailed)
		if err != nil {
			return r, err
		}
		r.Phase, r.UpdatedAt = phase, e.now()
		r.Note = candidateVerificationLabel(r.Strategy) + " deployment failed verification"
		ctx = context.WithValue(ctx, deploymentFailureCauseKey{}, candidateFailureCause(r.Strategy))
		return r, e.saveTransition(ctx, r, actor, event.DeploymentFailed)
	default:
		return r, nil
	}
}

func candidateFailureCause(strategy rollout.Strategy) string {
	if strategy == rollout.StrategyBlueGreen {
		return event.FailureCauseBlueGreenVerification
	}
	return event.FailureCauseRollingVerification
}

func candidateVerificationLabel(strategy rollout.Strategy) string {
	if strategy == rollout.StrategyBlueGreen {
		return string(strategy)
	}
	return string(rollout.StrategyRolling)
}

func (e *Engine) checkUnexposedCandidate(ctx context.Context, r rollout.Rollout) error {
	gateway, err := loadReviewedGateway(r)
	if err != nil {
		return err
	}
	if gateway == nil || gateway.Pending != nil || gateway.LastKey != "" || !gateway.Current.Matches(gateway.Review.Baseline) {
		return ErrDeploymentState
	}
	if err := e.checkReviewedGateway(ctx, gateway); err != nil {
		return err
	}
	flag, err := loadReviewedFlag(r)
	if err != nil || flag == nil {
		return err
	}
	if flag.Pending != nil || flag.LastKey != "" {
		return ErrDeploymentState
	}
	return e.checkReviewedFlag(ctx, r, flag)
}

// candidatePayloadMatches avoids treating changes made outside Rollops as a
// verification failure. A restored baseline is verified by restoreReviewed.
func (e *Engine) candidatePayloadMatches(ctx context.Context, r rollout.Rollout, baseline string) (bool, error) {
	tgt, err := e.buildTarget(ctx, r.TargetRef, r.Desired)
	if err != nil {
		return false, err
	}
	defer closeTarget(tgt)
	observed, err := tgt.Inspect(ctx, targetv1.InspectRequest{FingerprintOnly: true})
	if err != nil {
		return false, err
	}
	if baseline != "" && observed.Fingerprint == baseline {
		return true, nil
	}
	if observed.Fingerprint != r.Desired.Checksum {
		return false, nil
	}
	drifted, err := compareReleasePayload(ctx, tgt, r.Desired)
	return !drifted && err == nil, err
}
