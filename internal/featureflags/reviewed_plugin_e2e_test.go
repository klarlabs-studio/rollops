package featureflags

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/pkg/plugin"
)

func TestBuildReviewedProvider_ReplaysAcrossPluginProcesses(t *testing.T) {
	bin, err := buildFlagPlugin()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	cfg := &config.FeatureFlags{Plugin: bin, SHA256: hex.EncodeToString(sum[:])}
	t.Setenv("ROLLOPS_FLAG_CAS_URL", "")
	if provider, err := BuildReviewedProvider(t.Context(), cfg); err == nil {
		_ = provider.Close()
		t.Fatal("unconditional provider was accepted for reviewed updates")
	}

	ref := plugin.FlagRef{Flag: "checkout", Environment: "prod"}
	revision := "sha256:" + strings.Repeat("a", 64)
	state := plugin.FlagSnapshot{Revision: revision, Value: plugin.FlagValue{Percentage: 10}}
	var accepted plugin.FlagUpdate
	var writes int
	var mu sync.Mutex
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch req.URL.Path {
		case "/inspect":
			var id plugin.FlagRef
			if json.NewDecoder(req.Body).Decode(&id) != nil || id != ref {
				http.Error(w, "unknown flag", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(state)
		case "/update":
			var update plugin.FlagUpdate
			if json.NewDecoder(req.Body).Decode(&update) != nil || update.Ref != ref {
				http.Error(w, "unknown flag", http.StatusBadRequest)
				return
			}
			switch {
			case update == accepted:
			case update.Key == accepted.Key:
				http.Error(w, "key reused with different intent", http.StatusConflict)
				return
			case update.ExpectedRevision != state.Revision:
				_ = json.NewEncoder(w).Encode(plugin.FlagUpdateResult{Conflict: true})
				return
			default:
				accepted = update
				writes++
				state = plugin.FlagSnapshot{Revision: "sha256:" + strings.Repeat("b", 64), Value: update.Desired}
			}
			_ = json.NewEncoder(w).Encode(plugin.FlagUpdateResult{Snapshot: &state})
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(backend.Close)
	t.Setenv("ROLLOPS_FLAG_CAS_URL", backend.URL)
	t.Setenv("ROLLOPS_PLUGIN_ALLOWED_ENV", "ROLLOPS_FLAG_CAS_URL")
	provider, err := BuildReviewedProvider(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	initial, err := provider.InspectFlag(t.Context(), ref)
	if err != nil || initial.Revision != revision || initial.Value.Percentage != 10 {
		t.Fatalf("initial flag = %+v, error %v", initial, err)
	}
	update := plugin.FlagUpdate{
		Ref: ref, ExpectedRevision: revision, Key: "sha256:" + strings.Repeat("1", 64),
		Desired: plugin.FlagValue{Percentage: 35},
	}
	result, err := provider.ApplyReviewedFlag(t.Context(), update)
	if err != nil || result.Snapshot == nil || result.Snapshot.Value != update.Desired {
		t.Fatalf("first update = %+v, error %v", result, err)
	}
	if err := provider.Close(); err != nil {
		t.Fatal(err)
	}

	replacement, err := BuildReviewedProvider(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replacement.Close() })
	replay, err := replacement.ApplyReviewedFlag(t.Context(), update)
	if err != nil || replay.Snapshot == nil || *replay.Snapshot != *result.Snapshot {
		t.Fatalf("replayed update = %+v, error %v", replay, err)
	}
	update.Key = "sha256:" + strings.Repeat("2", 64)
	conflict, err := replacement.ApplyReviewedFlag(t.Context(), update)
	if err != nil || !conflict.Conflict || conflict.Snapshot != nil {
		t.Fatalf("stale update = %+v, error %v", conflict, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if writes != 1 {
		t.Fatalf("provider wrote %d times, want one", writes)
	}
}
