package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/api"
	"go.klarlabs.de/rollops/internal/api/catalog"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/servertls"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	"go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/ui"
)

func TestIsLoopbackAddr(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:8080", true},
		{"localhost:8080", true},
		{"[::1]:8080", true},
		{":8080", false}, // bare port binds all interfaces
		{"0.0.0.0:8080", false},
		{"192.168.1.10:8080", false},
		{"example.com:8080", false},
		{"127.0.0.1", true}, // no port
	}
	for _, c := range cases {
		if got := isLoopbackAddr(c.addr); got != c.want {
			t.Errorf("isLoopbackAddr(%q) = %v, want %v", c.addr, got, c.want)
		}
	}
}

func TestEnsureTransportSecure(t *testing.T) {
	// Loopback is always allowed, TLS or not (same-host proxy / in-pod mesh hop).
	if err := ensureTransportSecure("127.0.0.1:8080", "HTTP", nil); err != nil {
		t.Errorf("loopback plaintext should be allowed: %v", err)
	}
	// Non-loopback without TLS fails closed — no override.
	if err := ensureTransportSecure(":8080", "HTTP", nil); err == nil {
		t.Error("non-loopback without TLS must be refused")
	}
	// Non-loopback WITH TLS configured is allowed.
	tlsCfg := &servertls.Config{}
	if err := ensureTransportSecure(":8080", "HTTP", tlsCfg); err != nil {
		t.Errorf("non-loopback with TLS should be allowed: %v", err)
	}
}

// The console receives the identity of the bearer-authenticated operator.
func TestUIAuth_InjectsRealIdentityForRBAC(t *testing.T) {
	t.Setenv("ROLLOPS_UI_PASSWORD", "")

	db, err := sqlite.Open(filepath.Join(t.TempDir(), "rollops.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	eng := engine.New(db, target.Builtin(), engine.WithGuardrails(&security.Guardrails{Freeze: security.NewFreeze()}))
	pol := security.LocalRBACPolicy()
	pol.Bind("human:ada", security.RoleAdmin)
	service := catalog.New(t.Context(), eng, db, pol)
	bearer := api.TokenAuth{
		"ada-token":    {Kind: "human", Name: "ada"},
		"viewer-token": {Kind: "human", Name: "viewer"},
	}
	h := uiAuth(ui.New(eng, ui.WithPolicy(pol), ui.WithCatalog(service)).Handler(), bearer)
	for _, tt := range []struct {
		token  string
		status int
	}{
		{"viewer-token", http.StatusForbidden},
		{"ada-token", http.StatusOK},
	} {
		req := httptest.NewRequest("POST", "/ui/api/freeze", strings.NewReader(`{"active":true,"reason":"incident"}`))
		req.Header.Set("Authorization", "Bearer "+tt.token)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != tt.status {
			t.Fatalf("freeze = %d, want %d: %s", rr.Code, tt.status, rr.Body)
		}
	}
	state, err := db.LoadFreeze(t.Context())
	if err != nil || !state.Active || state.By.Name != "ada" {
		t.Fatalf("freeze state = %+v, %v, want the authenticated operator", state, err)
	}
}
