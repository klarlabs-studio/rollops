package deploy

import (
	"context"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
)

// Timeline reads the stored plan and its deployment as one sequence-ordered
// history. Plans created before the event migration start at their first
// recorded deployment transition.
func (s DeploymentService) Timeline(ctx context.Context, id identity.PlanID, page port.Page) ([]event.Event, error) {
	deploymentID, err := identity.DeploymentIDForPlan(id)
	if err != nil {
		return nil, err
	}
	log := s.repos.Events()
	root, err := log.ForAggregate(ctx, event.AggregatePlan, string(id), port.Page{Limit: 1})
	if err != nil {
		return nil, err
	}
	if len(root) == 0 {
		root, err = log.ForAggregate(ctx, event.AggregateDeployment, string(deploymentID), port.Page{Limit: 1})
		if err != nil {
			return nil, err
		}
	}
	if len(root) == 0 {
		return []event.Event{}, nil
	}
	return log.ForCorrelation(ctx, root[0].CorrelationID, page)
}
