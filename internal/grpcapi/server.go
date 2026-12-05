// Package grpcapi serves the Rollops v1 catalog and delivery API over gRPC.
package grpcapi

import (
	"context"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"go.klarlabs.de/rollops/internal/api"
	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/version"
)

// NewGRPCServer registers the v1 service and authenticates each call.
func NewGRPCServer(service *catalogapi.Service, auth api.Authenticator, opts ...grpc.ServerOption) *grpc.Server {
	authenticate := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		raw := metadata.ValueFromIncomingContext(ctx, "authorization")
		if len(raw) != 1 {
			return nil, catalogapi.GRPCUnauthorized()
		}
		token, bearer := strings.CutPrefix(raw[0], "Bearer ")
		if !bearer || token == "" {
			return nil, catalogapi.GRPCUnauthorized()
		}
		id, ok := auth.Identify(token)
		if !ok {
			return nil, catalogapi.GRPCUnauthorized()
		}
		out, err := handler(catalogapi.WithCaller(ctx, id), req)
		return out, catalogapi.GRPCError(err)
	}
	opts = append(opts, grpc.ChainUnaryInterceptor(versionInterceptor, authenticate))
	server := grpc.NewServer(opts...)
	pb.RegisterRollOpsServer(server, service)
	return server
}

// VersionHeader carries the daemon's build version on every v1 response.
const VersionHeader = "rollops-version"

func versionInterceptor(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	_ = grpc.SetHeader(ctx, metadata.Pairs(VersionHeader, version.Version))
	return handler(ctx, req)
}
