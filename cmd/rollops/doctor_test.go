package main

import (
	"net"
	"path/filepath"
	"testing"

	"go.klarlabs.de/rollops/internal/api"
	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/grpcapi"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	"go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/version"
)

func TestDoctorUsesV1DaemonAuthentication(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "rollops.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	eng := engine.New(db, target.Builtin())
	policy := security.NewPolicy()
	service := catalogapi.New(t.Context(), eng, db, policy)
	t.Cleanup(service.Wait)
	bootstrap := api.TokenAuth{"bootstrap": {Kind: "human", Name: "admin"}}
	v1Only := api.TokenAuth{"v1-token": {Kind: "human", Name: "operator"}}
	server := grpcapi.NewGRPCServer(grpcapi.New(eng, bootstrap, policy).WithCatalog(service, api.ChainAuth{bootstrap, v1Only}))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	go func() { _ = server.Serve(listener) }()

	for _, token := range []string{"bootstrap", "v1-token"} {
		if got, err := probeDaemon(t.Context(), listener.Addr().String(), token); err != nil || got != version.Version {
			t.Errorf("doctor with %s credentials returned version %q, error %v", token, got, err)
		}
	}
	if _, err := probeDaemon(t.Context(), listener.Addr().String(), "invalid"); err == nil || err.Error() != "unauthorized token" {
		t.Fatalf("doctor with invalid credentials returned %v", err)
	}
}
