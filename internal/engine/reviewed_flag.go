package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/featureflags"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/pkg/plugin"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

var errUnreviewedFeatureFlag = fmt.Errorf("%w: feature flags require a reviewed v1 deployment; run rollops migrate config", ErrDeploymentState)

// WithReviewedFlagProviderBuilder overrides the provider loader (test seam).
func WithReviewedFlagProviderBuilder(build func(context.Context, *config.FeatureFlags) (featureflags.ReviewedProvider, error)) Option {
	return func(e *Engine) { e.reviewedFlagBuild = build }
}

// ReviewFeatureFlag observes the flag baseline through the provider's read-only
// operation. A plan records the pin digest and the safe exposure snapshot.
func (e *Engine) ReviewFeatureFlag(ctx context.Context, flag deployment.FeatureFlag, environmentID identity.EnvironmentID, targetRef string) (featureflags.Review, error) {
	cfg, registration, err := config.ResolveReviewedFlag(flag, environmentID, targetRef)
	if err != nil {
		return featureflags.Review{}, err
	}
	provider, err := e.reviewedFlagBuild(ctx, &cfg)
	if err != nil {
		return featureflags.Review{}, fmt.Errorf("%w: reviewed feature flag provider is unavailable", ErrTargetUnavailable)
	}
	defer func() { _ = provider.Close() }()
	snapshot, err := provider.InspectFlag(ctx, plugin.FlagRef{Flag: flag.Key, Environment: flag.Environment})
	if err != nil || snapshot.Validate() != nil {
		return featureflags.Review{}, errors.New("engine: could not observe feature flag state")
	}
	return featureflags.Review{Control: flag, EnvironmentID: environmentID, Registration: registration.String(), Baseline: snapshot}, nil
}

// reviewedFlagProgress keeps an unresolved external write replayable across
// process or database failures. Only catalog rollouts interpret this format.
type reviewedFlagProgress struct {
	Review  featureflags.Review `json:"review"`
	Current plugin.FlagSnapshot `json:"current"`
	Pending *plugin.FlagUpdate  `json:"pending,omitempty"`
	LastKey string              `json:"lastKey,omitempty"`
}

func loadReviewedFlag(r rollout.Rollout) (*reviewedFlagProgress, error) {
	if _, err := identity.ParsePlanID(r.ID); err != nil || len(r.DeliveryFlag) == 0 {
		return nil, nil
	}
	var p reviewedFlagProgress
	if json.Unmarshal(r.DeliveryFlag, &p) != nil || p.Review.Control.Validate() != nil ||
		p.Review.Baseline.Validate() != nil || p.Current.Validate() != nil {
		return nil, ErrDeploymentState
	}
	return &p, nil
}

func (e *Engine) saveReviewedFlag(ctx context.Context, r *rollout.Rollout, p *reviewedFlagProgress) error {
	state, err := json.Marshal(p)
	if err != nil {
		return err
	}
	checkpoint := *r
	checkpoint.DeliveryFlag = state
	checkpoint.UpdatedAt = e.now()
	checkpoint.Note = ""
	if err := e.store.SaveRollout(ctx, checkpoint); err != nil {
		return err
	}
	*r = checkpoint
	return nil
}

func (e *Engine) openReviewedFlag(ctx context.Context, r rollout.Rollout, p *reviewedFlagProgress) (featureflags.ReviewedProvider, error) {
	cfg, registration, err := config.ResolveReviewedFlag(p.Review.Control, p.Review.EnvironmentID, r.TargetRef)
	if err != nil || registration.String() != p.Review.Registration {
		return nil, fmt.Errorf("%w: reviewed feature flag registration changed", ErrDeploymentState)
	}
	provider, err := e.reviewedFlagBuild(ctx, &cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: reviewed feature flag provider is unavailable", ErrTargetUnavailable)
	}
	return provider, nil
}

func (e *Engine) checkReviewedFlag(ctx context.Context, r rollout.Rollout, p *reviewedFlagProgress) error {
	if p.Pending != nil {
		return fmt.Errorf("%w: a reviewed feature flag update is unresolved", ErrDeploymentState)
	}
	provider, err := e.openReviewedFlag(ctx, r, p)
	if err != nil {
		return err
	}
	defer func() { _ = provider.Close() }()
	return checkFlagSnapshot(ctx, provider, p.ref(), p.Current)
}

func (p *reviewedFlagProgress) ref() plugin.FlagRef {
	return plugin.FlagRef{Flag: p.Review.Control.Key, Environment: p.Review.Control.Environment}
}

func checkFlagSnapshot(ctx context.Context, provider featureflags.ReviewedProvider, ref plugin.FlagRef, expected plugin.FlagSnapshot) error {
	current, err := provider.InspectFlag(ctx, ref)
	if err != nil {
		return fmt.Errorf("%w: could not confirm feature flag state", ErrTargetUnavailable)
	}
	if current != expected {
		return fmt.Errorf("%w: reviewed feature flag state changed", ErrDeploymentState)
	}
	return nil
}

func reviewedFlagKey(rolloutID, stage string) string {
	return digest.Of([]byte(rolloutID + "\x00" + stage)).String()
}

// setReviewedFlag checkpoints the exact provider request before dispatch. Retry
// the same stage after an uncertain result. Never supersede a pending request.
func (e *Engine) setReviewedFlag(ctx context.Context, r *rollout.Rollout, p *reviewedFlagProgress, stage string,
	value plugin.FlagValue, action audit.Action, actor rollout.Identity) error {
	key := reviewedFlagKey(r.ID, stage)
	if p.Pending == nil && p.LastKey == key {
		if p.Current.Value != value {
			return ErrDeploymentState
		}
		return e.checkReviewedFlag(ctx, *r, p)
	}
	update := plugin.FlagUpdate{Ref: p.ref(), ExpectedRevision: p.Current.Revision, Key: key, Desired: value}
	if p.Pending != nil && *p.Pending != update {
		return fmt.Errorf("%w: a different reviewed feature flag update is unresolved", ErrDeploymentState)
	}
	provider, err := e.openReviewedFlag(ctx, *r, p)
	if err != nil {
		return err
	}
	defer func() { _ = provider.Close() }()
	if p.Pending == nil {
		p.Pending = &update
		if err := e.saveReviewedFlag(ctx, r, p); err != nil {
			return err
		}
	}
	result, err := provider.ApplyReviewedFlag(ctx, update)
	if err != nil || result.Validate(value) != nil {
		return fmt.Errorf("%w: reviewed feature flag update could not be confirmed", ErrTargetUnavailable)
	}
	if result.Conflict {
		// The provider guarantees this request did not write. The original
		// revision remains the only revision this rollout is allowed to use.
		p.Pending = nil
		return errors.Join(fmt.Errorf("%w: reviewed feature flag revision changed", ErrDeploymentState), e.saveReviewedFlag(ctx, r, p))
	}
	if err := checkFlagSnapshot(ctx, provider, update.Ref, *result.Snapshot); err != nil {
		return err
	}
	p.Current, p.LastKey, p.Pending = *result.Snapshot, key, nil
	if err := e.saveReviewedFlag(ctx, r, p); err != nil {
		return err
	}
	e.record(audit.Entry{Action: action, RolloutID: r.ID, TargetRef: r.TargetRef, Actor: actor, Detail: "reviewed feature flag updated"})
	return nil
}

func (e *Engine) promoteReviewedFlag(ctx context.Context, r *rollout.Rollout, actor rollout.Identity) error {
	p, err := loadReviewedFlag(*r)
	if err != nil || p == nil {
		return err
	}
	if p.Review.Control.At == deployment.FlagAtStep {
		return e.checkReviewedFlag(ctx, *r, p)
	}
	return e.setReviewedFlag(ctx, r, p, "promote", plugin.FlagValue{Percentage: 100}, audit.ActionPromote, actor)
}

func (e *Engine) reviewedFlagCheck(r rollout.Rollout, p *reviewedFlagProgress) rolloutCheck {
	return rolloutCheck{name: GateFeatureFlag, run: func(ctx context.Context, _ verifyv1.VerificationRequest) (verifyv1.VerificationResult, error) {
		if p.Pending != nil {
			return verificationResult(verifyv1.VerdictInconclusive, "flag update is unresolved"), nil
		}
		err := e.checkReviewedFlag(ctx, r, p)
		switch {
		case err == nil:
			return verificationResult(verifyv1.VerdictPass, "reviewed flag state confirmed"), nil
		case errors.Is(err, ErrDeploymentState):
			return verificationResult(verifyv1.VerdictFail, "reviewed flag state no longer matches"), nil
		default:
			return verifyv1.VerificationResult{}, err
		}
	}}
}
