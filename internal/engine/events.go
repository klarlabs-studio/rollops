package engine

import (
	"context"
	"errors"
	"fmt"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
)

type commandReasonKey struct{}
type deploymentFailureCauseKey struct{}

func withCommandReason(ctx context.Context, reason string) context.Context {
	return context.WithValue(ctx, commandReasonKey{}, reason)
}

func commandMetadata(ctx context.Context) map[string]string {
	reason, _ := ctx.Value(commandReasonKey{}).(string)
	cause, _ := ctx.Value(deploymentFailureCauseKey{}).(string)
	if reason == "" && cause == "" {
		return nil
	}
	metadata := make(map[string]string, 2)
	if reason != "" {
		metadata["reason"] = reason
	}
	if cause != "" {
		metadata[event.FailureCauseKey] = cause
	}
	return metadata
}

func (e *Engine) saveTransition(ctx context.Context, r rollout.Rollout, actor rollout.Identity, kind event.Type) error {
	return e.saveTransitionChecked(ctx, r, actor, kind, nil)
}

// saveTransitionChecked couples admission checks and typed-plan transitions
// with the existing rollout and history rows. Target work stays outside the transaction.
func (e *Engine) saveTransitionChecked(ctx context.Context, r rollout.Rollout, actor rollout.Identity, kind event.Type, check func(context.Context) error) error {
	planID, err := identity.ParsePlanID(r.ID)
	if err != nil {
		if check != nil {
			if err := check(ctx); err != nil {
				return err
			}
		}
		return e.store.SaveRollout(ctx, r)
	}
	deploymentID, err := identity.DeploymentIDForPlan(planID)
	if err != nil {
		return err
	}
	db, ok := e.store.(interface {
		port.Transactor
		Events() port.EventLog
	})
	if !ok {
		return errors.New("engine: stored-plan transitions require a transactional event log")
	}
	principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalType(actor.Kind)}
	if actor.Kind == "ci" {
		principal.Type = identity.PrincipalService
	}
	return db.WithinTransaction(ctx, func(ctx context.Context) error {
		// Take the SQLite writer lock before reading the predecessor.
		if err := e.store.SaveRollout(ctx, r); err != nil {
			return err
		}
		if check != nil {
			if err := check(ctx); err != nil {
				return err
			}
		}
		log := db.Events()
		previous, err := log.LatestForAggregate(ctx, event.AggregateDeployment, string(deploymentID))
		if errors.Is(err, port.ErrNotFound) {
			previous, err = log.LatestForAggregate(ctx, event.AggregatePlan, string(planID))
		}
		if err != nil && !errors.Is(err, port.ErrNotFound) {
			return err
		}
		if kind == event.DeploymentPromoted && previous.Type == kind {
			return port.ErrRevisionConflict
		}
		record, err := event.New(identity.NewGenerator(), identity.NewFixedClock(r.UpdatedAt), principal, event.Event{
			Type: kind, AggregateType: event.AggregateDeployment, AggregateID: string(deploymentID),
			CorrelationID: previous.CorrelationID, CausationID: previous.ID, Metadata: commandMetadata(ctx),
		})
		if err != nil {
			return err
		}
		if _, err := log.Append(ctx, record); err != nil {
			return fmt.Errorf("engine: record %s: %w", kind, err)
		}
		return nil
	})
}
