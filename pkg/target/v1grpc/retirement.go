package v1grpc

import (
	"context"

	pb "go.klarlabs.de/rollops/pkg/target/rollopstargetv1"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

var _ targetv1.Retirer = (*Client)(nil)

func (c *Client) ReviewRetirement(ctx context.Context, desired targetv1.DesiredState) (targetv1.RetirementReview, error) {
	out, err := c.remote.ReviewRetirement(ctx, &pb.ReviewRetirementRequest{Desired: desiredToWire(desired)})
	if err != nil {
		return targetv1.RetirementReview{}, fromStatus("ReviewRetirement", err)
	}
	review := retirementReviewFromWire(out)
	return review, review.Validate("ReviewRetirement")
}

func (c *Client) Retire(ctx context.Context, req targetv1.RetirementRequest) error {
	_, err := c.remote.Retire(ctx, &pb.RetirementRequest{
		Desired: desiredToWire(req.Desired), Approved: retirementReviewToWire(req.Approved),
	})
	return fromStatus("Retire", err)
}

func (s *Server) ReviewRetirement(ctx context.Context, req *pb.ReviewRetirementRequest) (*pb.RetirementReview, error) {
	caps, err := s.inner.Capabilities(ctx)
	if err != nil {
		return nil, toStatus(err)
	}
	review, err := targetv1.NewBound(s.inner, caps).ReviewRetirement(ctx, desiredFromWire(req.GetDesired()))
	if err != nil {
		return nil, toStatus(err)
	}
	return retirementReviewToWire(review), nil
}

func (s *Server) Retire(ctx context.Context, req *pb.RetirementRequest) (*pb.RetirementResponse, error) {
	caps, err := s.inner.Capabilities(ctx)
	if err != nil {
		return nil, toStatus(err)
	}
	err = targetv1.NewBound(s.inner, caps).Retire(ctx, targetv1.RetirementRequest{
		Desired: desiredFromWire(req.GetDesired()), Approved: retirementReviewFromWire(req.GetApproved()),
	})
	if err != nil {
		return nil, toStatus(err)
	}
	return &pb.RetirementResponse{}, nil
}

func retirementReviewToWire(review targetv1.RetirementReview) *pb.RetirementReview {
	out := &pb.RetirementReview{}
	for _, entry := range review.Present {
		out.Present = append(out.Present, &pb.ReviewedRetirementResource{
			Object: retirementResourceToWire(entry.Object), Uid: entry.UID, ResourceVersion: entry.ResourceVersion,
		})
	}
	for _, ref := range review.Absent {
		out.Absent = append(out.Absent, retirementResourceToWire(ref))
	}
	for _, ref := range review.Retained {
		out.Retained = append(out.Retained, retirementResourceToWire(ref))
	}
	return out
}

func retirementReviewFromWire(review *pb.RetirementReview) targetv1.RetirementReview {
	var out targetv1.RetirementReview
	for _, entry := range review.GetPresent() {
		out.Present = append(out.Present, targetv1.ReviewedRetirementResource{
			Object: retirementResourceFromWire(entry.GetObject()), UID: entry.GetUid(), ResourceVersion: entry.GetResourceVersion(),
		})
	}
	for _, ref := range review.GetAbsent() {
		out.Absent = append(out.Absent, retirementResourceFromWire(ref))
	}
	for _, ref := range review.GetRetained() {
		out.Retained = append(out.Retained, retirementResourceFromWire(ref))
	}
	return out
}

func retirementResourceToWire(ref targetv1.RetirementResource) *pb.RetirementResource {
	return &pb.RetirementResource{ApiVersion: ref.APIVersion, Kind: ref.Kind, Namespace: ref.Namespace, Name: ref.Name}
}

func retirementResourceFromWire(ref *pb.RetirementResource) targetv1.RetirementResource {
	return targetv1.RetirementResource{APIVersion: ref.GetApiVersion(), Kind: ref.GetKind(), Namespace: ref.GetNamespace(), Name: ref.GetName()}
}
