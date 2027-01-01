//go:build linux || darwin

package version

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// localReleaseServer uses a real HTTP server with in-memory connections so the
// tests can run in a sandbox without opening a listening socket.
func localReleaseServer(t *testing.T, handler http.HandlerFunc, path string) func(context.Context) string {
	t.Helper()
	listener := &pipeListener{incoming: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	client := newReleaseClient()
	client.Transport.(*http.Transport).DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		local, remote := net.Pipe()
		select {
		case listener.incoming <- remote:
			return local, nil
		case <-listener.closed:
			_ = local.Close()
			_ = remote.Close()
			return nil, net.ErrClosed
		case <-ctx.Done():
			_ = local.Close()
			_ = remote.Close()
			return nil, ctx.Err()
		}
	}
	return func(ctx context.Context) string {
		return fetchLatest(ctx, client, "http://releases.test"+path)
	}
}

type pipeListener struct {
	incoming chan net.Conn
	closed   chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.incoming:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *pipeListener) Close() error {
	close(l.closed)
	return nil
}

func TestUpdateChecksAndCaches(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GH_TOKEN", "unused")
	t.Setenv("GITHUB_TOKEN", "unused")
	t.Setenv("ROLLOPS_TOKEN", "unused")
	var calls atomic.Int32
	latest := localReleaseServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.String() != "/repos/klarlabs-studio/rollops/releases/latest" ||
			r.UserAgent() != "release-check" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("unexpected release request: %s %s %v", r.Method, r.URL, r.Header)
		}
		_, _ = fmt.Fprint(w, `{"tag_name":"v1.10.0","body":"untrusted release notes"}`)
	}, "/repos/klarlabs-studio/rollops/releases/latest")

	for _, tt := range []struct {
		current string
		status  string
	}{
		{"v1.9.9", UpdateAvailable},
		{"1.10.0", UpToDate},
		{"1.10.1", UpToDate},
		{"2.0.0", UpToDate},
	} {
		got := checkUpdate(t.Context(), tt.current, home, latest)
		if got.Status != tt.status || got.LatestVersion != "1.10.0" || got.CurrentVersion != strings.TrimPrefix(tt.current, "v") {
			t.Errorf("installed %s: got %+v, want %s and latest 1.10.0", tt.current, got, tt.status)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("requests = %d, want 1", got)
	}
	path := filepath.Join(home, ".rollops", cacheName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("cache mode = %o, want 600", info.Mode().Perm())
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "untrusted") || !strings.Contains(string(body), `"latest_version":"1.10.0"`) {
		t.Errorf("unexpected cache data %s", body)
	}
}

func TestUpdateBadAnswerIsQuietAndThrottled(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		code int
	}{
		{"invalid tag", `{"tag_name":"v1.10.0\nInjected"}`, http.StatusOK},
		{"prerelease tag", `{"tag_name":"v1.10.0-rc.1"}`, http.StatusOK},
		{"prerelease", `{"tag_name":"v1.10.0","prerelease":true}`, http.StatusOK},
		{"draft", `{"tag_name":"v1.10.0","draft":true}`, http.StatusOK},
		{"malformed", `{"tag_name":"v1.10.0"} trailing data`, http.StatusOK},
		{"oversized", `{"tag_name":"v1.10.0"}` + strings.Repeat(" ", 512<<10), http.StatusOK},
		{"redirect", "", http.StatusFound},
		{"unavailable", `{"tag_name":"v1.10.0"}`, http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			var calls atomic.Int32
			latest := localReleaseServer(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/" {
					t.Errorf("followed redirect to %s", r.URL.Path)
					return
				}
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(tt.code)
				_, _ = fmt.Fprint(w, tt.body)
			}, "/")
			for range 2 {
				if got := checkUpdate(t.Context(), "1.0.0", home, latest); got != (Update{Status: NotChecked}) {
					t.Errorf("update result = %+v", got)
				}
			}
			if got := calls.Load(); got != 1 {
				t.Errorf("requests = %d, want 1", got)
			}
		})
	}
}

func TestUpdateNetworkTimeout(t *testing.T) {
	latest := localReleaseServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"tag_name":`)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}, "/")

	home := t.TempDir()
	start := time.Now()
	if got := checkUpdate(t.Context(), "1.0.0", home, latest); got.Status != NotChecked {
		t.Errorf("update result = %+v", got)
	}
	if elapsed := time.Since(start); elapsed < time.Second || elapsed > 4*time.Second {
		t.Errorf("check took %s, expected about two seconds", elapsed)
	}
}

func TestUpdateRefreshesInvalidCache(t *testing.T) {
	now := time.Now()
	cacheData := func(at time.Time, latest string) string {
		return fmt.Sprintf(`{"attempted_at":%q,"latest_version":%q}`, at.Format(time.RFC3339Nano), latest)
	}
	for _, tt := range []struct {
		name string
		body string
		link func(string, string) error
	}{
		{"expired", cacheData(now.Add(-25*time.Hour), "9.0.0"), nil},
		{"future", cacheData(now.Add(time.Hour), "9.0.0"), nil},
		{"broken", "{", nil},
		{"invalid cached version", cacheData(now, "9.0.0\nInjected"), nil},
		{"symlink outside folder", cacheData(now, "9.0.0"), os.Symlink},
		{"hard link outside folder", cacheData(now, "9.0.0"), os.Link},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			folder := filepath.Join(home, ".rollops")
			if err := os.Mkdir(folder, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(folder, cacheName)
			target := path
			if tt.link != nil {
				target = filepath.Join(home, "outside.json")
			}
			if err := os.WriteFile(target, []byte(tt.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if tt.link != nil {
				if err := tt.link(target, path); err != nil {
					t.Fatal(err)
				}
			}
			latest := localReleaseServer(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, `{"tag_name":"v2.0.0"}`)
			}, "/")
			if got := checkUpdate(t.Context(), "1.0.0", home, latest); got.LatestVersion != "2.0.0" {
				t.Errorf("update result = %+v", got)
			}
			if tt.link != nil {
				outside, err := os.ReadFile(target)
				if err != nil || string(outside) != tt.body {
					t.Errorf("outside file changed: %q, %v", outside, err)
				}
				info, err := os.Lstat(path)
				if err != nil || !info.Mode().IsRegular() {
					t.Errorf("expected a regular cache file: %v, %v", info, err)
				}
			}
		})
	}
}

func TestUpdateConcurrentAttempts(t *testing.T) {
	home := t.TempDir()
	var calls atomic.Int32
	started := make(chan struct{})
	finish := make(chan struct{})
	latest := localReleaseServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-finish:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = fmt.Fprint(w, `{"tag_name":"v2.0.0"}`)
	}, "/")
	done := make(chan Update, 1)
	go func() { done <- checkUpdate(t.Context(), "1.0.0", home, latest) }()
	select {
	case <-started:
	case <-time.After(4 * time.Second):
		t.Fatal("first check did not reach the server")
	}
	if got := checkUpdate(t.Context(), "1.0.0", home, latest); got.Status != NotChecked {
		t.Errorf("overlapping check = %+v, want not checked", got)
	}
	close(finish)
	if got := <-done; got.Status != UpdateAvailable {
		t.Errorf("first check = %+v, want update available", got)
	}
	if got := checkUpdate(t.Context(), "1.0.0", home, latest); got.Status != UpdateAvailable || calls.Load() != 1 {
		t.Errorf("cached check = %+v after %d requests", got, calls.Load())
	}
	entries, err := os.ReadDir(filepath.Join(home, ".rollops"))
	if err != nil || len(entries) != 1 || entries[0].Name() != cacheName {
		t.Errorf("expected only the cache file: %v, %v", entries, err)
	}
}

func TestUpdateSkipsDevelopmentVersionsAndOptOut(t *testing.T) {
	home := t.TempDir()
	var calls atomic.Int32
	latest := localReleaseServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = fmt.Fprint(w, `{"tag_name":"v2.0.0"}`)
	}, "/")
	for _, current := range []string{"dev", "v1.0.0-rc.1", "v1.0.0-12-gabcdef", "1.01.0", "v1.0", "v1.0.0-dirty"} {
		if got := checkUpdate(t.Context(), current, home, latest); got.Status != NotChecked {
			t.Errorf("current = %s: update result = %+v", current, got)
		}
	}
	dir := filepath.Join(home, ".rollops")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("development version touched the update folder: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("updateCheck: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := checkUpdate(t.Context(), "1.0.0", home, latest); got.Status != NotChecked || calls.Load() != 0 {
		t.Errorf("update result = %+v after %d requests", got, calls.Load())
	}
	t.Setenv("ROLLOPS_UPDATE_CHECK", "off")
	if allowUpdateCheck(true) {
		t.Error("environment opt-out did not stop check")
	}
	t.Setenv("ROLLOPS_UPDATE_CHECK", "")
	t.Setenv("CI", "true")
	if allowUpdateCheck(true) {
		t.Error("CI did not stop check")
	}
	if allowUpdateCheck(false) {
		t.Error("lack of terminal did not stop check")
	}
}

func TestUpdateUsesTheConfiguredProxy(t *testing.T) {
	transport, ok := newReleaseClient().Transport.(*http.Transport)
	if !ok || transport.Proxy == nil {
		t.Fatal("the update check ignores HTTPS_PROXY and NO_PROXY")
	}
}
