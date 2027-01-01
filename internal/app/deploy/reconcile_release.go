package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store"
)

var errReconcileExists = errors.New("deploy: the drift incident already has a plan")

// ReconcileDesiredRelease repairs one incident using the regular v1 plan,
// apply, and promotion gates. The caller authorizes the system principal's
// plan, apply, and promotion permissions for the resolved target.
func (s DeploymentService) ReconcileDesiredRelease(ctx context.Context, env identity.EnvironmentID, release identity.ReleaseID,
	by identity.Principal, observation DriftObservation, authorize func(config.Target) error) (*rollout.Rollout, error) {
	if observation.Incident == "" {
		return nil, nil
	}
	if by.Type != identity.PrincipalSystem || authorize == nil {
		return nil, ErrPolicyRefused
	}
	if err := by.Validate(); err != nil {
		return nil, err
	}
	checkTarget := func(target config.Target) error {
		if target.Ref != observation.Target.Ref || target.Env != observation.Target.Env {
			return plan.ErrPlanStale
		}
		return authorize(target)
	}
	if err := checkTarget(observation.Target); err != nil {
		return nil, err
	}
	id, err := s.reconcilePlan(ctx, observation.Incident)
	if err != nil {
		return nil, err
	}
	if id == "" {
		if !observation.Drifted {
			return nil, nil
		}
		id, err = s.planReconciliation(ctx, env, release, by, observation, checkTarget)
		if err != nil {
			return nil, err
		}
	}
	p, err := s.repos.Plans().Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if p.EnvironmentID != env || p.ReleaseID != release || p.Strategy != observation.Strategy || p.Rollback.Automatic != observation.AutomaticRollback {
		return nil, nil
	}
	return s.executeReconciliation(ctx, p, by, observation, checkTarget)
}

func (s DeploymentService) planReconciliation(ctx context.Context, env identity.EnvironmentID, release identity.ReleaseID,
	by identity.Principal, observation DriftObservation, authorize func(config.Target) error) (identity.PlanID, error) {
	p, err := s.planDeployment(ctx, PlanCommand{EnvironmentID: env, ReleaseID: release,
		Actor: by, Strategy: observation.Strategy, AutomaticRollback: observation.AutomaticRollback, Lifetime: 30 * time.Minute}, authorize,
		func(_ context.Context, req PolicyRequest) (policy.Decision, error) {
			changes := req.Operations[0].Diff.Changes
			if !observation.databasePending && changes[0].From == changes[0].To &&
				(observation.MarkerOnly || changes[len(changes)-1] != releaseRepairChange()) {
				return policy.Decision{}, plan.ErrPlanStale
			}
			return policy.Decision{Allowed: true}, nil
		}, observation.Incident, func(ctx context.Context, p plan.DeploymentPlan) error {
			if err := s.checkReconcileIncident(ctx, p, observation, true); err != nil {
				return err
			}
			id, err := s.reconcilePlan(ctx, observation.Incident)
			if err != nil {
				return err
			}
			if id != "" {
				return errReconcileExists
			}
			return s.appendReconcileEvent(ctx, by, p.ID, observation.Incident, event.ReconcileStarted, "")
		})
	if errors.Is(err, errReconcileExists) {
		return s.reconcilePlan(ctx, observation.Incident)
	}
	return p.ID, err
}

func (s DeploymentService) executeReconciliation(ctx context.Context, p plan.DeploymentPlan, by identity.Principal,
	observation DriftObservation, authorize func(config.Target) error) (*rollout.Rollout, error) {
	if err := p.VerifyHash(); err != nil {
		return nil, err
	}
	actor := rollout.Identity{Kind: string(by.Type), Name: by.ID}
	r, statusErr := s.Engine.Status(ctx, string(p.ID))
	if errors.Is(statusErr, store.ErrNotFound) {
		if !observation.Drifted {
			return nil, nil
		}
		applied, err := s.applyStoredPlan(ctx, p.ID, actor, authorize, nil, func(ctx context.Context, t config.Target) error {
			if err := s.checkReconcileIncident(ctx, p, observation, true); err != nil {
				return err
			}
			changes := p.Operations[0].Diff.Changes
			if changes[0].From == changes[0].To && changes[len(changes)-1] != releaseRepairChange() {
				env, err := s.repos.Environments().Get(ctx, p.EnvironmentID)
				if err != nil {
					return err
				}
				rel, err := s.repos.Releases().Get(ctx, p.ReleaseID)
				if err != nil {
					return err
				}
				pending, err := s.databaseReleasePending(ctx, env, t.Ref, rel)
				if err != nil {
					return err
				}
				if !pending {
					return plan.ErrPlanStale
				}
			}
			return authorize(t)
		})
		if err != nil {
			if applied != nil && applied.Phase == rollout.PhaseFailed {
				_, recordErr := s.finishReconciliation(ctx, by, p.ID, observation.Incident, event.ReconcileFailed, "")
				return applied, errors.Join(err, recordErr)
			}
			if errors.Is(err, plan.ErrPlanExpired) {
				recorded, recordErr := s.finishReconciliation(ctx, by, p.ID, observation.Incident, event.ReconcileFailed, "plan_expired")
				if !recorded && recordErr == nil {
					return nil, nil
				}
				return nil, errors.Join(fmt.Errorf("reconcile plan %s: %w", p.ID, err), recordErr)
			}
			return applied, err
		}
		r = *applied
	} else if statusErr != nil {
		return nil, statusErr
	}
	var err error
	if r.Phase == rollout.PhaseVerifying {
		r, err = s.Engine.PromoteAdmittedChecked(ctx, p.ID, actor, "restore the declared release", func(r rollout.Rollout) error {
			if r.TargetRef != observation.Target.Ref {
				return plan.ErrPlanStale
			}
			if err := s.checkReconcileIncident(ctx, p, observation, false); err != nil {
				return err
			}
			return authorize(observation.Target)
		})
		if err != nil {
			return &r, err
		}
	}
	var outcome event.Type
	switch r.Phase {
	case rollout.PhasePromoted:
		outcome = event.ReconcileDone
	case rollout.PhaseFailed, rollout.PhaseCancelled, rollout.PhaseRolledBack:
		outcome = event.ReconcileFailed
	default:
		return &r, nil
	}
	recorded, err := s.finishReconciliation(ctx, by, p.ID, observation.Incident, outcome, "")
	if !recorded && err == nil {
		return nil, nil
	}
	return &r, err
}

func (s DeploymentService) checkReconcileIncident(ctx context.Context, p plan.DeploymentPlan,
	observation DriftObservation, requireDrift bool) error {
	env, err := s.repos.Environments().Get(ctx, p.EnvironmentID)
	if err != nil {
		return err
	}
	if env.Revision != p.BaseRevision {
		return plan.ErrPlanStale
	}
	tail, err := s.repos.Events().LatestForAggregate(ctx, event.AggregateEnvironment, string(p.EnvironmentID))
	if err != nil {
		return err
	}
	var payload releaseDriftPayload
	if tail.CorrelationID != observation.Incident || requireDrift && tail.Type != event.DriftDetected ||
		json.Unmarshal(tail.Payload, &payload) != nil || payload.ReleaseID != p.ReleaseID || payload.Target != observation.Target.Ref || payload.Strategy != driftEventStrategy(p.Strategy) ||
		payload.AutomaticRollback != p.Rollback.Automatic ||
		requireDrift && payload.MarkerOnly != observation.MarkerOnly {
		return plan.ErrPlanStale
	}
	return nil
}

func (s DeploymentService) reconcilePlan(ctx context.Context, incident identity.EventID) (identity.PlanID, error) {
	chain, err := s.repos.Events().ForCorrelation(ctx, incident, port.Page{})
	if err != nil {
		return "", err
	}
	for _, entry := range chain {
		if entry.Type == event.ReconcileStarted {
			return identity.ParsePlanID(entry.AggregateID)
		}
	}
	return "", nil
}

// A completed repair closes the incident even if the watch never observes a
// healthy target between the repair and the next occurrence of the same drift.
func (s DeploymentService) reconcileSucceeded(ctx context.Context, incident identity.EventID) (bool, error) {
	id, err := s.reconcilePlan(ctx, incident)
	if err != nil || id == "" {
		return false, err
	}
	tail, err := s.repos.Events().LatestForAggregate(ctx, event.AggregatePlan, string(id))
	return tail.Type == event.ReconcileDone, err
}

func (s DeploymentService) finishReconciliation(ctx context.Context, by identity.Principal,
	id identity.PlanID, incident identity.EventID, outcome event.Type, reason string) (bool, error) {
	recorded := false
	err := s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		tail, err := s.repos.Events().LatestForAggregate(ctx, event.AggregatePlan, string(id))
		if err != nil || tail.Type == event.ReconcileDone || tail.Type == event.ReconcileFailed {
			return err
		}
		if err := s.appendReconcileEvent(ctx, by, id, incident, outcome, reason); err != nil {
			return err
		}
		recorded = true
		return nil
	})
	return recorded && err == nil, err
}

func (s DeploymentService) appendReconcileEvent(ctx context.Context, by identity.Principal,
	id identity.PlanID, incident identity.EventID, kind event.Type, reason string) error {
	var metadata map[string]string
	if reason != "" {
		metadata = map[string]string{"reason": reason}
	}
	entry, err := event.New(s.ids, s.clock, by, event.Event{
		Type: kind, AggregateType: event.AggregatePlan, AggregateID: string(id),
		CorrelationID: incident, CausationID: incident, Metadata: metadata,
	})
	if err != nil {
		return err
	}
	_, err = s.repos.Events().Append(ctx, entry)
	return err
}
