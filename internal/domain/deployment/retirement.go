package deployment

import (
	"time"

	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
)

// RetirementIntent fences a target once an approved retirement is admitted.
// Completion records verified removal and keeps the fence in force.
type RetirementIntent struct {
	PlanID         identity.PlanID
	Hash           digest.Digest
	PreviousPlanID identity.PlanID
	// Supersedes is the immediately preceding pending intent, if any.
	Supersedes  identity.PlanID
	TargetRef   string
	AdmittedAt  time.Time
	CompletedAt time.Time
}
