package grpcapi

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/security"
)

// newCatalogService builds the catalogue API for a test and, when the test
// ends, waits for the work it started before anything the test registered
// earlier, its store included, is closed. rollopsd does the same: its
// lifetime context ends, then it waits, then it closes the store. lifetime
// must end with the test, as t.Context() does.
func newCatalogService(t *testing.T, lifetime context.Context, eng *engine.Engine, repos catalogapi.Repositories, policy *security.Policy) *catalogapi.Service {
	t.Helper()
	service := catalogapi.New(lifetime, eng, repos, policy)
	t.Cleanup(service.Wait)
	return service
}

func listenCatalog(t *testing.T, server *grpc.Server) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().String()
}

func dialCatalog(t *testing.T, addr, token string) *Client {
	t.Helper()
	client, err := Dial(addr, token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}
