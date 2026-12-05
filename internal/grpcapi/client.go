package grpcapi

import (
	"context"
	"fmt"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/servertls"
)

// Client connects the CLI to the daemon v1 service.
type Client struct {
	token string
	conn  *grpc.ClientConn
	// daemonVersion is the version the daemon announced on the last response,
	// or "" when it announced none (a daemon older than VersionHeader).
	mu            sync.Mutex
	daemonVersion string
}

// DaemonVersion returns the version the daemon announced, and whether it
// announced one at all.
func (c *Client) DaemonVersion() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.daemonVersion, c.daemonVersion != ""
}

// recordVersion keeps the version from a response's header.
func (c *Client) recordVersion(md metadata.MD) {
	vals := md.Get(VersionHeader)
	if len(vals) == 0 || vals[0] == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.daemonVersion = vals[0]
}

// versionInterceptor authenticates each call and records the responding daemon
// version.
func (c *Client) versionInterceptor(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	var md metadata.MD
	err := invoker(c.ctx(ctx), method, req, reply, cc, append(opts, grpc.Header(&md))...)
	c.recordVersion(md)
	return err
}

// Dial connects to a daemon at addr with a bearer token. With ROLLOPS_TLS_*
// set it uses the same servertls material as rollopsd; otherwise it dials
// plaintext (the loopback dev default).
func Dial(addr, token string) (*Client, error) {
	tlsCfg, err := servertls.FromEnv()
	if err != nil {
		return nil, fmt.Errorf("grpc: tls: %w", err)
	}
	var creds credentials.TransportCredentials
	if tlsCfg == nil {
		creds = insecure.NewCredentials()
	} else {
		tc, err := tlsCfg.ClientTLS()
		if err != nil {
			return nil, fmt.Errorf("grpc: client tls: %w", err)
		}
		creds = credentials.NewTLS(tc)
	}
	c := &Client{token: token}
	conn, err := grpc.NewClient(addr,
		grpc.WithTransportCredentials(creds),
		grpc.WithChainUnaryInterceptor(c.versionInterceptor))
	if err != nil {
		return nil, fmt.Errorf("grpc: dial %s: %w", addr, err)
	}
	c.conn = conn
	return c, nil
}

// Catalog returns the typed client on the same connection and bearer identity.
func (c *Client) Catalog() pb.RollOpsClient { return pb.NewRollOpsClient(c.conn) }

// Close releases the connection.
func (c *Client) Close() error { return c.conn.Close() }

func (c *Client) ctx(ctx context.Context) context.Context {
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+c.token))
}
