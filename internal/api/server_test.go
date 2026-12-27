package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	"go.klarlabs.de/rollops/internal/target"
)

func newServerWithAuth(t *testing.T, auth Authenticator, configure func(*security.Policy)) http.Handler {
	t.Helper()
	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	policy := security.DefaultRBACPolicy()
	if configure != nil {
		configure(policy)
	}
	eng := engine.New(db, target.NewRegistry())
	service := catalogapi.New(t.Context(), eng, db, policy)
	t.Cleanup(service.Wait) // before db.Close: the service's workers read the store
	return Handler(service, auth)
}

func do(h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestAPI_AnonymousRejected(t *testing.T) {
	h := newServerWithAuth(t, TokenAuth{}, nil)
	if rr := do(h, "GET", "/v1/projects", "", ""); rr.Code != http.StatusUnauthorized {
		t.Errorf("anonymous catalog read = %d, want 401", rr.Code)
	}
}

func TestAPI_Healthz(t *testing.T) {
	h := newServerWithAuth(t, TokenAuth{}, nil)
	if rr := do(h, "GET", "/healthz", "", ""); rr.Code != http.StatusOK {
		t.Errorf("healthz = %d", rr.Code)
	}
}

func TestTokenAuth_Identify(t *testing.T) {
	ta := TokenAuth{
		"tok-felix": {Kind: "human", Name: "felix"},
		"tok-bot":   {Kind: "ci", Name: "bot"},
	}
	if id, ok := ta.Identify("tok-felix"); !ok || id.Name != "felix" {
		t.Errorf("valid token = %+v ok=%v, want felix", id, ok)
	}
	if id, ok := ta.Identify("tok-bot"); !ok || id.Kind != "ci" {
		t.Errorf("valid token = %+v ok=%v, want ci/bot", id, ok)
	}
	// Empty token is always rejected (no accidental match on a zero-length key).
	if _, ok := ta.Identify(""); ok {
		t.Error("empty token must be rejected")
	}
	if _, ok := ta.Identify("tok-unknown"); ok {
		t.Error("unknown token must be rejected")
	}
	// An empty map rejects everything, including the empty token.
	if _, ok := (TokenAuth{}).Identify("anything"); ok {
		t.Error("empty TokenAuth must reject all tokens")
	}
}
