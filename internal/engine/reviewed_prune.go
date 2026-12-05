package engine

import (
	"context"
	"encoding/json"
	"errors"

	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

type reviewedPruneProgress struct {
	Objects []kubernetes.ReviewedPrune `json:"objects"`
	Started bool                       `json:"started,omitempty"`
}

// ReviewReleasePrune compares the already verified prior and current release
// snapshots. The catalog caller establishes the prior plan's environment scope.
func (e *Engine) ReviewReleasePrune(ctx context.Context, target config.Target, previous rollout.Rollout, proposed Plan) ([]kubernetes.ReviewedPrune, error) {
	before, after := previous.Desired, proposed.Desired
	if !before.ManifestArtifact || !after.ManifestArtifact || before.Kind != "kubernetes" ||
		after.Kind != before.Kind || previous.TargetRef != target.Ref || proposed.TargetRef != target.Ref {
		return nil, ErrUnsupported
	}
	if len(after.Rendered) == 0 {
		after.Rendered = proposed.catalogSnapshot
	}
	if err := validateArtifactRollback(after, before); err != nil {
		return nil, err
	}
	review, err := kubernetes.ReviewReleasePrune(ctx, target, before.Rendered, after.Rendered)
	if err != nil {
		return nil, errors.New("could not review the retired Kubernetes release objects")
	}
	return review, nil
}

func loadReviewedPrune(r rollout.Rollout) (*reviewedPruneProgress, error) {
	if len(r.ReviewedPrune) == 0 {
		return nil, nil
	}
	var progress reviewedPruneProgress
	if json.Unmarshal(r.ReviewedPrune, &progress) != nil || len(progress.Objects) == 0 {
		return nil, ErrDeploymentState
	}
	return &progress, nil
}

func (e *Engine) promoteReviewedPrune(ctx context.Context, r *rollout.Rollout, actor rollout.Identity) error {
	progress, err := loadReviewedPrune(*r)
	if err != nil || progress == nil {
		return err
	}
	var spec map[string]any
	if !r.Desired.ManifestArtifact || json.Unmarshal(r.Desired.Spec, &spec) != nil {
		return ErrDeploymentState
	}
	if !progress.Started {
		progress.Started = true
		r.ReviewedPrune, err = json.Marshal(progress)
		if err != nil {
			return err
		}
		if err := e.store.SaveRollout(ctx, *r); err != nil {
			return err
		}
		e.record(audit.Entry{Action: audit.ActionPromote, RolloutID: r.ID, TargetRef: r.TargetRef,
			Phase: string(r.Phase), Actor: actor, Detail: "started reviewed Kubernetes resource removal"})
	}
	target := config.Target{Kind: r.Desired.Kind, Ref: r.TargetRef, Spec: spec}
	switch err := kubernetes.ApplyReleasePrune(ctx, target, progress.Objects); {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, kubernetes.ErrPrunePending):
		return errors.Join(ErrTargetUnavailable, kubernetes.ErrPrunePending)
	case errors.Is(err, kubernetes.ErrPruneChanged):
		return errors.Join(ErrDeploymentState, kubernetes.ErrPruneChanged)
	default:
		return errors.Join(ErrTargetUnavailable, errors.New("could not confirm Kubernetes resource removal"))
	}
}
