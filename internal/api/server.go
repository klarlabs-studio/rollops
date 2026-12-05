// Package api is the daemon's HTTP/JSON network surface. Every mutating or
// sensitive call is authenticated (bearer token by default; TLS/mTLS belongs at
// the daemon or reverse-proxy transport boundary) and authorized through RBAC:
// no anonymous calls, and apply-to-prod is a distinct grant from status.
package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	"go.klarlabs.de/rollops/internal/rollout"
)

// Authenticator resolves a bearer token to an identity.
type Authenticator interface {
	Identify(token string) (rollout.Identity, bool)
}

// TokenAuth is a static token→identity map. Production deployments can replace
// it with mTLS-derived identity or an external IdP.
type TokenAuth map[string]rollout.Identity

// Identify implements Authenticator. It compares the presented token against
// each configured token in constant time (over SHA-256 digests, so token length
// isn't leaked either) rather than via a map lookup, so response timing can't be
// used to recover a valid token. An empty token is always rejected.
func (t TokenAuth) Identify(token string) (rollout.Identity, bool) {
	if token == "" {
		return rollout.Identity{}, false
	}
	sum := sha256.Sum256([]byte(token))
	var (
		match rollout.Identity
		found bool
	)
	for known, id := range t {
		knownSum := sha256.Sum256([]byte(known))
		// Compare every entry (no early return) so timing is independent of which
		// token, if any, matched.
		if subtle.ConstantTimeCompare(sum[:], knownSum[:]) == 1 {
			match, found = id, true
		}
	}
	return match, found
}

// Handler serves the v1 catalog and the daemon's HTTP health check.
func Handler(service *catalogapi.Service, auth Authenticator) http.Handler {
	identify := func(r *http.Request) (rollout.Identity, bool) {
		token := bearer(r)
		if token == "" {
			return rollout.Identity{}, false
		}
		return auth.Identify(token)
	}
	fallback := http.NewServeMux()
	fallback.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	fallback.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := identify(r); !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("{\"error\":\"unauthorized\"}\n"))
			return
		}
		http.NotFound(w, r)
	})
	return service.HTTP(fallback, identify)
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	return ""
}
