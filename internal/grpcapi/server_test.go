package grpcapi

import (
	"net"
	"testing"

	"google.golang.org/grpc"
)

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
