package port

import (
	"context"
	"time"

	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
)

// PlanScheduleRepository stores pending admission of exact reviewed plans.
type PlanScheduleRepository interface {
	Enqueue(context.Context, plan.Schedule, time.Time) (bool, error)
	Get(context.Context, identity.PlanID) (plan.Schedule, error)
	Due(context.Context, time.Time) ([]plan.Schedule, error)
	Pending(context.Context) ([]plan.Schedule, error)
	ListForEnvironment(context.Context, identity.EnvironmentID) ([]plan.Schedule, error)
	FinishWithoutAdmission(ctx context.Context, id identity.PlanID, at time.Time, cancelled bool) (bool, error)
}
