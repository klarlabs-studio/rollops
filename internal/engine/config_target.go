package engine

import (
	"context"
	"fmt"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// ErrCatalogManagedTarget indicates that config-driven mutations must use the
// catalog workflow for this target.
var ErrCatalogManagedTarget = fmt.Errorf("%w: target uses the v1 deployment workflow", ErrDeploymentState)

// CatalogDeploymentForTarget returns the latest admitted deployment for the
// target. The deployment record identifies ownership of the mutation workflow.
func (e *Engine) CatalogDeploymentForTarget(ctx context.Context, ref string) (rollout.Rollout, bool, error) {
	id, err := e.catalogDeploymentID(ctx, ref)
	if err != nil || id == "" {
		return rollout.Rollout{}, false, err
	}
	r, err := e.store.LoadRollout(ctx, id)
	return r, err == nil, err
}

func (e *Engine) catalogDeploymentID(ctx context.Context, ref string) (string, error) {
	history, err := e.store.History(ctx, ref)
	if err != nil {
		return "", err
	}
	for _, record := range history {
		if _, err := identity.ParsePlanID(record.RolloutID); err == nil {
			return record.RolloutID, nil
		}
	}
	return "", nil
}

func (e *Engine) checkConfigTarget(ctx context.Context, ref string) error {
	id, err := e.catalogDeploymentID(ctx, ref)
	if err != nil {
		return err
	}
	if id != "" {
		return ErrCatalogManagedTarget
	}
	return nil
}

func (e *Engine) holdConfigTarget(ctx context.Context, rolloutID string) (rollout.Rollout, func(), error) {
	r, release, err := e.holdTarget(ctx, rolloutID)
	if err != nil {
		return r, nil, err
	}
	if err := e.checkConfigTarget(ctx, r.TargetRef); err != nil {
		release()
		return r, nil, err
	}
	return r, release, nil
}

// PruneConfigTarget handles reap-on-delete for config-managed targets under
// the same lease used by release deployment admission.
func (e *Engine) PruneConfigTarget(ctx context.Context, cfg config.Target) (targetv1.PruneResult, error) {
	release, ok, err := e.acquireTarget(ctx, cfg.Ref)
	if err != nil {
		return targetv1.PruneResult{}, err
	}
	if !ok {
		return targetv1.PruneResult{}, ErrTargetBusy
	}
	defer release()
	if err := e.checkConfigTarget(ctx, cfg.Ref); err != nil {
		return targetv1.PruneResult{}, err
	}
	tgt, err := e.BuildTarget(ctx, cfg)
	if err != nil {
		return targetv1.PruneResult{}, fmt.Errorf("build target: %w", err)
	}
	defer func() { _ = tgt.Close() }()
	if !tgt.Can(targetv1.CapabilityPrune) {
		return targetv1.PruneResult{}, fmt.Errorf("target kind %q cannot reap", cfg.Kind)
	}
	return tgt.Prune(ctx, targetv1.PruneRequest{})
}
