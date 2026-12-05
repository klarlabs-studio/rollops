# Protos

Run `make proto` after editing a schema to regenerate the checked-in Go and
gRPC stubs. The daemon's v1 rollout and catalog services are defined in
`rollops/v1/rollops.proto` and `rollops/v1/catalog.proto` respectively.
The typed target SDK uses `rollops/target/v1/target.proto`.

See the [v1 catalog API guide](../docs/api-v1.md) for the HTTP and gRPC workflow.
