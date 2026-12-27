package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

// restoreReviewed checkpoints the restore before changing the target. A retry
// inspects the same reviewed snapshot and can finish without repeating Apply.
func (e *Engine) restoreReviewed(ctx context.Context, r rollout.Rollout, deployedChecksum string, prior rollout.Manifest, actor rollout.Identity, recordIntent bool) (rollout.Rollout, error) {
	if err := validateStoredRollback(r.Desired, prior); err != nil {
		return r, err
	}
	if len(r.DBMigrateCmd)+len(r.DBRollbackCmd) != 0 {
		return r, ErrDeploymentState
	}
	database, err := loadReviewedDatabase(r)
	if err != nil {
		return r, err
	}
	var reverse, reverseFirst bool
	if database != nil {
		reverse, err = database.checkRollback(r.TargetRef)
		if err != nil {
			return r, err
		}
		reverseFirst = reverse && database.Review.Hooks.Forward.Command != "" && !database.Review.Hooks.BackwardCompatible
	}
	flag, err := loadReviewedFlag(r)
	if err != nil {
		return r, err
	}
	if flag != nil {
		switch {
		case flag.Pending != nil && flag.Pending.Key != reviewedFlagKey(r.ID, "rollback"):
			return r, ErrDeploymentState
		case flag.Pending == nil:
			if err := e.checkReviewedFlag(ctx, r, flag); err != nil {
				return r, err
			}
		}
	}
	gateway, err := loadReviewedGateway(r)
	if err != nil {
		return r, err
	}
	if gateway != nil {
		if !SameGatewayWorkload(r.Desired, prior) {
			return r, ErrDeploymentState
		}
		switch {
		case gateway.Pending != nil && gateway.Pending.Key == reviewedGatewayKey(r.ID, "promote"):
			confirmed, err := e.observeGatewayPromotion(ctx, r.ID, gateway)
			if err != nil {
				return r, err
			}
			gateway.Current, gateway.Pending = confirmed, nil
			if err := e.saveReviewedGateway(ctx, &r, gateway); err != nil {
				return r, err
			}
		case gateway.Pending != nil && gateway.Pending.Key != reviewedGatewayKey(r.ID, "rollback"):
			return r, ErrDeploymentState
		case gateway.Pending == nil:
			if err := e.checkReviewedGateway(ctx, gateway); err != nil {
				return r, err
			}
		}
	}
	lc, err := rollout.ResumeLifecycle(r.Phase, rollout.LifeContext{PlanProduced: true})
	if err != nil {
		return r, err
	}
	starting := r.Phase != rollout.PhaseRollingBack
	if !starting && r.Desired.Checksum != prior.Checksum {
		return r, ErrDeploymentState
	}
	ctx = WithRoot(ctx, prior.Root)
	tgt, err := e.buildTarget(ctx, r.TargetRef, prior)
	if err != nil {
		return r, errors.Join(ErrTargetUnavailable, err)
	}
	defer closeTarget(tgt)
	observed, err := tgt.Inspect(ctx, targetv1.InspectRequest{FingerprintOnly: true})
	if err != nil {
		return r, errors.Join(ErrTargetUnavailable, err)
	}
	if observed.Fingerprint != prior.Checksum && observed.Fingerprint != deployedChecksum {
		return r, ErrDeploymentState
	}
	if starting {
		if _, err := lc.Send(rollout.EventBeginRollback); err != nil {
			return r, err
		}
		r.Phase, r.Desired = lc.Phase(), prior
		r.StepperSnap = nil
	}
	if recordIntent {
		r.UpdatedAt = e.now()
		r.Note = "restore the reviewed release; verification pending"
		if err := e.saveTransition(ctx, r, actor, event.RollbackStarted); err != nil {
			return r, err
		}
	}
	if reverseFirst {
		if err := e.runReverseHoldingTarget(ctx, &r, database); err != nil {
			return r, err
		}
	}
	if gateway != nil && (gateway.Pending != nil || !slices.Equal(gateway.Current.Weights, gateway.Review.Baseline.Weights)) {
		if err := e.setReviewedGateway(ctx, &r, gateway, "rollback", gateway.Review.Baseline.Weights, audit.ActionRollback, actor); err != nil {
			return r, err
		}
	}
	if flag != nil && (flag.Pending != nil || flag.Current.Value != flag.Review.Baseline.Value) {
		if err := e.setReviewedFlag(ctx, &r, flag, "rollback", flag.Review.Baseline.Value, audit.ActionRollback, actor); err != nil {
			return r, err
		}
	}
	needsApply := observed.Fingerprint != prior.Checksum
	if reverse && !reverseFirst {
		if needsApply {
			if err := applyRollbackTarget(ctx, tgt, r.ID, prior); err != nil {
				return r, err
			}
		}
		if err := e.runReverseHoldingTarget(ctx, &r, database); err != nil {
			return r, err
		}
		needsApply = false
	}
	err = e.restoreAndVerify(ctx, tgt, r.ID, prior, needsApply)
	if err == nil && flag != nil {
		err = e.checkReviewedFlag(ctx, r, flag)
	}
	if err == nil && gateway != nil {
		err = e.checkReviewedGateway(ctx, gateway)
	}
	if err != nil {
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

func validateStoredRollback(current, prior rollout.Manifest) error {
	if current.IsStagedArtifact() || prior.IsStagedArtifact() {
		return validateArtifactRollback(current, prior)
	}
	// Inline OCI deployments bind exactly one named Kubernetes resource.
	// Their manifests may change between releases, but the destination cannot.
	type destination struct {
		Namespace    string `json:"namespace"`
		Resource     string `json:"resource"`
		Cluster      string `json:"cluster"`
		NamespaceUID string `json:"clusterNamespaceUID"`
	}
	var live, baseline destination
	if current.Kind != "kubernetes" || prior.Kind != current.Kind ||
		json.Unmarshal(current.Spec, &live) != nil || json.Unmarshal(prior.Spec, &baseline) != nil ||
		live.Namespace == "" || live.Resource == "" || live != baseline {
		return ErrDeploymentState
	}
	return nil
}

func (e *Engine) restoreAndVerify(ctx context.Context, tgt *targetv1.Bound, id string, snapshot rollout.Manifest, needsApply bool) error {
	if needsApply {
		if err := applyRollbackTarget(ctx, tgt, id, snapshot); err != nil {
			return err
		}
	}
	check, err := verifyReleaseState(ctx, tgt, snapshot)
	if err != nil || check.Verdict != verifyv1.VerdictPass {
		return errors.Join(ErrVerificationFailed, err)
	}
	check, err = e.verifyTargetHealth(ctx, tgt)
	if err != nil || check.Verdict != verifyv1.VerdictPass {
		return errors.Join(ErrVerificationFailed, err)
	}
	return nil
}

func (e *Engine) latestDeploymentEvent(ctx context.Context, id identity.PlanID) (event.Event, error) {
	deploymentID, err := identity.DeploymentIDForPlan(id)
	if err != nil {
		return event.Event{}, err
	}
	db, ok := e.store.(interface{ Events() port.EventLog })
	if !ok {
		return event.Event{}, ErrDeploymentState
	}
	return db.Events().LatestForAggregate(ctx, event.AggregateDeployment, string(deploymentID))
}

// runReverseHoldingTarget runs the reverse hook while keeping the target
// lease (#423). A lost lease ends the rollback here without a transition: the
// rollout stays rolling back, and recovery resumes it from the checkpoint.
func (e *Engine) runReverseHoldingTarget(ctx context.Context, r *rollout.Rollout, database *reviewedDatabaseProgress) error {
	hookErr, leaseErr := e.holdTargetLease(ctx, r.TargetRef, func() error {
		return e.runReviewedDatabase(ctx, r, database, true)
	})
	if leaseErr != nil {
		return leaseErr
	}
	return hookErr
}
