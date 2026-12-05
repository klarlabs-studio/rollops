package engine

import (
	"context"
	"encoding/json"
	"errors"

	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/rollout"
	pt "go.klarlabs.de/rollops/pkg/target"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

// restoreReviewed checkpoints the restore before changing the target. A retry
// inspects the same reviewed snapshot and can finish without repeating Apply.
func (e *Engine) restoreReviewed(ctx context.Context, r rollout.Rollout, prior pt.Manifest, actor rollout.Identity) (rollout.Rollout, error) {
	if err := e.checkRolloutGovernance(ctx, audit.ActionRollback, r, actor); err != nil {
		return r, err
	}
	if err := validateStoredRollback(r.Desired, prior); err != nil {
		return r, err
	}
	// Typed releases currently have no database or delivery hooks. Refuse a
	// restore that would also need to reverse uncataloged side effects.
	if len(r.DBMigrateCmd)+len(r.DBRollbackCmd)+len(r.DeliveryTraffic)+len(r.DeliveryFlag) != 0 {
		return r, ErrDeploymentState
	}
	lc, err := rollout.ResumeLifecycle(r.Phase, rollout.LifeContext{PlanProduced: true})
	if err != nil {
		return r, err
	}
	starting := r.Phase != rollout.PhaseRollingBack
	alreadyRestored := false
	if r.Phase == rollout.PhaseFailed {
		fingerprint, err := e.inspectFailedDeployment(ctx, r)
		if err != nil {
			return r, err
		}
		switch fingerprint {
		case prior.Checksum:
			alreadyRestored = true
		case r.Desired.Checksum:
		default:
			return r, ErrDeploymentState
		}
	}
	if starting {
		if _, err := lc.Send(rollout.EventBeginRollback); err != nil {
			return r, err
		}
		r.Phase, r.Desired = lc.Phase(), prior
		r.UpdatedAt = e.now()
		r.Note = "restore the reviewed release; verification pending"
		if err := e.saveTransition(ctx, r, actor, event.RollbackStarted); err != nil {
			return r, err
		}
	} else if r.Desired.Checksum != prior.Checksum {
		return r, ErrDeploymentState
	}
	ctx = WithRoot(ctx, prior.Root)
	if err := e.restoreAndVerify(ctx, r, prior, starting, alreadyRestored); err != nil {
		r.UpdatedAt = e.now()
		r.Note = "restore requires verification; retry rollback after inspecting the target"
		return r, errors.Join(err, e.saveTransition(ctx, r, actor, event.RollbackFailed))
	}
	if _, err := lc.Send(rollout.EventRollback); err != nil {
		return r, err
	}
	r.Phase = lc.Phase()
	r.UpdatedAt = e.now()
	r.Note = "restored release verified"
	return r, e.saveTransition(ctx, r, actor, event.RollbackCompleted)
}

func validateStoredRollback(current, prior pt.Manifest) error {
	if current.IsStagedArtifact() || prior.IsStagedArtifact() {
		return validateArtifactRollback(current, prior)
	}
	// Inline OCI deployments bind exactly one named Kubernetes resource.
	// Their manifests may change between releases, but the destination cannot.
	type destination struct {
		Namespace string `json:"namespace"`
		Resource  string `json:"resource"`
	}
	var live, baseline destination
	if current.Kind != "kubernetes" || prior.Kind != current.Kind ||
		json.Unmarshal(current.Spec, &live) != nil || json.Unmarshal(prior.Spec, &baseline) != nil ||
		live.Namespace == "" || live.Resource == "" || live != baseline {
		return ErrDeploymentState
	}
	return nil
}

func (e *Engine) inspectFailedDeployment(ctx context.Context, r rollout.Rollout) (string, error) {
	ctx = WithRoot(ctx, r.Desired.Root)
	tgt, err := e.buildTarget(ctx, r.TargetRef, r.Desired)
	if err != nil {
		return "", errors.Join(ErrTargetUnavailable, err)
	}
	defer closeTarget(tgt)
	observed, err := tgt.Inspect(ctx, targetv1.InspectRequest{FingerprintOnly: true})
	if err != nil {
		return "", errors.Join(ErrTargetUnavailable, err)
	}
	return observed.Fingerprint, nil
}

func (e *Engine) restoreAndVerify(ctx context.Context, r rollout.Rollout, snapshot pt.Manifest, starting, alreadyRestored bool) error {
	tgt, err := e.buildTarget(ctx, r.TargetRef, snapshot)
	if err != nil {
		return errors.Join(ErrTargetUnavailable, err)
	}
	defer closeTarget(tgt)
	inspect := targetv1.InspectRequest{FingerprintOnly: true}
	needsApply := starting && !alreadyRestored
	if !starting {
		observed, err := tgt.Inspect(ctx, inspect)
		if err != nil {
			return errors.Join(ErrTargetUnavailable, err)
		}
		needsApply = observed.Fingerprint != snapshot.Checksum
	}
	if needsApply {
		if err := applyRollbackTarget(ctx, tgt, r.ID, snapshot); err != nil {
			return err
		}
	}
	observed, err := tgt.Inspect(ctx, inspect)
	if err != nil {
		return errors.Join(ErrTargetUnavailable, err)
	}
	if observed.Fingerprint != snapshot.Checksum || compareBaseline(ctx, tgt, snapshot) != "" {
		return ErrVerificationFailed
	}
	check, err := e.verifyTargetHealth(ctx, tgt, snapshot)
	if err != nil || check.Verdict != verifyv1.VerdictPass {
		return errors.Join(ErrVerificationFailed, err)
	}
	return nil
}
