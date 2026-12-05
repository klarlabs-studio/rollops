package catalog

import (
	"context"
	"slices"
	"strconv"
	"strings"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

// ListTargetHistory reads pre-cutover transitions through the same status policy.
func (s *Service) ListTargetHistory(ctx context.Context, req *pb.ListTargetHistoryRequest) (*pb.ListTargetHistoryResponse, error) {
	ref := req.GetTargetRef()
	if strings.TrimSpace(ref) == "" {
		return nil, errInvalid
	}
	if err := s.permit(ctx, security.PermStatus, security.Scope{TargetRef: ref}); err != nil {
		return nil, err
	}
	history, err := s.engine.History(ctx, ref)
	if err != nil {
		return nil, err
	}
	history = slices.DeleteFunc(history, func(record rollout.RolloutRecord) bool {
		_, err := identity.ParsePlanID(record.RolloutID)
		return err == nil
	})
	records, next, err := listPage(history, req.GetPage(),
		func(record rollout.RolloutRecord) string { return strconv.FormatInt(record.Sequence, 10) },
		func(record rollout.RolloutRecord) *pb.TargetHistoryRecord {
			return &pb.TargetHistoryRecord{RolloutId: record.RolloutID, Phase: string(record.Phase),
				Actor: principalView(principal(record.Initiator)), At: stamp(record.At)}
		})
	return &pb.ListTargetHistoryResponse{Records: records, NextPageToken: next}, err
}
