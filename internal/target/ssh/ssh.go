// Package ssh implements stamped file deployment and live payload drift detection.
package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/target/stamped"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// Transport executes commands and moves files on a host. Implementations:
// the real SSH transport, and the in-memory fake used in tests.
type Transport interface {
	Run(ctx context.Context, cmd string) (exitCode int, stdout string, err error)
	WriteFile(ctx context.Context, path string, content []byte) error
	ReadFile(ctx context.Context, path string) ([]byte, error)
	MatchesFile(ctx context.Context, path string, expected []byte) (bool, error)
}

// ErrNotFound is returned by Transport.ReadFile when the path does not exist.
var ErrNotFound = errors.New("ssh: file not found")

// New constructs the real SSH target from config (host/user/port/paths/health).
func New(cfg config.Target) (*targetv1.Bound, error) {
	s := spec(cfg.Spec)
	host := s.str("host")
	if host == "" {
		return nil, fmt.Errorf("ssh: target %q: spec.host is required", cfg.Ref)
	}
	tr, err := dialSSH(s)
	if err != nil {
		return nil, err
	}
	return newWith(tr, s, cfg.Ref).Bind(), nil
}

func newWith(tr Transport, s spec, ref string) *stamped.Target {
	deployPath := s.str("deployPath")
	if deployPath == "" {
		deployPath = "/srv/rollops/payload"
	}
	stampPath := s.str("stampPath")
	if stampPath == "" {
		stampPath = deployPath + ".rollops-stamp"
	}
	closer, _ := tr.(io.Closer)
	return stamped.New(targetv1.Metadata{Kind: "ssh", Name: ref, Version: "v1"}, deployPath, stampPath, stamped.Backend{
		Read: tr.ReadFile, Matches: tr.MatchesFile, Write: tr.WriteFile, Closer: closer, NotFound: ErrNotFound,
		Health: func(ctx context.Context) (targetv1.HealthStatus, error) {
			return health(ctx, tr, s.str("healthCmd"))
		},
	})
}

// health runs the configured command (exit 0 == healthy). With no command, a
// reachable transport is reported healthy.
func health(ctx context.Context, tr Transport, cmd string) (targetv1.HealthStatus, error) {
	if cmd == "" {
		cmd = "true"
	}
	code, _, err := tr.Run(ctx, cmd)
	if ctx.Err() != nil {
		return targetv1.HealthStatus{}, ctx.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return targetv1.HealthStatus{}, err
	}
	if err != nil {
		return targetv1.HealthStatus{State: targetv1.HealthUnhealthy, Reason: "host health check unavailable"}, nil
	}
	if code != 0 {
		return targetv1.HealthStatus{State: targetv1.HealthUnhealthy, Reason: fmt.Sprintf("health command exit %d", code)}, nil
	}
	return targetv1.HealthStatus{State: targetv1.HealthHealthy}, nil
}

type spec map[string]any

func (s spec) str(key string) string {
	if v, ok := s[key].(string); ok {
		return v
	}
	return ""
}
