package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

// RetirementCommand identifies the active deployment to review for removal.
type RetirementCommand struct {
	DeploymentID identity.DeploymentID
	Actor        identity.Principal
	Lifetime     time.Duration
}

// PlanRetirement records the inventory of an explicitly selected, promoted
// deployment. It uses the same approval and audit model as deployment plans.
func (s DeploymentService) PlanRetirement(ctx context.Context, cmd RetirementCommand,
	authorize func(config.Target) error) (plan.DeploymentPlan, error) {
	if err := cmd.Actor.Validate(); err != nil {
		return plan.DeploymentPlan{}, err
	}
	if authorize == nil {
		return plan.DeploymentPlan{}, ErrPolicyRefused
	}
	previousID, err := identity.PlanIDForDeployment(cmd.DeploymentID)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	previous, err := s.repos.Plans().Get(ctx, previousID)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	if err := previous.VerifyHash(); err != nil {
		return plan.DeploymentPlan{}, err
	}
	env, err := s.repos.Environments().Get(ctx, previous.EnvironmentID)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	rel, err := s.repos.Releases().Get(ctx, previous.ReleaseID)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	cfg, _, err := s.releaseConfig(ctx, env, rel, deployment.StrategyDirect)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	target := cfg.Spec.Target
	if err := authorize(target); err != nil {
		return plan.DeploymentPlan{}, err
	}
	if env.Revision != previous.BaseRevision {
		return plan.DeploymentPlan{}, plan.ErrPlanStale
	}

	var result plan.DeploymentPlan
	err = s.Engine.WithTargetLease(ctx, target.Ref, func() error {
		operation, err := s.reviewRetirementOperation(ctx, cmd.DeploymentID, previousID, env, cfg)
		if err != nil {
			return err
		}
		decision, err := s.Engine.PlanPolicy(ctx, engine.ApplyRequest{Config: cfg, Risk: catalogRisk(cfg, nil), NeedsApproval: true})
		if err != nil {
			return err
		}
		result, err = plan.New(s.ids, s.clock, cmd.Actor, cmd.Lifetime, plan.DeploymentPlan{
			ProjectID: env.ProjectID, EnvironmentID: env.ID, ReleaseID: rel.ID,
			BaseRevision: env.Revision, Strategy: deployment.StrategyDirect, Policy: decision,
			Operations: []plan.PlannedOperation{operation},
		})
		if err != nil {
			return err
		}
		return s.savePlan(ctx, result, "", func(ctx context.Context, p plan.DeploymentPlan) error {
			current, err := s.repos.Environments().Get(ctx, p.EnvironmentID)
			if err != nil {
				return err
			}
			return p.CheckApplicable(s.clock.Now(), current.Revision)
		})
	})
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	return result, nil
}

const retirementDeploymentPath = "deployment.active"

// RetirementAdmission identifies the exact reviewed plan presented for admission.
type RetirementAdmission struct {
	PlanID identity.PlanID
	Hash   digest.Digest
	Actor  identity.Principal
}

// AdmitRetirement persists intent only after revalidating the approval and
// reviewed inventory under the deployment target lease.
func (s DeploymentService) AdmitRetirement(ctx context.Context, cmd RetirementAdmission,
	authorize func(config.Target) error) (deployment.RetirementIntent, error) {
	if err := cmd.Actor.Validate(); err != nil {
		return deployment.RetirementIntent{}, err
	}
	if authorize == nil {
		return deployment.RetirementIntent{}, ErrPolicyRefused
	}
	db, ok := s.repos.(interface {
		Retirements() port.RetirementRepository
	})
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
	if len(p.Operations) != 1 || p.Operations[0].Kind != plan.OperationRetire {
		return deployment.RetirementIntent{}, ErrUnsupportedPlan
	}
	op := p.Operations[0]
	if len(op.Diff.Changes) == 0 || op.Diff.Changes[0].Path != retirementDeploymentPath {
		return deployment.RetirementIntent{}, ErrUnsupportedPlan
	}
	previous := identity.DeploymentID(op.Diff.Changes[0].From)
	previousPlanID, err := identity.PlanIDForDeployment(previous)
	if err != nil {
		return deployment.RetirementIntent{}, ErrUnsupportedPlan
	}

	intents := db.Retirements()
	var result deployment.RetirementIntent
	err = s.Engine.WithTargetLease(ctx, target.Ref, func() error {
		current, err := intents.Active(ctx, target.Ref)
		if err == nil {
			if current.PlanID != p.ID || current.Hash != p.Hash {
				return engine.ErrTargetRetired
			}
			result = current
			return nil
		}
		if !errors.Is(err, port.ErrNotFound) {
			return err
		}
		if err := p.CheckApplicable(s.clock.Now(), env.Revision); err != nil {
			return err
		}
		decision, err := s.Engine.RetirementPolicy(ctx, engine.ApplyRequest{
			Config: cfg, StoredPlanID: p.ID, Risk: catalogRisk(cfg, nil),
			Initiator: rollout.Identity{Kind: string(cmd.Actor.Type), Name: cmd.Actor.ID},
		})
		if err != nil {
			return err
		}
		if err := s.checkPlanPolicy(ctx, p, decision); err != nil {
			return err
		}
		reviewed, err := s.reviewRetirementOperation(ctx, previous, previousPlanID, env, cfg)
		if err != nil {
			return err
		}
		if reviewed.ID != op.ID || reviewed.Target != op.Target || !slices.Equal(reviewed.Diff.Changes, op.Diff.Changes) {
			return plan.ErrPlanStale
		}
		result = deployment.RetirementIntent{
			PlanID: p.ID, Hash: p.Hash, PreviousPlanID: previousPlanID, TargetRef: target.Ref, AdmittedAt: s.clock.Now().UTC(),
		}
		return s.saveRetirementIntent(ctx, intents, p, result, cmd.Actor, decision)
	})
	if err != nil {
		return deployment.RetirementIntent{}, err
	}
	return result, nil
}

func (s DeploymentService) saveRetirementIntent(ctx context.Context, intents port.RetirementRepository,
	p plan.DeploymentPlan, intent deployment.RetirementIntent, actor identity.Principal, decision policy.Decision) error {
	return s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		admitted, err := intents.Admit(ctx, intent)
		if err != nil {
			return err
		}
		if !admitted {
			return plan.ErrPlanStale
		}
		if err := p.CheckApplicable(s.clock.Now(), p.BaseRevision); err != nil {
			return err
		}
		if err := s.checkPlanPolicy(ctx, p, decision); err != nil {
			return err
		}
		log := s.repos.Events()
		previous, err := log.LatestForAggregate(ctx, event.AggregatePlan, string(p.ID))
		if err != nil {
			return err
		}
		entry, err := event.New(s.ids, s.clock, actor, event.Event{
			Type: event.DeploymentOperationStarted, AggregateType: event.AggregatePlan, AggregateID: string(p.ID),
			Metadata:      map[string]string{"operation": string(plan.OperationRetire)},
			CorrelationID: previous.CorrelationID, CausationID: previous.ID,
		})
		if err != nil {
			return err
		}
		_, err = log.Append(ctx, entry)
		return err
	})
}

func (s DeploymentService) reviewRetirementOperation(ctx context.Context, id identity.DeploymentID,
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
	review, err := s.Engine.ReviewReleaseRetirement(ctx, cfg, active)
	if err != nil {
		return plan.PlannedOperation{}, err
	}
	inventory, err := json.Marshal(review)
	if err != nil {
		return plan.PlannedOperation{}, err
	}
	return plan.PlannedOperation{
		ID: "retire", Target: env.Targets[0].Name, Kind: plan.OperationRetire, Summary: "Retire the reviewed workload and owned resources",
		Diff: plan.Diff{Changes: []plan.Change{
			{Path: retirementDeploymentPath, From: string(id), To: "retired"},
			{Path: manifestChecksumPath, From: active.Desired.Checksum},
			{Path: "target.kubernetes.retirement", From: string(inventory), To: "remove reviewed resources"},
		}},
	}, nil
}
