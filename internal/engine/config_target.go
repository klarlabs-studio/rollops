package engine

import (
	"context"
	"fmt"

	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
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
