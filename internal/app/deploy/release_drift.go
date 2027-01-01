package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store"
)

// DriftObservation describes the result of a catalog drift check.
type DriftObservation struct {
	Drifted           bool
	Strategy          deployment.Strategy
	MarkerOnly        bool
	AutomaticRollback bool
	Transition        event.Type
	Incident          identity.EventID
	Target            config.Target
	// RecordErr is set when the check's result could not be recorded for the
	// drift report. The check and its drift transition stand (#353).
	RecordErr       error
	databasePending bool
}

// ObserveDesiredRelease checks an explicitly declared catalog release and
// records drift transitions. It coordinates with deployment and rollback on
// the same target lease. A busy target can be observed on a later tick.
func (s DeploymentService) ObserveDesiredRelease(ctx context.Context, envID identity.EnvironmentID, desired config.DesiredRelease,
	actor identity.Principal, authorize func(config.Target) error, markerOnly bool) (DriftObservation, error) {
	if err := actor.Validate(); err != nil {
		return DriftObservation{}, err
	}
	if authorize == nil {
		return DriftObservation{}, ErrPolicyRefused
	}
	env, err := s.repos.Environments().Get(ctx, envID)
	if err != nil {
		return DriftObservation{}, err
	}
	rel, err := s.repos.Releases().Get(ctx, desired.ReleaseID)
	if err != nil {
		return DriftObservation{}, err
	}
	strategy := desired.Strategy
	if strategy == "" {
		strategy = deployment.StrategyRolling
	}
	cfg, artifact, err := s.releaseConfig(ctx, env, rel, strategy)
	if err != nil {
		return DriftObservation{}, err
	}
	if err := authorize(cfg.Spec.Target); err != nil {
		return DriftObservation{}, err
	}
	observation := DriftObservation{MarkerOnly: markerOnly, Strategy: strategy, AutomaticRollback: desired.AutomaticRollback}
	err = s.Engine.WithTargetLease(ctx, cfg.Spec.Target.Ref, func() error {
		if err := s.Engine.CheckTargetDeployable(ctx, cfg.Spec.Target.Ref); err != nil {
			return err
		}
		if _, active, err := s.Engine.InFlight(ctx, cfg.Spec.Target.Ref); err != nil || active {
			return err
		}
		if desired.ActivateAfterDeployment != "" {
			active, err := s.watchSchedulePromoted(ctx, env.ID, desired, cfg.Spec.Target.Ref)
			if err != nil || !active {
				return err
			}
		}
		staged, err := s.loadStagedArtifact(ctx, artifact)
		if err != nil {
			return err
		}
		observation.databasePending, err = s.databaseReleasePending(ctx, env, cfg.Spec.Target.Ref, rel)
		if err != nil {
			return err
		}
		result, err := s.Engine.ObserveCatalogReleaseDrift(ctx, cfg, staged, markerOnly, observation.databasePending)
		if err != nil {
			return err
		}
		observation.Drifted = result.Drifted
		observation.RecordErr = result.RecordErr
		observation.Target = config.Target{Ref: cfg.Spec.Target.Ref, Env: cfg.Spec.Target.Env}
		payload := releaseDriftPayload{ReleaseID: rel.ID, Target: cfg.Spec.Target.Ref, Expected: result.Expected, Observed: result.Observed, MarkerOnly: markerOnly, Strategy: driftEventStrategy(strategy), AutomaticRollback: desired.AutomaticRollback}
		observation.Transition, observation.Incident, err = s.recordDriftTransition(ctx, env.ID, actor, payload, result.Drifted)
		return err
	})
	return observation, err
}

type releaseDriftPayload struct {
	ReleaseID         identity.ReleaseID  `json:"releaseId"`
	Target            string              `json:"target"`
	Expected          string              `json:"expected"`
	Observed          string              `json:"observed"`
	MarkerOnly        bool                `json:"markerOnly,omitempty"`
	Strategy          deployment.Strategy `json:"strategy,omitempty"`
	AutomaticRollback bool                `json:"automaticRollback,omitempty"`
}

// Keep the event payload for the default rolling strategy stable for existing watches.
func driftEventStrategy(strategy deployment.Strategy) deployment.Strategy {
	if strategy == deployment.StrategyRolling {
		return ""
	}
	return strategy
}

func (s DeploymentService) recordDriftTransition(ctx context.Context, envID identity.EnvironmentID, by identity.Principal,
	payload releaseDriftPayload, drifted bool) (event.Type, identity.EventID, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return "", "", err
	}
	var recorded event.Type
	var incident identity.EventID
	err = s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		log := s.repos.Events()
		latest, err := log.LatestForAggregate(ctx, event.AggregateEnvironment, string(envID))
		if err != nil && !errors.Is(err, port.ErrNotFound) {
			return err
		}
		change := event.Event{AggregateType: event.AggregateEnvironment, AggregateID: string(envID), Payload: body}
		if latest.Type == event.DriftDetected && payload.AutomaticRollback {
			hold, err := s.keepReconcileIncident(ctx, latest, payload)
			if err != nil {
				return err
			}
			if hold {
				incident = latest.CorrelationID
				return nil
			}
		}
		switch {
		case drifted:
			if latest.Type == event.DriftDetected && bytes.Equal(latest.Payload, body) {
				repaired, err := s.reconcileSucceeded(ctx, latest.CorrelationID)
				if err != nil {
					return err
				}
				if !repaired {
					incident = latest.CorrelationID
					return nil
				}
			}
			change.Type = event.DriftDetected
		case latest.Type == event.DriftDetected:
			change.Type = event.DriftResolved
			change.CorrelationID = latest.CorrelationID
			change.CausationID = latest.ID
		case latest.Type == event.DriftResolved:
			if bytes.Equal(latest.Payload, body) {
				incident = latest.CorrelationID
			}
			return nil
		default:
			return nil
		}
		entry, err := event.New(s.ids, s.clock, by, change)
		if err != nil {
			return err
		}
		_, err = log.Append(ctx, entry)
		recorded, incident = entry.Type, entry.CorrelationID
		return err
	})
	if err != nil {
		return "", "", err
	}
	return recorded, incident, nil
}

// An applied candidate can match the desired bytes while it is still verifying.
// Keep its incident through verification and any restore, even when the
// observed fingerprint changes, so the watch cannot redeploy a failed release.
func (s DeploymentService) keepReconcileIncident(ctx context.Context, latest event.Event, desired releaseDriftPayload) (bool, error) {
	var previous releaseDriftPayload
	if err := json.Unmarshal(latest.Payload, &previous); err != nil {
		return false, err
	}
	previous.Observed = desired.Observed
	if previous != desired {
		return false, nil
	}
	id, err := s.reconcilePlan(ctx, latest.CorrelationID)
	if err != nil || id == "" {
		return false, err
	}
	r, err := s.Engine.Status(ctx, string(id))
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	switch r.Phase {
	case rollout.PhaseVerifying, rollout.PhaseFailed, rollout.PhaseRolledBack, rollout.PhaseCancelled:
		return true, err
	default:
		return false, err
	}
}

func (s DeploymentService) watchSchedulePromoted(ctx context.Context, envID identity.EnvironmentID,
	desired config.DesiredRelease, targetRef string) (bool, error) {
	id, err := identity.PlanIDForDeployment(desired.ActivateAfterDeployment)
	if err != nil {
		return false, err
	}
	p, err := s.repos.Plans().Get(ctx, id)
	if errors.Is(err, port.ErrNotFound) || err == nil && (p.EnvironmentID != envID || p.ReleaseID != desired.ReleaseID || p.ScheduledFor.IsZero()) {
		return false, fmt.Errorf("deploy: watch activation requires a scheduled plan for the declared release and environment")
	}
	if err != nil {
		return false, err
	}
	if err := p.VerifyHash(); err != nil {
		return false, err
	}
	r, err := s.Engine.Status(ctx, string(p.ID))
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return r.TargetRef == targetRef && r.Phase == rollout.PhasePromoted, err
}
