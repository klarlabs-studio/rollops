package port

import (
	"context"

	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/policy"
)

// ApprovalRepository stores each principal's immutable answer for a plan revision.
type ApprovalRepository interface {
	Create(context.Context, policy.Approval) error
	ListForPlan(context.Context, identity.PlanID) ([]policy.Approval, error)
}
