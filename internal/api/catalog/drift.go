package catalog

import (
	"cmp"
	"context"
	"slices"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/security"
)

// ListTargetDrift reads the fleet's recorded fingerprint comparisons.
func (s *Service) ListTargetDrift(ctx context.Context, req *pb.ListTargetDriftRequest) (*pb.ListTargetDriftResponse, error) {
	if err := s.permit(ctx, security.PermStatus, security.Scope{}); err != nil {
		return nil, err
	}
	items, err := s.engine.DriftReport(ctx)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(items, func(a, b engine.DriftItem) int { return cmp.Compare(a.TargetRef, b.TargetRef) })
	rows, next, err := listPage(items, req.GetPage(), func(v engine.DriftItem) string { return v.TargetRef }, targetDriftView)
	if err != nil {
		return nil, err
	}
	return &pb.ListTargetDriftResponse{Targets: rows, NextPageToken: next}, nil
}

func targetDriftView(item engine.DriftItem) *pb.TargetDrift {
	row := &pb.TargetDrift{
		TargetRef: item.TargetRef, Phase: string(item.Phase), Drifted: item.Drifted, Observation: string(item.Observation),
		DesiredFingerprintDigest: driftFingerprintDigest(item.Desired), ObservedFingerprintDigest: driftFingerprintDigest(item.Observed),
	}
	if id, err := identity.DeploymentIDForPlan(identity.PlanID(item.RolloutID)); err == nil {
		row.DeploymentId = string(id)
	} else {
		row.RolloutId = item.RolloutID
	}
	return row
}

func driftFingerprintDigest(value string) string {
	if value == "" {
		return ""
	}
	return digest.Of([]byte(value)).String()
}
