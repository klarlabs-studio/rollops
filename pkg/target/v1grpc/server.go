// Package v1grpc carries the pkg/target/v1 contract over the
// rollops.target.v1.Target service: NewServer presents a target to a host,
// NewClient presents a host's view of a remote one (ADR-0006).
//
// Both halves exist so that the same contract value behaves the same whether
// the target is linked in or is a subprocess. That is what the capability
// model rests on — a host cannot ask a subprocess which Go interfaces it
// implements, so the answer has to come from Capabilities either way, and the
// client below satisfies every optional subinterface precisely so that
// asserting one tells a caller nothing.
package v1grpc

import (
	"context"

	pb "go.klarlabs.de/rollops/pkg/target/rollopstargetv1"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// Server serves one target. It is the plugin side of the wire.
type Server struct {
	pb.UnimplementedTargetServer
	inner targetv1.Target
}

// NewServer wraps t for serving. The optional capabilities are resolved by
// asserting t — the one place that is still correct, because this code and t
// are in the same process. A target that does not implement one answers
// unsupported rather than going missing, which is what lets the host treat
// every method as present.
func NewServer(t targetv1.Target) *Server { return &Server{inner: t} }

func (s *Server) GetCapabilities(ctx context.Context, _ *pb.GetCapabilitiesRequest) (*pb.GetCapabilitiesResponse, error) {
	caps, err := s.inner.Capabilities(ctx)
	if err != nil {
		return nil, toStatus(err)
	}
	names := caps.Names()
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, string(n))
	}
	return &pb.GetCapabilitiesResponse{Capabilities: out}, nil
}

func (s *Server) Inspect(ctx context.Context, req *pb.InspectRequest) (*pb.InspectResponse, error) {
	state, err := s.inner.Inspect(ctx, targetv1.InspectRequest{FingerprintOnly: req.GetFingerprintOnly()})
	if err != nil {
		return nil, toStatus(err)
	}
	res := make([]*pb.Resource, 0, len(state.Resources))
	for _, r := range state.Resources {
		res = append(res, &pb.Resource{
			Kind:      r.Kind,
			Name:      r.Name,
			Namespace: r.Namespace,
			Status:    r.Status,
			Parent:    r.Parent,
		})
	}
	return &pb.InspectResponse{
		Fingerprint: state.Fingerprint,
		Resources:   res,
		Meta:        state.Meta,
	}, nil
}

func (s *Server) Plan(ctx context.Context, req *pb.PlanRequest) (*pb.PlanResponse, error) {
	plan := targetv1.PlanRequest{Desired: desiredFromWire(req.GetDesired()), Mode: targetv1.PlanMode(req.GetMode())}
	if err := plan.Validate(); err != nil {
		return nil, toStatus(err)
	}
	res, err := s.inner.Plan(ctx, plan)
	if err != nil {
		return nil, toStatus(err)
	}
	return &pb.PlanResponse{
		Changes:          res.Changes,
		Diff:             res.Diff,
		Rendered:         res.Rendered,
		Blockers:         res.Blockers,
		RenderedChecksum: res.RenderedChecksum,
	}, nil
}

func (s *Server) Apply(ctx context.Context, req *pb.ApplyRequest) (*pb.ApplyResponse, error) {
	if err := targetv1.Abandoned(ctx, "Apply"); err != nil {
		return nil, toStatus(err)
	}
	apply := targetv1.ApplyRequest{
		Desired: desiredFromWire(req.GetDesired()), IdempotencyKey: req.GetIdempotencyKey(),
	}
	if err := apply.Validate(); err != nil {
		return nil, toStatus(err)
	}
	res, err := s.inner.Apply(ctx, apply)
	if err != nil {
		return nil, toStatus(err)
	}
	return &pb.ApplyResponse{Changed: res.Changed, Detail: res.Detail, Handle: res.Handle}, nil
}

func (s *Server) Observe(ctx context.Context, req *pb.ObserveRequest) (*pb.ObserveResponse, error) {
	obs, err := s.inner.Observe(ctx, targetv1.ObserveRequest{Handle: req.GetHandle(), HealthOnly: req.GetHealthOnly()})
	if err != nil {
		return nil, toStatus(err)
	}
	return &pb.ObserveResponse{
		Fingerprint: obs.Fingerprint,
		Health: &pb.HealthStatus{
			State:  healthToWire(obs.Health.State),
			Reason: obs.Health.Reason,
		},
		Meta: obs.Meta,
	}, nil
}

func (s *Server) Rollback(ctx context.Context, req *pb.RollbackRequest) (*pb.RollbackResponse, error) {
	res, err := s.inner.Rollback(ctx, targetv1.RollbackRequest{Handle: req.GetHandle()})
	if err != nil {
		return nil, toStatus(err)
	}
	return &pb.RollbackResponse{Changed: res.Changed, Detail: res.Detail}, nil
}

func (s *Server) Promote(ctx context.Context, req *pb.PromoteRequest) (*pb.PromoteResponse, error) {
	impl, ok := s.inner.(targetv1.Promoter)
	if !ok {
		return nil, toStatus(targetv1.Unsupported("Promote", targetv1.CapabilityProgressiveDelivery))
	}
	res, err := impl.Promote(ctx, targetv1.PromoteRequest{Handle: req.GetHandle()})
	if err != nil {
		return nil, toStatus(err)
	}
	return &pb.PromoteResponse{Detail: res.Detail}, nil
}

func (s *Server) DetectDrift(ctx context.Context, req *pb.DetectDriftRequest) (*pb.DetectDriftResponse, error) {
	impl, ok := s.inner.(targetv1.Drifter)
	if !ok {
		return nil, toStatus(targetv1.Unsupported("DetectDrift", targetv1.CapabilityDriftDetection))
	}
	res, err := impl.DetectDrift(ctx, targetv1.DriftRequest{Desired: desiredFromWire(req.GetDesired())})
	if err != nil {
		return nil, toStatus(err)
	}
	return &pb.DetectDriftResponse{Drifted: res.Drifted, Detail: res.Detail}, nil
}

func (s *Server) Prune(ctx context.Context, _ *pb.PruneRequest) (*pb.PruneResponse, error) {
	impl, ok := s.inner.(targetv1.Pruner)
	if !ok {
		return nil, toStatus(targetv1.Unsupported("Prune", targetv1.CapabilityPrune))
	}
	res, err := impl.Prune(ctx, targetv1.PruneRequest{})
	if err != nil {
		return nil, toStatus(err)
	}
	return &pb.PruneResponse{Removed: int32(res.Removed)}, nil //nolint:gosec // a prune count does not exceed int32
}

func desiredToWire(d targetv1.DesiredState) *pb.DesiredState {
	return &pb.DesiredState{
		Kind:     d.Kind,
		Spec:     d.Spec,
		Checksum: d.Checksum,
		Labels:   d.Labels,
		Rendered: d.Rendered,
	}
}

func desiredFromWire(d *pb.DesiredState) targetv1.DesiredState {
	return targetv1.DesiredState{
		Kind:     d.GetKind(),
		Spec:     d.GetSpec(),
		Checksum: d.GetChecksum(),
		Labels:   d.GetLabels(),
		Rendered: d.GetRendered(),
	}
}

func healthToWire(s targetv1.HealthState) pb.HealthState {
	switch s {
	case targetv1.HealthHealthy:
		return pb.HealthState_HEALTH_STATE_HEALTHY
	case targetv1.HealthDegraded:
		return pb.HealthState_HEALTH_STATE_DEGRADED
	case targetv1.HealthUnhealthy:
		return pb.HealthState_HEALTH_STATE_UNHEALTHY
	case targetv1.HealthUnknown:
		return pb.HealthState_HEALTH_STATE_UNSPECIFIED
	}
	return pb.HealthState_HEALTH_STATE_UNSPECIFIED
}

func healthFromWire(s pb.HealthState) targetv1.HealthState {
	switch s {
	case pb.HealthState_HEALTH_STATE_HEALTHY:
		return targetv1.HealthHealthy
	case pb.HealthState_HEALTH_STATE_DEGRADED:
		return targetv1.HealthDegraded
	case pb.HealthState_HEALTH_STATE_UNHEALTHY:
		return targetv1.HealthUnhealthy
	case pb.HealthState_HEALTH_STATE_UNSPECIFIED:
		return targetv1.HealthUnknown
	}
	return targetv1.HealthUnknown
}
