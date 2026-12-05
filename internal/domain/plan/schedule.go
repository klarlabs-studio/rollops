package plan

import (
	"time"

	"go.klarlabs.de/rollops/internal/domain/identity"
)

// Schedule records who queued the reviewed plan. The due time is part of the
// plan itself. FinishedAt is set when the plan will no longer be attempted.
type Schedule struct {
	PlanID     identity.PlanID
	TargetRef  string
	ActorID    string
	ActorKind  string
	QueuedAt   time.Time
	FinishedAt time.Time
	Cancelled  bool
}
