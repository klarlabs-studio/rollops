package grpcapi

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/version"
)

// The daemon runs the rollouts, so a client must be able to tell which daemon
// answered it. Every response carries the daemon's version, including the
// refusals — an Unauthenticated reply is exactly when an operator wants to know
// which daemon is on the other end.
func TestClient_LearnsTheDaemonVersionFromAnyCall(t *testing.T) {
	addr := listenCatalog(t, newTestServer(t))
	c := dialCatalog(t, addr, "t-felix")
	if got, ok := c.DaemonVersion(); ok {
		t.Fatalf("a client that has made no call knows a version: %q", got)
	}
	if _, err := c.Catalog().GetPlan(context.Background(), &pb.GetPlanRequest{Id: missingPlanID}); status.Code(err) != codes.NotFound {
		t.Fatal("expected a not-found error")
	}
	got, ok := c.DaemonVersion()
	if !ok || got != version.Version {
		t.Fatalf("daemon version = %q (announced=%v), want %q", got, ok, version.Version)
	}

	bad := dialCatalog(t, addr, "not-a-token")
	if _, err := bad.Catalog().GetPlan(context.Background(), &pb.GetPlanRequest{Id: missingPlanID}); status.Code(err) != codes.Unauthenticated {
		t.Fatal("expected an unauthenticated error")
	}
	if got, ok := bad.DaemonVersion(); !ok || got != version.Version {
		t.Errorf("a refused call must still name the daemon: %q (%v)", got, ok)
	}
}
