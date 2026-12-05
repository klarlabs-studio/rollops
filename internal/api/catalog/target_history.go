package catalog

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store"
)

// ListTargetHistory reads authorized transitions for a target or original rollout.
func (s *Service) ListTargetHistory(ctx context.Context, req *pb.ListTargetHistoryRequest) (*pb.ListTargetHistoryResponse, error) {
	history, err := s.historySelection(ctx, req.GetTargetRef(), req.GetRolloutId())
	if err != nil {
		return nil, err
	}
	records, next, err := listPage(history, req.GetPage(),
		func(record rollout.RolloutRecord) string { return strconv.FormatInt(record.Sequence, 10) }, targetHistoryView)
	return &pb.ListTargetHistoryResponse{Records: records, NextPageToken: next}, err
}

func (s *Service) historySelection(ctx context.Context, ref, id string) ([]rollout.RolloutRecord, error) {
	if id == "" {
		return s.targetHistory(ctx, ref)
	}
	if len(id) > 256 || strings.TrimSpace(id) != id {
		return nil, errInvalid
	}
	if _, err := identity.ParsePlanID(id); err == nil {
		return nil, errInvalid
	}
	if _, err := identity.ParseDeploymentID(id); err == nil {
		return nil, errInvalid
	}
	if principal(caller(ctx)).Validate() != nil {
		return nil, ErrUnauthenticated
	}
	current, err := s.engine.Status(ctx, id)
	if err != nil {
		return nil, err
	}
	if ref != "" && ref != current.TargetRef {
		return nil, store.ErrNotFound
	}
	if err := s.permit(ctx, security.PermStatus, security.Scope{TargetRef: current.TargetRef}); err != nil {
		// Treat access to an unknown rollout and to an inaccessible one alike.
		return nil, store.ErrNotFound
	}
	history, err := s.engine.History(ctx, current.TargetRef)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(history, func(record rollout.RolloutRecord) bool {
		return record.RolloutID != id
	}), nil
}

// TargetActivity supplies the full dashboard timeline using the same scope and
// redacted projection as the paginated catalog query.
func (s *Service) TargetActivity(ctx context.Context, ref string) ([]*pb.TargetHistoryRecord, error) {
	history, err := s.targetHistory(ctx, ref)
	if err != nil {
		return nil, err
	}
	return convert(history, targetHistoryView), nil
}

func (s *Service) targetHistory(ctx context.Context, ref string) ([]rollout.RolloutRecord, error) {
	if strings.TrimSpace(ref) == "" {
		return nil, errInvalid
	}
	targetGrant := s.permit(ctx, security.PermStatus, security.Scope{TargetRef: ref})
	if errors.Is(targetGrant, ErrUnauthenticated) {
		return nil, targetGrant
	}
	history, err := s.engine.History(ctx, ref)
	if err != nil || targetGrant == nil {
		return history, err
	}

	// Pre-cutover records only carry a target ref. Typed records can also be
	// visible through their reviewed environment binding.
	allowed := make(map[identity.PlanID]bool)
	visible := make([]rollout.RolloutRecord, 0, len(history))
	for _, record := range history {
		id, err := identity.ParsePlanID(record.RolloutID)
		if err != nil {
			continue
		}
		ok, seen := allowed[id]
		if !seen {
			ok, err = s.targetActivityVisible(ctx, id, ref)
			if err != nil {
				return nil, err
			}
			allowed[id] = ok
		}
		if ok {
			visible = append(visible, record)
		}
	}
	if len(visible) == 0 {
		return nil, targetGrant
	}
	return visible, nil
}

func (s *Service) targetActivityVisible(ctx context.Context, id identity.PlanID, ref string) (bool, error) {
	p, err := s.repos.Plans().Get(ctx, id)
	if errors.Is(err, port.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	scope, err := s.planScope(ctx, p, ref)
	if err != nil {
		return false, err
	}
	return s.permit(ctx, security.PermStatus, scope) == nil, nil
}

func targetHistoryView(record rollout.RolloutRecord) *pb.TargetHistoryRecord {
	out := &pb.TargetHistoryRecord{Phase: string(record.Phase), TargetRef: record.TargetRef,
		Actor: principalView(principal(record.Initiator)), At: stamp(record.At)}
	deployment, err := identity.DeploymentIDForPlan(identity.PlanID(record.RolloutID))
	if err == nil {
		out.DeploymentId = string(deployment)
	} else {
		out.RolloutId = record.RolloutID
	}
	return out
}
