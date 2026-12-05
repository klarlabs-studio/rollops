// Package mcp exposes the Rollops v1 catalog tools and authenticates each
// caller through the daemon's MCP listener.
package mcp

import (
	mcpserver "go.klarlabs.de/mcp"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	"go.klarlabs.de/rollops/internal/version"
)

// NewServer builds the Rollops MCP server using the same catalog service as
// the HTTP and gRPC APIs.
func NewServer(service *catalogapi.Service) *mcpserver.Server {
	srv := mcpserver.NewServer(mcpserver.ServerInfo{
		Name:         "rollops",
		Version:      version.Version,
		Capabilities: mcpserver.Capabilities{Tools: true},
	})
	registerCatalog(srv, service)
	return srv
}
