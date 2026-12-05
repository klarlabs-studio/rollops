# Protos

Run `make proto` after editing a schema. This regenerates the checked-in Go
and gRPC stubs for v1 in `internal/grpcapi/rollopsv1/` and v2 in
`internal/api/v2/rollopsv2/`.

See the [v2 daemon API guide](../docs/api-v2.md) for the HTTP and gRPC workflow.
