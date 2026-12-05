// Package deploy coordinates deployment planning and execution across callers.
package deploy

import (
	"context"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

// DeploymentService is the application boundary for the existing rollout
// engine. Callers authorize their request before entering this boundary.
type DeploymentService struct {
	Engine       *engine.Engine
	repos        Repositories
	clock        identity.Clock
	ids          identity.Generator
	artifactRoot string
}

// Plan inspects a legacy rollout config without applying it.
func (s DeploymentService) Plan(ctx context.Context, cfg *config.Config) (*engine.Plan, error) {
	return s.Engine.Plan(ctx, cfg)
}

// ApplyConfig runs the existing rollout lifecycle with the exact plan produced
// for this request. A caller that already inspected the plan can pass it in.
func (s DeploymentService) ApplyConfig(ctx context.Context, req engine.ApplyRequest) (*rollout.Rollout, error) {
	ctx = engine.WithRoot(ctx, req.Root)
	if req.ExpectedPlan == nil {
		p, err := s.Engine.PlanWithArtifact(ctx, req.Config, req.StagedArtifact)
		if err != nil {
			return nil, err
		}
		req.ExpectedPlan = p
	}
	req.Planned = true
	req.Risk = engine.RiskFromConfig(req.Config)
	if req.StoredPlanID != "" {
		req.Risk = catalogRisk(req.Config, req.ReviewedDatabase)
	}
	return s.Engine.Apply(ctx, req)
}
