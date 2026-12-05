package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

type VerificationRun struct {
	ID         identity.VerificationRunID
	PlanID     identity.PlanID
	Verdict    verifyv1.Verdict
	Gates      []engine.GateResult
	StartedAt  time.Time
	FinishedAt time.Time
	Actor      identity.Principal
}

// VerifyDeployment snapshots the engine's check verdicts without mutating
// rollout phase. Diagnostics can include provider output and stay private.
func (s DeploymentService) VerifyDeployment(ctx context.Context, planID identity.PlanID, actor identity.Principal) (VerificationRun, error) {
	if err := actor.Validate(); err != nil {
		return VerificationRun{}, err
	}
	runID, err := identity.NewVerificationRunID(s.ids)
	if err != nil {
		return VerificationRun{}, err
	}
	run := VerificationRun{ID: runID, PlanID: planID, StartedAt: s.clock.Now(), Actor: actor.Redacted()}
	_, err = s.Engine.ControlCurrentStoredDeployment(ctx, planID, func(r rollout.Rollout) (rollout.Rollout, error) {
		if r.Phase != rollout.PhaseVerifying && r.Phase != rollout.PhasePromoted {
			return r, engine.ErrDeploymentState
		}
		report, err := s.Engine.Verify(ctx, string(planID))
		if err != nil {
			return r, err
		}
		run.Verdict, run.FinishedAt = report.Verdict, s.clock.Now()
		for _, gate := range report.Gates {
			run.Gates = append(run.Gates, engine.GateResult{Gate: gate.Gate, Status: gate.Status})
		}
		return r, s.recordVerification(ctx, run)
	})
	return run, err
}

func (s DeploymentService) recordVerification(ctx context.Context, run VerificationRun) error {
	body, err := json.Marshal(run)
	if err != nil {
		return err
	}
	log := s.repos.Events()
	return s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		dep, err := identity.DeploymentIDForPlan(run.PlanID)
		if err != nil {
			return err
		}
		prior, err := log.LatestForAggregate(ctx, event.AggregateDeployment, string(dep))
		if errors.Is(err, port.ErrNotFound) {
			prior, err = log.LatestForAggregate(ctx, event.AggregatePlan, string(run.PlanID))
		}
		if err != nil {
			return err
		}
		e, err := event.New(s.ids, s.clock, run.Actor, event.Event{
			Type: event.DeploymentVerificationDone, AggregateType: event.AggregateVerificationRun, AggregateID: string(run.ID),
			CorrelationID: prior.CorrelationID, CausationID: prior.ID, Payload: body,
		})
		if err != nil {
			return err
		}
		_, err = log.Append(ctx, e)
		return err
	})
}

func (s DeploymentService) VerificationRun(ctx context.Context, id identity.VerificationRunID) (VerificationRun, error) {
	e, err := s.repos.Events().LatestForAggregate(ctx, event.AggregateVerificationRun, string(id))
	if err != nil {
		return VerificationRun{}, err
	}
	if e.Type != event.DeploymentVerificationDone {
		return VerificationRun{}, port.ErrNotFound
	}
	var run VerificationRun
	err = json.Unmarshal(e.Payload, &run)
	return run, err
}
