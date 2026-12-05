package deploy

import (
	"context"
	"errors"

	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

// RecoverStoredRollbacks resumes authorized restores interrupted before an
// outcome was recorded. An explicitly failed restore waits for operator retry.
func (s DeploymentService) RecoverStoredRollbacks(ctx context.Context) error {
	rollouts, err := s.Engine.List(ctx, 0)
	if err != nil {
		return err
	}
	var failures []error
	for _, r := range rollouts {
		if r.Phase != rollout.PhaseRollingBack {
			continue
		}
		id, err := identity.ParsePlanID(r.ID)
		if err != nil {
			continue
		}
		current, err := s.repos.Plans().Get(ctx, id)
		if err == nil {
			_, err = s.executeReviewedRollback(ctx, current, func(checksum string, validate func(identity.PlanID, string) error) (rollout.Rollout, error) {
				return s.Engine.ResumeInterruptedRollback(ctx, id, checksum, validate)
			})
		}
		if err != nil && !errors.Is(err, engine.ErrTargetBusy) {
			failures = append(failures, err)
		}
		if ctx.Err() != nil {
			break
		}
	}
	return errors.Join(failures...)
}
