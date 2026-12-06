package v1grpc_test

import (
	"context"
	"reflect"
	"testing"

	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

type retiringTarget struct {
	bare
	review targetv1.RetirementReview
	calls  chan targetv1.RetirementRequest
}

func (f *retiringTarget) Capabilities(context.Context) (targetv1.Capabilities, error) {
	return targetv1.Capabilities{Retirement: true}, nil
}

func (f *retiringTarget) ReviewRetirement(context.Context, targetv1.DesiredState) (targetv1.RetirementReview, error) {
	return f.review, nil
}

func (f *retiringTarget) Retire(_ context.Context, req targetv1.RetirementRequest) error {
	f.calls <- req
	return nil
}

func TestReviewedRetirementRoundTrip(t *testing.T) {
	driver := &retiringTarget{
		review: targetv1.RetirementReview{
			Present: []targetv1.ReviewedRetirementResource{{
				Object: targetv1.RetirementResource{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "shop", Name: "api"},
				UID:    "uid", ResourceVersion: "11",
			}},
			Absent:   []targetv1.RetirementResource{{APIVersion: "v1", Kind: "Service", Namespace: "shop", Name: "api"}},
			Retained: []targetv1.RetirementResource{{APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: "shop", Name: "data"}},
		},
		calls: make(chan targetv1.RetirementRequest, 1),
	}
	client := dial(t, driver)
	ctx := t.Context()
	caps, err := client.Capabilities(ctx)
	if err != nil || !caps.Has(targetv1.CapabilityRetirement) {
		t.Fatalf("retirement capability = %+v, %v", caps, err)
	}
	desired := targetv1.DesiredState{Kind: "kubernetes", Rendered: []byte("rendered"), Checksum: "manifest"}
	bound := targetv1.NewNarrowedBound(client, targetv1.Capabilities{}, caps)
	if err := bound.Retire(ctx, targetv1.RetirementRequest{Desired: desired, Approved: driver.review}); !targetv1.IsUnsupported(err) {
		t.Fatalf("plugin ceiling permitted unapproved capability: %v", err)
	}
	reviewer := client.(targetv1.Retirer)
	review, err := reviewer.ReviewRetirement(ctx, desired)
	if err != nil || !reflect.DeepEqual(review, driver.review) {
		t.Fatalf("review = %+v, %v", review, err)
	}
	if err := reviewer.Retire(ctx, targetv1.RetirementRequest{Desired: desired}); targetv1.KindOf(err) != targetv1.KindInvalid {
		t.Fatalf("wire accepted missing review: %v", err)
	}
	req := targetv1.RetirementRequest{Desired: desired, Approved: review}
	if err := reviewer.Retire(ctx, req); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-driver.calls:
		if !reflect.DeepEqual(got, req) {
			t.Fatalf("driver received %+v, want %+v", got, req)
		}
	default:
		t.Fatal("approved retirement was never sent to the driver")
	}
}

func TestUnsupportedRetirementIsReportedByTheWire(t *testing.T) {
	client := dial(t, &bare{}).(targetv1.Retirer)
	_, err := client.ReviewRetirement(t.Context(), targetv1.DesiredState{})
	if !targetv1.IsUnsupported(err) {
		t.Fatalf("unsupported review returned %v", err)
	}
	if err := client.Retire(t.Context(), targetv1.RetirementRequest{}); !targetv1.IsUnsupported(err) {
		t.Fatalf("unsupported retirement returned %v", err)
	}
}
