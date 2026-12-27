package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

// Relinquishment is retirement's second ending (ADR-0009 amendment, #417):
// RollOps stops managing the target and leaves what runs there as it is. It
// is planned, approved and fenced like a retirement, under the same lease,
// but it calls no target and is never pending: execution records the fence
// as completed in one transaction.

const relinquishedState = "relinquished"

// errRetirementStarted refuses a relinquishment over a retirement that has
// been admitted: it may already have deleted part of the workload, so
// "leave it running as it is" would not be true, and nobody would be left to
// finish the deletion. The person finishes or renews the retirement first.
var errRetirementStarted = fmt.Errorf("%w: a retirement of this target has started and may have deleted part of it; "+
	"finish or renew that retirement instead of relinquishing", engine.ErrTargetRetired)

// PlanRelinquishment reviews ending management of a promoted deployment's
// target without deleting anything. Planning reads; it changes no target.
func (s DeploymentService) PlanRelinquishment(ctx context.Context, cmd RetirementCommand,
	authorize func(config.Target) error) (plan.DeploymentPlan, error) {
	if cmd.Supersedes != "" {
		return plan.DeploymentPlan{}, errRetirementStarted
	}
	return s.planEnding(ctx, cmd, authorize, s.reviewRelinquishOperation)
}

// ExecuteRelinquishment admits the exact approved relinquishment plan and
// fences its target. A second call for a completed plan returns its receipt.
func (s DeploymentService) ExecuteRelinquishment(ctx context.Context, cmd RetirementAdmission,
	authorize func(config.Target) error) (deployment.RetirementIntent, error) {
	if err := cmd.Actor.Validate(); err != nil {
		return deployment.RetirementIntent{}, err
	}
	if authorize == nil {
		return deployment.RetirementIntent{}, ErrPolicyRefused
	}
	db, ok := s.repos.(retirementRepositories)
	if !ok {
		return deployment.RetirementIntent{}, ErrUnsupportedPlan
	}
	p, err := s.repos.Plans().Get(ctx, cmd.PlanID)
	if err != nil {
		return deployment.RetirementIntent{}, err
	}
	if err := p.VerifyHash(); err != nil {
		return deployment.RetirementIntent{}, err
	}
	if cmd.Hash != p.Hash {
		return deployment.RetirementIntent{}, plan.ErrPlanStale
	}
	if len(p.Operations) != 1 || p.Operations[0].Kind != plan.OperationRelinquish {
		return deployment.RetirementIntent{}, ErrUnsupportedPlan
	}
	op := p.Operations[0]
	if len(op.Diff.Changes) != relinquishmentChanges || op.Diff.Changes[0].Path != retirementDeploymentPath {
		return deployment.RetirementIntent{}, ErrUnsupportedPlan
	}
	previous := identity.DeploymentID(op.Diff.Changes[0].From)
	previousPlanID, err := identity.PlanIDForDeployment(previous)
	if err != nil {
		return deployment.RetirementIntent{}, ErrUnsupportedPlan
	}
	env, err := s.repos.Environments().Get(ctx, p.EnvironmentID)
	if err != nil {
		return deployment.RetirementIntent{}, err
	}
	rel, err := s.repos.Releases().Get(ctx, p.ReleaseID)
	if err != nil {
		return deployment.RetirementIntent{}, err
	}
	cfg, _, err := s.releaseConfig(ctx, env, rel, p.Strategy)
	if err != nil {
		return deployment.RetirementIntent{}, err
	}
	target := cfg.Spec.Target
	if err := authorize(target); err != nil {
		return deployment.RetirementIntent{}, err
	}

	intents := db.Retirements()
	var result deployment.RetirementIntent
	err = s.Engine.WithRetirementLease(ctx, target.Ref, func(ctx context.Context) error {
		saved, err := intents.Get(ctx, p.ID)
		switch {
		case err == nil && saved.TargetRef == target.Ref && saved.Hash == p.Hash && !saved.CompletedAt.IsZero():
			result = saved
			return nil
		case err == nil:
			return plan.ErrPlanStale
		case !errors.Is(err, port.ErrNotFound):
			return err
		}
		// Any fence on the target, a started retirement included, refuses.
		current, err := intents.Active(ctx, target.Ref)
		if err := checkRetirementPredecessor(current, err, previousPlanID, ""); err != nil {
			return err
		}
		if err := p.CheckApplicable(s.clock.Now(), env.Revision); err != nil {
			return err
		}
		decision, err := s.Engine.RelinquishmentPolicy(ctx, engine.ApplyRequest{Config: cfg, StoredPlanID: cmd.PlanID,
			Risk: catalogRisk(cfg, nil), Initiator: rollout.Identity{Kind: string(cmd.Actor.Type), Name: cmd.Actor.ID}})
		if err != nil {
			return err
		}
		if err := s.checkPlanPolicy(ctx, p, decision); err != nil {
			return err
		}
		if err := s.Engine.CheckTargetSettled(ctx, target.Ref); err != nil {
			return err
		}
		reviewed, err := s.reviewRelinquishOperation(ctx, previous, previousPlanID, env, cfg)
		if err != nil {
			return err
		}
		if reviewed.ID != op.ID || reviewed.Target != op.Target || !slices.Equal(reviewed.Diff.Changes, op.Diff.Changes) {
			return plan.ErrPlanStale
		}
		now := s.clock.Now().UTC()
		intent := deployment.RetirementIntent{PlanID: p.ID, Hash: p.Hash, PreviousPlanID: previousPlanID,
			TargetRef: target.Ref, AdmittedAt: now}
		err = s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
			admitted, err := intents.Admit(ctx, intent)
			if err != nil {
				return err
			}
			if !admitted {
				return plan.ErrPlanStale
			}
			if err := s.checkPlanPolicy(ctx, p, decision); err != nil {
				return err
			}
			if err := s.appendEndingEvent(ctx, p.ID, cmd.Actor, event.DeploymentOperationStarted, plan.OperationRelinquish); err != nil {
				return err
			}
			completed, err := intents.Complete(ctx, p.ID, p.Hash, now)
			if err != nil {
				return err
			}
			if !completed {
				return plan.ErrPlanStale
			}
			return s.appendEndingEvent(ctx, p.ID, cmd.Actor, event.DeploymentOperationCompleted, plan.OperationRelinquish)
		})
		if err != nil {
			return err
		}
		intent.CompletedAt = now
		result = intent
		return nil
	})
	if err != nil {
		return deployment.RetirementIntent{}, err
	}
	return result, nil
}

// reviewRelinquishOperation binds the plan to the active, promoted deployment
// and its reviewed manifest. Unlike retirement it asks the target nothing:
// nothing on the target will change.
func (s DeploymentService) reviewRelinquishOperation(ctx context.Context, id identity.DeploymentID,
	previousID identity.PlanID, env environment.Environment, cfg *config.Config) (plan.PlannedOperation, error) {
	active, found, err := s.Engine.LatestTargetRollout(ctx, cfg.Spec.Target.Ref)
	if err != nil {
		return plan.PlannedOperation{}, err
	}
	if !found || active.ID != string(previousID) || active.Phase != rollout.PhasePromoted {
		return plan.PlannedOperation{}, plan.ErrPlanStale
	}
	previous, err := s.reviewedBaseline(ctx, previousID, env.ProjectID, env.ID, active.Desired.Checksum)
	if err != nil {
		return plan.PlannedOperation{}, err
	}
	if previous.BaseRevision != env.Revision || previous.Operations[0].Target != env.Targets[0].Name {
		return plan.PlannedOperation{}, plan.ErrPlanStale
	}
	return plan.PlannedOperation{
		ID: "relinquish", Target: env.Targets[0].Name, Kind: plan.OperationRelinquish,
		Summary: "Stop managing the target and leave it running as it is",
		Diff: plan.Diff{Changes: []plan.Change{
			{Path: retirementDeploymentPath, From: string(id), To: relinquishedState},
			{Path: manifestChecksumPath, From: active.Desired.Checksum},
		}},
	}, nil
}
