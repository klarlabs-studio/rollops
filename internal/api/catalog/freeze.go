package catalog

import (
	"context"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/security"
)

// SetFreeze sets the global switch under the same authorization policy for
// local commands and remote callers.
func (s *Service) SetFreeze(ctx context.Context, req *pb.SetFreezeRequest) (*pb.FreezeState, error) {
	if err := s.permit(ctx, security.PermFreeze, security.Scope{}); err != nil {
		return nil, err
	}
	if req == nil || req.Active == nil {
		return nil, errInvalid
	}
	active, reason, err := s.engine.Freeze(ctx, req.GetActive(), caller(ctx), req.GetReason())
	if err != nil {
		return nil, err
	}
	return &pb.FreezeState{Active: active, Reason: reason}, nil
}
