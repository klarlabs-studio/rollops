package deploy

import (
	"context"
	"errors"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/engine"
)

const retirementGenerationPath = "deployment.retirement_generation"

// retirementChange binds a plan to the last reactivation of its target. A
// proposal to clear the fence instead names the exact completed retirement.
func (s DeploymentService) retirementChange(ctx context.Context, env identity.EnvironmentID, ref string,
	reactivates identity.PlanID) (plan.Change, error) {
	db, ok := s.repos.(retirementRepositories)
	if !ok {
		if reactivates != "" {
			return plan.Change{}, ErrUnsupportedPlan
		}
		return plan.Change{}, nil
	}
	repo := db.Retirements()
	active, err := repo.Active(ctx, ref)
	switch {
	case err == nil:
		if reactivates == "" || active.CompletedAt.IsZero() {
			return plan.Change{}, engine.ErrTargetRetired
		}
		if active.PlanID != reactivates {
			return plan.Change{}, plan.ErrPlanStale
		}
		retired, err := s.repos.Plans().Get(ctx, reactivates)
		if err != nil {
			return plan.Change{}, err
		}
		if retired.EnvironmentID != env {
			return plan.Change{}, plan.ErrPlanStale
		}
		return plan.Change{Path: plan.ReactivatesRetirementPath, From: string(reactivates), To: "active"}, nil
	case !errors.Is(err, port.ErrNotFound):
		return plan.Change{}, err
	case reactivates != "":
		return plan.Change{}, plan.ErrPlanStale
	}
	generation, err := repo.Generation(ctx, ref)
	if err != nil || generation == "" {
		return plan.Change{}, err
	}
	return plan.Change{Path: retirementGenerationPath, From: string(generation), To: string(generation)}, nil
}

func reviewedRetirementChange(changes []plan.Change) plan.Change {
	for _, change := range changes {
		if change.Path == plan.ReactivatesRetirementPath || change.Path == retirementGenerationPath {
			return change
		}
	}
	return plan.Change{}
}

func (s DeploymentService) admitReactivation(ctx context.Context, p plan.DeploymentPlan, ref string, retirement identity.PlanID) error {
	db, ok := s.repos.(retirementRepositories)
	if !ok {
		return ErrUnsupportedPlan
	}
	added, err := db.Retirements().Reactivate(ctx, retirement, p.ID, p.Hash, ref)
	if err != nil {
		return err
	}
	if !added {
		return plan.ErrPlanStale
	}
	return nil
}
