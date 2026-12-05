package ssh

import (
	"bytes"
	"context"
	"sync"
	"testing"

	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// fakeTransport is an in-memory host: a file map plus a command runner.
type fakeTransport struct {
	closed       bool
	mu           sync.Mutex
	files        map[string][]byte
	fail         bool // make Run/commands fail
	healthOutput string
	healthErr    error
	readErr      error
	command      string
}

func newFakeTransport() *fakeTransport { return &fakeTransport{files: map[string][]byte{}} }

func (f *fakeTransport) Run(_ context.Context, cmd string) (int, string, error) {
	f.command = cmd
	if f.healthErr != nil {
		return -1, "", f.healthErr
	}
	if f.fail {
		return 1, f.healthOutput, nil
	}
	return 0, "", nil
}
func (f *fakeTransport) WriteFile(_ context.Context, path string, content []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]byte, len(content))
	copy(cp, content)
	f.files[path] = cp
	return nil
}
func (f *fakeTransport) ReadFile(_ context.Context, path string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return nil, f.readErr
	}
	b, ok := f.files[path]
	if !ok {
		return nil, ErrNotFound
	}
	return b, nil
}

func (f *fakeTransport) MatchesFile(ctx context.Context, path string, expected []byte) (bool, error) {
	content, err := f.ReadFile(ctx, path)
	return bytes.Equal(content, expected), err
}

func (f *fakeTransport) Close() error { f.closed = true; return nil }

var sample = targetv1.DesiredState{Kind: "ssh", Spec: []byte(`{"app":"api","ver":3}`), Checksum: "sum-ssh-v3"}

func TestApply_StampsAndIsIdempotent(t *testing.T) {
	tr := newFakeTransport()
	tgt := newWith(tr, spec{"deployPath": "/srv/app"}, "ssh/test")
	ctx := context.Background()

	res, err := tgt.Apply(ctx, targetv1.ApplyRequest{Desired: sample, IdempotencyKey: "initial"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed {
		t.Error("first apply should report Changed")
	}
	if string(tr.files["/srv/app"]) != `{"app":"api","ver":3}` {
		t.Errorf("payload not written: %q", tr.files["/srv/app"])
	}
	fp, _ := tgt.Inspect(ctx, targetv1.InspectRequest{FingerprintOnly: true})
	if fp.Fingerprint != sample.Checksum {
		t.Errorf("observed %q, want %q", fp.Fingerprint, sample.Checksum)
	}
	res2, _ := tgt.Apply(ctx, targetv1.ApplyRequest{Desired: sample, IdempotencyKey: "converge"})
	if res2.Changed {
		t.Error("re-apply of same checksum must be a no-op")
	}
}

func TestObserve_NeverDeployed(t *testing.T) {
	tgt := newWith(newFakeTransport(), spec{"deployPath": "/srv/app"}, "ssh/test")
	fp, err := tgt.Inspect(context.Background(), targetv1.InspectRequest{FingerprintOnly: true})
	if err != nil {
		t.Fatalf("observe on fresh host should not error: %v", err)
	}
	if fp.Fingerprint != "" {
		t.Errorf("fresh host fingerprint = %q, want empty", fp.Fingerprint)
	}
}

func TestHealth_CommandExit(t *testing.T) {
	tr := newFakeTransport()
	tgt := newWith(tr, spec{"deployPath": "/srv/app", "healthCmd": "systemctl is-active api"}, "ssh/test")
	if hs, _ := tgt.Observe(context.Background(), targetv1.ObserveRequest{HealthOnly: true}); hs.Health.State != targetv1.HealthHealthy {
		t.Errorf("exit 0 health = %v, want healthy", hs.Health.State)
	}
	tr.fail = true
	if hs, _ := tgt.Observe(context.Background(), targetv1.ObserveRequest{HealthOnly: true}); hs.Health.State != targetv1.HealthUnhealthy {
		t.Errorf("nonzero exit health = %v, want unhealthy", hs.Health.State)
	}
}
