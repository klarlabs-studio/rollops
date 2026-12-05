package ftp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"sync"
	"time"

	goftp "github.com/jlaffaye/ftp"

	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// ftpConn is the real FTP implementation of Conn. Credentials are supplied at
// execution time (SecretProvider); Rollops never stores them locally.
type ftpConn struct {
	c       *goftp.ServerConn
	control net.Conn
	mu      sync.Mutex
	opCtx   context.Context // accessed by the data dialer during a locked operation
}

func dialFTP(s spec) (Conn, error) {
	host := s.str("host")
	port := s.str("port")
	if port == "" {
		port = "21"
	}
	addr := net.JoinHostPort(host, port)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var dialer net.Dialer
	control, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, targetv1.Failf(targetv1.KindOf(err), "connect", err, "FTP endpoint could not be reached")
	}
	f := &ftpConn{control: control}
	stop := context.AfterFunc(ctx, func() { _ = f.Close() })
	defer stop()

	first := true
	c, err := goftp.Dial(addr, goftp.DialWithDialFunc(func(network, address string) (net.Conn, error) {
		if first {
			first = false
			return control, nil
		}
		return f.dialData(network, address)
	}))
	if err != nil {
		_ = f.Close()
		return nil, targetv1.Failf(targetv1.KindOf(err), "connect", err, "FTP connection could not be initialized")
	}
	user := s.str("user")
	if user == "" {
		user = "anonymous"
	}
	if err := c.Login(user, s.str("password")); err != nil {
		_ = f.Close()
		return nil, targetv1.Failf(targetv1.KindOf(err), "connect", err, "FTP login failed")
	}
	f.c = c
	return f, nil
}

func (f *ftpConn) Close() error { return f.control.Close() }

func (f *ftpConn) dialData(network, address string) (net.Conn, error) {
	ctx := f.opCtx
	dialer := net.Dialer{Timeout: 15 * time.Second}
	conn, err := dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return &ftpDataConn{Conn: conn, stop: context.AfterFunc(ctx, func() { _ = conn.Close() })}, nil
}

type ftpDataConn struct {
	net.Conn
	stop func() bool
}

func (c *ftpDataConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

func (f *ftpConn) operate(ctx context.Context, call func() error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	f.opCtx = ctx
	defer func() { f.opCtx = nil }()
	// Cancellation invalidates the control session since a reply may still be pending.
	stop := context.AfterFunc(ctx, func() { _ = f.Close() })
	defer stop()
	err := call()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (f *ftpConn) Store(ctx context.Context, path string, content []byte) error {
	return f.operate(ctx, func() error { return f.c.Stor(path, bytes.NewReader(content)) })
}

func (f *ftpConn) Retrieve(ctx context.Context, path string) (contents []byte, err error) {
	err = f.operate(ctx, func() error {
		r, err := f.c.Retr(path)
		if err != nil {
			return retrieveError(err)
		}
		contents, err = io.ReadAll(r)
		return errors.Join(err, r.Close())
	})
	return contents, err
}

// retrieveError maps a RETR failure: reply 550 (file unavailable) means the
// stamp is absent; anything else — 421, 530, a timeout, a dropped connection —
// is a failure to read, not proof the target was never deployed.
func retrieveError(err error) error {
	var proto *textproto.Error
	if errors.As(err, &proto) && proto.Code == goftp.StatusFileUnavailable {
		return ErrNotFound
	}
	return fmt.Errorf("ftp: retrieve: %w", err)
}

func (f *ftpConn) Ping(ctx context.Context) error {
	return f.operate(ctx, f.c.NoOp)
}

// MatchesFile bounds the transfer by the artifact size, even if the file
// changes between SIZE and RETR. A changed size during transfer leaves the
// observation inconclusive and the next poll can obtain a fresh connection.
func (f *ftpConn) MatchesFile(ctx context.Context, path string, expected []byte) (matches bool, err error) {
	err = f.operate(ctx, func() error {
		length := int64(len(expected))
		size, err := f.c.FileSize(path)
		if err != nil {
			return retrieveError(err)
		}
		if size != length {
			return nil
		}
		r, err := f.c.Retr(path)
		if err != nil {
			return retrieveError(err)
		}
		content, readErr := io.ReadAll(io.LimitReader(r, length+1))
		closeErr := r.Close()
		if closeErr != nil {
			_ = f.Close()
		}
		if err := errors.Join(readErr, closeErr); err != nil {
			return err
		}
		if int64(len(content)) != length {
			return errors.New("FTP file size changed during comparison")
		}
		matches = bytes.Equal(content, expected)
		return nil
	})
	return matches, err
}
