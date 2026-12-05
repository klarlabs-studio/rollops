package catalog

import (
	"cmp"
	"context"
	"slices"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

// ListRecentTargetActivity reads saved rollout records, newest update first.
func (s *Service) ListRecentTargetActivity(ctx context.Context, req *pb.ListRecentTargetActivityRequest) (*pb.ListRecentTargetActivityResponse, error) {
	if err := s.permit(ctx, security.PermStatus, security.Scope{}); err != nil {
		return nil, err
	}
	records, err := s.engine.List(ctx, 0)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(records, func(a, b rollout.Rollout) int {
		return cmp.Or(b.UpdatedAt.Compare(a.UpdatedAt), cmp.Compare(a.ID, b.ID))
	})
	rows, next, err := listPage(records, req.GetPage(), func(v rollout.Rollout) string { return v.ID }, recentTargetActivityView)
	if err != nil {
		return nil, err
	}
	return &pb.ListRecentTargetActivityResponse{Records: rows, NextPageToken: next}, nil
}

func recentTargetActivityView(r rollout.Rollout) *pb.RecentTargetActivity {
	row := &pb.RecentTargetActivity{
		TargetRef: r.TargetRef, Phase: string(r.Phase), Initiator: principalView(principal(r.Initiator)),
		UpdatedAt: stamp(r.UpdatedAt), RiskScore: r.RiskScore,
	}
	if id, err := identity.DeploymentIDForPlan(identity.PlanID(r.ID)); err == nil {
		row.DeploymentId = string(id)
	} else {
		row.RolloutId = r.ID
	}
	return row
}
