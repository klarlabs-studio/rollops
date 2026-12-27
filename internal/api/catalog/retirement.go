package catalog

import (
	"context"
	"time"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/security"
)

// CreateRetirementPlan observes a promoted deployment through scoped retirement authority.
func (s *Service) CreateRetirementPlan(ctx context.Context, req *pb.CreateRetirementPlanRequest) (*pb.Plan, error) {
	id, err := parseID(req.GetDeploymentId(), identity.ParseDeploymentID)
	if err != nil {
		return nil, err
	}
	var supersedes identity.PlanID
	if raw := req.GetSupersedesPlanId(); raw != "" {
		supersedes, err = parseID(raw, identity.ParsePlanID)
		if err != nil {
			return nil, err
		}
	}
	if _, _, err := s.getDeployment(ctx, string(id), security.PermRetire); err != nil {
		return nil, err
	}
	return replay(ctx, s, "CreateRetirementPlan", req.GetIdempotencyKey(), fingerprint(string(id), string(supersedes)), false,
		func(ctx context.Context) (keyedResult[*pb.Plan], error) {
			p, err := s.deploy.PlanRetirement(ctx, deploy.RetirementCommand{
				DeploymentID: id, Supersedes: supersedes, Actor: principal(caller(ctx)), Lifetime: 30 * time.Minute,
			}, s.targetAuthorization(ctx, security.PermRetire))
			return keyedResult[*pb.Plan]{string(p.ID), planView(p)}, err
		}, func(ctx context.Context, result string) (*pb.Plan, error) {
			p, err := s.authorizedPlan(ctx, identity.PlanID(result), security.PermRetire)
			return planView(p), err
		})
}

// ExecuteRetirement executes or resumes a plan with the same hash and intent.
func (s *Service) ExecuteRetirement(ctx context.Context, req *pb.ExecuteRetirementRequest) (*pb.Retirement, error) {
	id, err := parseID(req.GetPlanId(), identity.ParsePlanID)
	if err != nil {
		return nil, err
	}
	hash, err := parseDigest(req.GetPlanHash())
	if err != nil {
		return nil, err
	}
	if _, err := s.authorizedPlan(ctx, id, security.PermRetire); err != nil {
		return nil, err
	}
	receipt, err := s.deploy.ExecuteRetirement(ctx, deploy.RetirementAdmission{
		PlanID: id, Hash: hash, Actor: principal(caller(ctx)),
	}, s.targetAuthorization(ctx, security.PermRetire))
	if err != nil {
		return nil, err
	}
	return retirementView(receipt, plan.OperationRetire)
}

// CreateRelinquishmentPlan reviews ending management of a promoted
// deployment's target without deleting anything (#417). It needs the same
// scoped permission as retirement; the policy tells the two apart.
func (s *Service) CreateRelinquishmentPlan(ctx context.Context, req *pb.CreateRelinquishmentPlanRequest) (*pb.Plan, error) {
	id, err := parseID(req.GetDeploymentId(), identity.ParseDeploymentID)
	if err != nil {
		return nil, err
	}
	if _, _, err := s.getDeployment(ctx, string(id), security.PermRetire); err != nil {
		return nil, err
	}
	return replay(ctx, s, "CreateRelinquishmentPlan", req.GetIdempotencyKey(), fingerprint(string(id)), false,
		func(ctx context.Context) (keyedResult[*pb.Plan], error) {
			p, err := s.deploy.PlanRelinquishment(ctx, deploy.RetirementCommand{
				DeploymentID: id, Actor: principal(caller(ctx)), Lifetime: 30 * time.Minute,
			}, s.targetAuthorization(ctx, security.PermRetire))
			return keyedResult[*pb.Plan]{string(p.ID), planView(p)}, err
		}, func(ctx context.Context, result string) (*pb.Plan, error) {
			p, err := s.authorizedPlan(ctx, identity.PlanID(result), security.PermRetire)
			return planView(p), err
		})
}

// ExecuteRelinquishment admits the exact approved relinquishment plan. A
// second call for a completed plan returns the same receipt.
func (s *Service) ExecuteRelinquishment(ctx context.Context, req *pb.ExecuteRelinquishmentRequest) (*pb.Retirement, error) {
	id, err := parseID(req.GetPlanId(), identity.ParsePlanID)
	if err != nil {
		return nil, err
	}
	hash, err := parseDigest(req.GetPlanHash())
	if err != nil {
		return nil, err
	}
	if _, err := s.authorizedPlan(ctx, id, security.PermRetire); err != nil {
		return nil, err
	}
	receipt, err := s.deploy.ExecuteRelinquishment(ctx, deploy.RetirementAdmission{
		PlanID: id, Hash: hash, Actor: principal(caller(ctx)),
	}, s.targetAuthorization(ctx, security.PermRetire))
	if err != nil {
		return nil, err
	}
	return retirementView(receipt, plan.OperationRelinquish)
}

// GetRetirement reads the receipt using the original target's scope.
func (s *Service) GetRetirement(ctx context.Context, req *pb.GetRetirementRequest) (*pb.Retirement, error) {
	id, err := parseID(req.GetPlanId(), identity.ParsePlanID)
	if err != nil {
		return nil, err
	}
	db, ok := s.repos.(interface {
		Retirements() port.RetirementRepository
	})
	if !ok {
		return nil, deploy.ErrUnsupportedPlan
	}
	receipt, err := db.Retirements().Get(ctx, id)
	if err != nil {
		return nil, err
	}
	p, err := s.repos.Plans().Get(ctx, id)
	if err != nil {
		return nil, err
	}
	scope, err := s.planScope(ctx, p, receipt.TargetRef)
	if err != nil {
		return nil, err
	}
	if err := s.permit(ctx, security.PermStatus, scope); err != nil {
		return nil, err
	}
	ending := plan.OperationRetire
	if len(p.Operations) == 1 {
		ending = p.Operations[0].Kind
	}
	return retirementView(receipt, ending)
}

func retirementView(r deployment.RetirementIntent, ending plan.OperationKind) (*pb.Retirement, error) {
	deploymentID, err := identity.DeploymentIDForPlan(r.PreviousPlanID)
	if err != nil {
		return nil, err
	}
	return &pb.Retirement{
		PlanId: string(r.PlanID), PlanHash: r.Hash.String(), DeploymentId: string(deploymentID),
		TargetRef: r.TargetRef, SupersedesPlanId: string(r.Supersedes), AdmittedAt: stamp(r.AdmittedAt), CompletedAt: stamp(r.CompletedAt),
		Ending: string(ending),
	}, nil
}
