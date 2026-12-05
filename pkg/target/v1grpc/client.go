package v1grpc

import (
	"context"

	pb "go.klarlabs.de/rollops/pkg/target/rollopstargetv1"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// Client is the host's view of a remote target. It implements every optional
// subinterface unconditionally, which is the point rather than an oversight:
// asserting one must tell a caller nothing, so that the only way to learn what
// the target can do is to ask.
type Client struct {
	remote pb.TargetClient
	meta   targetv1.Metadata
}

var (
	_ targetv1.Target   = (*Client)(nil)
	_ targetv1.Promoter = (*Client)(nil)
	_ targetv1.Drifter  = (*Client)(nil)
	_ targetv1.Pruner   = (*Client)(nil)
)

// NewClient wraps a connected target service. The metadata is supplied by the
// host because a plugin does not know how it was named in configuration — it
// knows how to act on its substrate and nothing about the deployment that
// reached for it.
func NewClient(remote pb.TargetClient, meta targetv1.Metadata) *Client {
	return &Client{remote: remote, meta: meta}
}

// Metadata identifies the target. It is local: no call, nothing that can fail.
func (c *Client) Metadata() targetv1.Metadata { return c.meta }

// Capabilities asks the target what it can do. Names this host does not know
// are ignored rather than refused, so a plugin may gain a capability in a patch
// release without breaking every host older than it.
func (c *Client) Capabilities(ctx context.Context) (targetv1.Capabilities, error) {
	res, err := c.remote.GetCapabilities(ctx, &pb.GetCapabilitiesRequest{})
	if err != nil {
		return targetv1.Capabilities{}, fromStatus("Capabilities", err)
	}
	caps, _ := targetv1.ParseCapabilities(res.GetCapabilities())
	return caps, nil
}

func (c *Client) Inspect(ctx context.Context, req targetv1.InspectRequest) (targetv1.ObservedState, error) {
	res, err := c.remote.Inspect(ctx, &pb.InspectRequest{FingerprintOnly: req.FingerprintOnly})
	if err != nil {
		return targetv1.ObservedState{}, fromStatus("Inspect", err)
	}
	state := targetv1.ObservedState{Fingerprint: res.GetFingerprint(), Meta: res.GetMeta()}
	for _, r := range res.GetResources() {
		state.Resources = append(state.Resources, targetv1.Resource{
			Kind:      r.GetKind(),
			Name:      r.GetName(),
			Namespace: r.GetNamespace(),
			Status:    r.GetStatus(),
			Parent:    r.GetParent(),
		})
	}
	return state, nil
}

func (c *Client) Plan(ctx context.Context, req targetv1.PlanRequest) (targetv1.PlanResult, error) {
	if err := req.Validate(); err != nil {
		return targetv1.PlanResult{}, err
	}
	res, err := c.remote.Plan(ctx, &pb.PlanRequest{Desired: desiredToWire(req.Desired), Mode: pb.PlanMode(req.Mode)})
	if err != nil {
		return targetv1.PlanResult{}, fromStatus("Plan", err)
	}
	return targetv1.PlanResult{
		Changes:          res.GetChanges(),
		Diff:             res.GetDiff(),
		Rendered:         res.GetRendered(),
		Blockers:         res.GetBlockers(),
		RenderedChecksum: res.GetRenderedChecksum(),
	}, nil
}

func (c *Client) Apply(ctx context.Context, req targetv1.ApplyRequest) (targetv1.ApplyResult, error) {
	if err := targetv1.Abandoned(ctx, "Apply"); err != nil {
		return targetv1.ApplyResult{}, err
	}
	if err := req.Validate(); err != nil {
		return targetv1.ApplyResult{}, err
	}
	res, err := c.remote.Apply(ctx, &pb.ApplyRequest{
		Desired:        desiredToWire(req.Desired),
		IdempotencyKey: req.IdempotencyKey,
	})
	if err != nil {
		return targetv1.ApplyResult{}, fromStatus("Apply", err)
	}
	return targetv1.ApplyResult{
		Changed: res.GetChanged(),
		Detail:  res.GetDetail(),
		Handle:  res.GetHandle(),
	}, nil
}

func (c *Client) Observe(ctx context.Context, req targetv1.ObserveRequest) (targetv1.Observation, error) {
	res, err := c.remote.Observe(ctx, &pb.ObserveRequest{Handle: req.Handle, HealthOnly: req.HealthOnly})
	if err != nil {
		return targetv1.Observation{}, fromStatus("Observe", err)
	}
	return targetv1.Observation{
		Fingerprint: res.GetFingerprint(),
		Health: targetv1.HealthStatus{
			State:  healthFromWire(res.GetHealth().GetState()),
			Reason: res.GetHealth().GetReason(),
		},
		Meta: res.GetMeta(),
	}, nil
}

func (c *Client) Rollback(ctx context.Context, req targetv1.RollbackRequest) (targetv1.RollbackResult, error) {
	res, err := c.remote.Rollback(ctx, &pb.RollbackRequest{Handle: req.Handle})
	if err != nil {
		return targetv1.RollbackResult{}, fromStatus("Rollback", err)
	}
	return targetv1.RollbackResult{Changed: res.GetChanged(), Detail: res.GetDetail()}, nil
}

func (c *Client) Promote(ctx context.Context, req targetv1.PromoteRequest) (targetv1.PromoteResult, error) {
	res, err := c.remote.Promote(ctx, &pb.PromoteRequest{Handle: req.Handle})
	if err != nil {
		return targetv1.PromoteResult{}, fromStatus("Promote", err)
	}
	return targetv1.PromoteResult{Detail: res.GetDetail()}, nil
}

func (c *Client) DetectDrift(ctx context.Context, req targetv1.DriftRequest) (targetv1.DriftResult, error) {
	res, err := c.remote.DetectDrift(ctx, &pb.DetectDriftRequest{Desired: desiredToWire(req.Desired)})
	if err != nil {
		return targetv1.DriftResult{}, fromStatus("DetectDrift", err)
	}
	return targetv1.DriftResult{Drifted: res.GetDrifted(), Detail: res.GetDetail()}, nil
}

func (c *Client) Prune(ctx context.Context, _ targetv1.PruneRequest) (targetv1.PruneResult, error) {
	res, err := c.remote.Prune(ctx, &pb.PruneRequest{})
	if err != nil {
		return targetv1.PruneResult{}, fromStatus("Prune", err)
	}
	return targetv1.PruneResult{Removed: int(res.GetRemoved())}, nil
}
