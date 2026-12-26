package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/klarlabs-studio/auth-go/adapters/memory"
	"github.com/klarlabs-studio/auth-go/domain"

	"go.klarlabs.de/rollops/internal/api"
	"go.klarlabs.de/rollops/internal/rollout"
)

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
}

// The browser supplies basic-auth credentials only for the document load (often
// via URL userinfo), which the browser does NOT replay on the SPA's fetch()
// calls. The gate therefore mints a session cookie on a successful basic-auth
// hit and accepts that cookie thereafter, so the API stays reachable.
func TestAuthGate_CookieSession(t *testing.T) {
	t.Setenv("ROLLOPS_UI_USER", "admin")
	t.Setenv("ROLLOPS_UI_PASSWORD", "dev")
	t.Setenv("ROLLOPS_UI_SECRET", "test-secret-stable")
	h := basicAuth(okHandler())

	// 1. No credentials → 401 challenge.
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/ui", nil))
	if rr.Code != http.StatusUnauthorized || rr.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("no-auth = %d, want 401 challenge", rr.Code)
	}

	// 2. Valid basic auth → 200 and a session cookie is minted.
	req := httptest.NewRequest("GET", "/ui", nil)
	req.SetBasicAuth("admin", "dev")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("basic auth = %d, want 200", rr.Code)
	}
	cookies := rr.Result().Cookies()
	var session *http.Cookie
	for _, c := range cookies {
		if c.Name == sessionCookie {
			session = c
		}
	}
	if session == nil || session.Value == "" {
		t.Fatalf("no %s cookie minted: %+v", sessionCookie, cookies)
	}
	if !session.HttpOnly {
		t.Error("session cookie must be HttpOnly")
	}
	// The session token stands in for the password, so the browser must only
	// ever send it over HTTPS. rollopsd serves routable binds over its own TLS
	// and loopback binds behind a TLS proxy or to localhost (where Chrome,
	// Firefox and Safari 27 or later keep Secure cookies too); it cannot see a
	// proxy's TLS, so the flag is set always rather than derived from the
	// request.
	if !session.Secure {
		t.Error("session cookie must be Secure")
	}
	if session.SameSite != http.SameSiteLaxMode || session.Path != "/ui" {
		t.Errorf("session cookie SameSite=%v Path=%q, want Lax and /ui", session.SameSite, session.Path)
	}

	// 3. Cookie alone (no basic auth) → 200, simulating the SPA's fetch().
	req = httptest.NewRequest("GET", "/ui/api/dashboard", nil)
	req.AddCookie(session)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("cookie-only = %d, want 200", rr.Code)
	}

	// 4. Forged cookie → 401.
	req = httptest.NewRequest("GET", "/ui/api/dashboard", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "forged"})
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("forged cookie = %d, want 401", rr.Code)
	}
}

func TestAuthGate_DisabledWithoutPassword(t *testing.T) {
	t.Setenv("ROLLOPS_UI_PASSWORD", "")
	rr := httptest.NewRecorder()
	basicAuth(okHandler()).ServeHTTP(rr, httptest.NewRequest("GET", "/ui", nil))
	if rr.Code != http.StatusForbidden {
		t.Errorf("no password = %d, want 403", rr.Code)
	}
}

func TestUIAuth_AcceptsBearerAuthenticator(t *testing.T) {
	t.Setenv("ROLLOPS_UI_PASSWORD", "")
	h := uiAuth(okHandler(), api.TokenAuth{"oidc-token": rollout.Identity{Kind: "human", Name: "ada"}})
	req := httptest.NewRequest("GET", "/ui", nil)
	req.Header.Set("Authorization", "Bearer oidc-token")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("oidc bearer = %d, want 200", rr.Code)
	}
}

// countingSessions counts what the gate stores and deletes.
type countingSessions struct {
	*memory.SessionRepo
	saved, deleted int
}

func (c *countingSessions) Save(ctx context.Context, s domain.Session) error {
	c.saved++
	return c.SessionRepo.Save(ctx, s)
}

func (c *countingSessions) Delete(ctx context.Context, t domain.Token) error {
	c.deleted++
	return c.SessionRepo.Delete(ctx, t)
}

// A client that never sends the cookie back (Safari before 27 on
// http://localhost, curl, a script) authenticates by basic auth on every
// request. Each request used to issue a new session into the in-memory repo,
// and nothing removed one that was never presented again, so the repo grew
// for as long as the daemon ran. The gate reuses the operator's running
// session instead: at most one lives at a time, and an expired one is
// replaced and removed.
func TestAuthGate_BasicAuthWithoutCookieReusesTheSession(t *testing.T) {
	t.Setenv("ROLLOPS_UI_USER", "admin")
	t.Setenv("ROLLOPS_UI_PASSWORD", "dev")
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	repo := &countingSessions{SessionRepo: memory.NewSessionRepo()}
	h := basicAuthWith(okHandler(), repo, func() time.Time { return now })

	login := func() string {
		t.Helper()
		req := httptest.NewRequest("GET", "/ui/api/dashboard", nil)
		req.SetBasicAuth("admin", "dev")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("basic auth = %d, want 200", rr.Code)
		}
		for _, c := range rr.Result().Cookies() {
			if c.Name == sessionCookie {
				return c.Value
			}
		}
		t.Fatal("no session cookie")
		return ""
	}

	first := login()
	for range 500 {
		now = now.Add(time.Minute / 10) // a dashboard polling every 6 seconds
		if got := login(); got != first {
			t.Fatal("a new session was issued while the running one was valid")
		}
	}
	if repo.saved != 1 {
		t.Fatalf("501 basic-auth requests stored %d sessions, want 1", repo.saved)
	}

	now = now.Add(uiSessionTTL)
	if login() == first {
		t.Fatal("an expired session was handed out again")
	}
	if repo.saved != 2 || repo.deleted != 1 {
		t.Fatalf("after expiry: saved %d, deleted %d; want the expired session replaced and removed", repo.saved, repo.deleted)
	}
}

// A dashboard opens several requests at once. Parallel first logins must
// still share one session, not issue one each.
func TestAuthGate_ParallelLoginsShareOneSession(t *testing.T) {
	t.Setenv("ROLLOPS_UI_USER", "admin")
	t.Setenv("ROLLOPS_UI_PASSWORD", "dev")
	repo := &lockedCountingSessions{SessionRepo: memory.NewSessionRepo()}
	h := basicAuthWith(okHandler(), repo, domain.SystemClock)
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("GET", "/ui/api/dashboard", nil)
			req.SetBasicAuth("admin", "dev")
			h.ServeHTTP(httptest.NewRecorder(), req)
		}()
	}
	wg.Wait()
	if got := repo.savedCount(); got != 1 {
		t.Fatalf("32 parallel logins stored %d sessions, want 1", got)
	}
}

type lockedCountingSessions struct {
	*memory.SessionRepo
	mu    sync.Mutex
	saved int
}

func (c *lockedCountingSessions) Save(ctx context.Context, s domain.Session) error {
	c.mu.Lock()
	c.saved++
	c.mu.Unlock()
	return c.SessionRepo.Save(ctx, s)
}

func (c *lockedCountingSessions) savedCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.saved
}
