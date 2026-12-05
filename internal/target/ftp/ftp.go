// Package ftp is the first-party FTP target — a "dumb" target that, like SSH,
// verifies drift against a checksum marker stamped at deploy time. File I/O
// goes through the Conn interface so the target logic is testable with an
// in-memory fake; the real FTP connection (conn_ftp.go) is one implementation.
package ftp

import (
	"context"
	"errors"
	"fmt"
	"io"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/target/stamped"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// Conn stores and retrieves files on an FTP server and reports reachability.
type Conn interface {
	Store(ctx context.Context, path string, content []byte) error
	Retrieve(ctx context.Context, path string) ([]byte, error)
	Ping(ctx context.Context) error
}

// ErrNotFound is returned by Conn.Retrieve when the path does not exist.
var ErrNotFound = errors.New("ftp: file not found")

// New constructs the real FTP target from config.
func New(cfg config.Target) (*targetv1.Bound, error) {
	s := spec(cfg.Spec)
	if s.str("host") == "" {
		return nil, fmt.Errorf("ftp: target %q: spec.host is required", cfg.Ref)
	}
	conn, err := dialFTP(s)
	if err != nil {
		return nil, err
	}
	return newWith(conn, s, cfg.Ref).Bind(), nil
}

func newWith(conn Conn, s spec, ref string) *stamped.Target {
	deployPath := s.str("deployPath")
	if deployPath == "" {
		deployPath = "payload"
	}
	stampPath := s.str("stampPath")
	if stampPath == "" {
		stampPath = deployPath + ".rollops-stamp"
	}
	closer, _ := conn.(io.Closer)
	return stamped.New(targetv1.Metadata{Kind: "ftp", Name: ref, Version: "v1"}, deployPath, stampPath, stamped.Backend{
		Read: conn.Retrieve, Write: conn.Store, Closer: closer, NotFound: ErrNotFound,
		Health: func(ctx context.Context) (targetv1.HealthStatus, error) {
			return health(ctx, conn)
		},
	})
}

// health reports the server reachable.
func health(ctx context.Context, conn Conn) (targetv1.HealthStatus, error) {
	err := conn.Ping(ctx)
	if ctx.Err() != nil {
		return targetv1.HealthStatus{}, ctx.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return targetv1.HealthStatus{}, err
	}
	if err != nil {
		return targetv1.HealthStatus{State: targetv1.HealthUnhealthy, Reason: "FTP server unreachable"}, nil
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
