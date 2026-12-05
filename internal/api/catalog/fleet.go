package catalog

import (
	"context"
	"errors"
	"strings"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

// GetFleetStatus summarizes each visible target's latest visible rollout.
func (s *Service) GetFleetStatus(ctx context.Context, req *pb.GetFleetStatusRequest) (*pb.GetFleetStatusResponse, error) {
	globalGrant := s.permit(ctx, security.PermStatus, security.Scope{})
	if errors.Is(globalGrant, ErrUnauthenticated) {
		return nil, globalGrant
	}
	filter := strings.TrimSpace(req.GetFilter())
	if strings.TrimSuffix(filter, "@") == "" {
		return nil, errInvalid
	}
	report, err := s.engine.FleetStatus(ctx, filter, func(r rollout.Rollout) (bool, error) {
		if globalGrant == nil {
			return true, nil
		}
		if id, err := identity.ParsePlanID(r.ID); err == nil {
			return s.targetActivityVisible(ctx, id, r.TargetRef)
		}
		return s.permit(ctx, security.PermStatus, security.Scope{TargetRef: r.TargetRef}) == nil, nil
	})
	if err != nil {
		return nil, err
	}
	if report.Total == 0 && globalGrant != nil {
		return nil, globalGrant
	}
	rows, next, err := listPage(report.Members, req.GetPage(), func(v engine.FleetMember) string { return v.Target }, fleetTargetView)
	if err != nil {
		return nil, err
	}
	return &pb.GetFleetStatusResponse{
		Name: report.Name, Total: int32(report.Total), Promoted: int32(report.Promoted),
		Active: int32(report.Active), Degraded: int32(report.Degraded), Awaiting: int32(report.Awaiting),
		Members: rows, NextPageToken: next,
	}, nil
}

func fleetTargetView(member engine.FleetMember) *pb.FleetTarget {
	v := &pb.FleetTarget{TargetRef: member.Target, Phase: string(member.Phase)}
	if id, err := identity.DeploymentIDForPlan(identity.PlanID(member.ID)); err == nil {
		v.DeploymentId = string(id)
	} else {
		v.RolloutId = member.ID
	}
	return v
}
