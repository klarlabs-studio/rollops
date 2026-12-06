# Reviewed feature flags

A v1 deployment can update a feature flag as a canary advances or at
promotion. The reviewed plan records the flag's exposure and revision.
Rollops checks that revision before continuing and can restore the reviewed
exposure on rollback. Providers run as SHA-256-pinned plugins.

Follow the [v1 configuration guide](api-v1.md#reviewed-feature-flags) to
register a provider and bind it to a target. Choose `step`, `promote`, or
`both` for the deployment stages that should manage the flag.

## Implement a provider

Implement `plugin.ReviewedFlagProvider` and serve it with
`plugin.ServeReviewedFlagProvider`. The plugin advertises `inspect_flag` and
`apply_reviewed_flag` under the `featureflag` capability.

An inspection returns the current exposure and a SHA-256 digest of the
authoritative provider revision. Update the exposure and store the request's
receipt in the same atomic operation that checks the expected revision.
Replaying the exact request returns its original snapshot, even after the
provider process restarts. A stale revision or a reused key with different
intent must leave the flag unchanged.

## Exercise the v1 contract

Import `go.klarlabs.de/rollops/pkg/flagconformance` in the provider's tests.
Create a fresh disposable backend for each check and open a new provider
against that backend each time the factory is called. The checks include
competing writers, so the factory must allow two live provider instances.

```go
func TestProviderContract(t *testing.T) {
    flagconformance.RunReviewed(t, func(t *testing.T) flagconformance.ReviewedFactory {
        backend := newTestBackend(t)
        return backend.OpenProvider
    }, plugin.FlagRef{Flag: "checkout", Environment: "production"})
}
```

## Upgrade a RolloutConfig deployment

Install OpenFeature v1 with `rollops plugin install openfeature`. Its flagd
sync server reads committed flags from the plugin's SQLite database. Use the
plugin's seed command to bring over existing flag exposure before switching
flagd to the new source. [OpenFeature setup guide](https://github.com/klarlabs-studio/rollops-plugin-openfeature/blob/v1.0.0/README.md)

The v0.1.0 releases for Flagsmith, GrowthBook, LaunchDarkly, OpenFeature,
PostHog, Split, and Unleash use the original `apply_flag` tool. The v1
marketplace omits those versions. To migrate a configuration with a
flag, choose a provider that advertises both reviewed tools. Pass its name and
the reviewed executable's SHA-256 digest to `rollops migrate config` with
`--feature-flag-provider <name> --feature-flag-sha256 <hex>`. The offline
preview validates the flag coordinates and digest format. The deployment
runtime verifies the executable digest and checks the provider's tools.

RolloutConfig files with flag settings can still be migrated. Start a new
reviewed deployment to manage that flag. If you recover the workload from an
older rollout, its rollback output reports that the flag requires separate
recovery because the rollout has no reviewed flag baseline.
