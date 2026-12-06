package deploy

import (
	"context"
	"encoding/json"
	"time"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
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
		active, found, err := s.Engine.LatestTargetRollout(ctx, target.Ref)
		if err != nil {
			return err
		}
		if !found || active.ID != string(previousID) || active.Phase != rollout.PhasePromoted {
			return plan.ErrPlanStale
		}
		if _, err := s.reviewedBaseline(ctx, previousID, env.ProjectID, env.ID, active.Desired.Checksum); err != nil {
			return err
		}
		if previous.Operations[0].Target != env.Targets[0].Name {
			return plan.ErrPlanStale
		}
		review, err := s.Engine.ReviewReleaseRetirement(ctx, cfg, active)
		if err != nil {
			return err
		}
		inventory, err := json.Marshal(review)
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
			Operations: []plan.PlannedOperation{{
				ID: "retire", Target: env.Targets[0].Name, Kind: plan.OperationRetire, Summary: "Retire the reviewed workload and owned resources",
				Diff: plan.Diff{Changes: []plan.Change{
					{Path: "deployment.active", From: string(cmd.DeploymentID), To: "retired"},
					{Path: manifestChecksumPath, From: active.Desired.Checksum},
					{Path: "target.kubernetes.retirement", From: string(inventory), To: "remove reviewed resources"},
				}},
			}},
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
