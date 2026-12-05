package ftp

import (
	"bytes"
	"context"
	"testing"

	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

type fakeConn struct {
	closed    bool
	files     map[string][]byte
	down      bool
	healthErr error
	readErr   error
}

func newFakeConn() *fakeConn { return &fakeConn{files: map[string][]byte{}} }

func (f *fakeConn) Store(_ context.Context, path string, content []byte) error {
	cp := make([]byte, len(content))
	copy(cp, content)
	f.files[path] = cp
	return nil
}
func (f *fakeConn) Retrieve(_ context.Context, path string) ([]byte, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	b, ok := f.files[path]
	if !ok {
		return nil, ErrNotFound
	}
	return b, nil
}
func (f *fakeConn) Ping(context.Context) error {
	if f.healthErr != nil {
		return f.healthErr
	}
	if f.down {
		return ErrNotFound
	}
	return nil
}

func (f *fakeConn) MatchesFile(ctx context.Context, path string, expected []byte) (bool, error) {
	content, err := f.Retrieve(ctx, path)
	return bytes.Equal(content, expected), err
}

func (f *fakeConn) Close() error { f.closed = true; return nil }

var sample = targetv1.DesiredState{Kind: "ftp", Spec: []byte("<html>v2</html>"), Checksum: "sum-ftp-v2"}

func TestApply_Idempotent(t *testing.T) {
	c := newFakeConn()
	tgt := newWith(c, spec{"deployPath": "site/index.html"}, "ftp/test")
	ctx := context.Background()

	r1, _ := tgt.Apply(ctx, targetv1.ApplyRequest{Desired: sample, IdempotencyKey: "initial"})
	if !r1.Changed {
		t.Error("first apply should change")
	}
	if string(c.files["site/index.html"]) != "<html>v2</html>" {
		t.Errorf("payload = %q", c.files["site/index.html"])
	}
	r2, _ := tgt.Apply(ctx, targetv1.ApplyRequest{Desired: sample, IdempotencyKey: "converge"})
	if r2.Changed {
		t.Error("re-apply must be no-op")
	}
}

func TestHealth_Reachability(t *testing.T) {
	c := newFakeConn()
	tgt := newWith(c, spec{}, "ftp/test")
	if hs, _ := tgt.Observe(context.Background(), targetv1.ObserveRequest{HealthOnly: true}); hs.Health.State != targetv1.HealthHealthy {
		t.Error("reachable server should be healthy")
	}
	c.down = true
	if hs, _ := tgt.Observe(context.Background(), targetv1.ObserveRequest{HealthOnly: true}); hs.Health.State != targetv1.HealthUnhealthy {
		t.Error("unreachable server should be unhealthy")
	}
}
