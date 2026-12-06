# Target Plugins

Target plugins extend Rollops to infrastructure outside core. Implement
[`pkg/target/v1.Target`](../pkg/target/v1) and run the
[`pkg/conformance/v1`](../pkg/conformance/v1) suite against a disposable fixture.

## Protocol

1. Rollops verifies the binary's sha256 pin before launch.
2. The plugin prints one handshake line and serves gRPC on a private Unix socket.
3. Rollops reads the manifest from `rollops.plugin.v1.Plugin` and validates its
   safety requirements. The manifest declares the `target` capability and the
   `target/1` contract with its capability ceiling.
4. Rollops calls `rollops.target.v1.Target`. Optional operations are available
   when both the manifest and the bound target declare the capability.

## Required Semantics

- `Plan` and `Inspect` are read-only.
- `Apply` replays the same result for the same idempotency key and request.
  Return an idempotency conflict when the request changes or safe replay
  cannot be established.
- `Observe` reports a stable fingerprint for identical live state. Declare
  health observation only when the target can report meaningful health.
- Return typed errors and keep secrets out of errors, health reasons, and
  result metadata.
- Declare native rollback only when implemented. Rollops can otherwise
  reapply the previous desired state.

## Authoring a Plugin

Pass the target and its maximum capabilities to `pkg/plugin.ServeTargetV1`:

```go
package main

import (
	"go.klarlabs.de/rollops/pkg/plugin"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func main() {
	safety := plugin.Safety{
		NetworkHosts: []string{"api.acme.com:443"},
		RiskClass:    plugin.RiskActive,
	}
	capabilities := targetv1.Capabilities{HealthObservation: true}
	if err := plugin.ServeTargetV1("acme/exotic", "1.0.0", newMyTarget(), capabilities, safety); err != nil {
		panic(err)
	}
}
```

Stdin closure signals shutdown. Use stderr for logging and reserve stdout for
the handshake. To update a plugin built against the pre-v1 target API,
implement Target v1, rebuild the binary, and update the pin in its binding.

Declare the **safety** scopes your plugin actually needs (network hosts, file
paths, env vars, risk class). The host validates them against its policy before
invoking any tool — by default network egress must be allow-listed and only up
to `active` risk is admitted. For a custom capability, drop to `NewManifest` /
`NewServer` / `Serve` directly.

A tool may also carry its own risk class via `ToolRisk(name, desc, mutating,
risk)`. When the plugin-wide `Safety.RiskClass` is unset, the host admits the
plugin against the **highest per-tool risk** — so marking one tool `invasive`
is enough to be caught by the policy even if the plugin-wide class was omitted.
Note this is admission introspection, not a sandbox: the process has whatever
authority the OS grants it regardless of which tool runs.

### needs_confirmation

A plugin that declares `Safety{NeedsConfirmation: true}` will **not load** until
the operator confirms it by name. Since a daemon can't prompt interactively,
confirmation is an explicit, audited opt-in at load time via the
`ROLLOPS_PLUGIN_CONFIRM` env var — a comma-separated list of plugin names, or
`*` to confirm any:

```bash
ROLLOPS_PLUGIN_CONFIRM="acme/dangerous,acme/invasive"   # confirm specific plugins
ROLLOPS_PLUGIN_CONFIRM="*"                               # confirm all (use sparingly)
```

An unconfirmed confirmation-requiring plugin is rejected before any tool runs,
with an error naming the env var. Use this for plugins whose actions an operator
should consciously accept (destructive targets, invasive risk class).

## The Marketplace

The plugin marketplace is a curated, version-controlled index
(`registry/v1/plugins.json` in the Rollops repository) of compatible
published releases. Each release has per-platform download URLs, SHA-256
pins, and optional cosign identity. The JSON file is reviewed in Git and
served over HTTPS.

The v1 index includes CloudWatch, Datadog, and OpenFeature. Use OpenFeature
for [reviewed feature flags](feature-flags.md) and the [built-in Gateway API
integration](api-v1.md#reviewed-gateway-traffic) for traffic routing.

Search the index and install by name:

```sh
rollops plugin search                 # list every plugin in the v1 marketplace
rollops plugin search metric          # match name, description, or capability

rollops plugin info cloudwatch         # every version, artifact, pin, cosign id

rollops plugin install cloudwatch                 # latest, current OS/arch
rollops plugin install cloudwatch --version v1.0.0 # pin a version

rollops plugin list                   # installed plugins + their sha256 pins

rollops plugin update                 # report which installed plugins are outdated
rollops plugin update --apply         # upgrade outdated plugins to their latest
rollops plugin update cloudwatch --apply  # upgrade just one
```

`plugin update` identifies each installed binary by matching its sha256 against
the registry's published artifacts — so a plugin renamed with `--name` at
install time is still recognised — and compares its version to `latest`. It is
**dry-run by default**: it reports `up to date`, `outdated (name old -> new)`,
or `unknown (not from this registry)` per binary and changes nothing. Pass
`--apply` to actually upgrade outdated plugins in place; each upgrade runs the
same sha256-pin and cosign checks as a fresh install. After upgrading, the new
sha256 is printed — update the pin in your rollout specs to match.

`plugin info <name>` prints the full registry detail for one plugin — each
published version with its per-platform artifacts and sha256 pins, plus the
cosign identity when the release is signed — so you can inspect before
installing. `plugin list` is offline: it reads the install directory and
re-derives the sha256 each binary pins to (the same value `install` printed),
so you can recover a pin for a spec without re-downloading.

Resolving a name picks the artifact for the running OS/arch, downloads it, and
**enforces the index's sha256 pin** — a download whose hash differs from the
published pin is rejected, never installed. The default install name is the
plugin name; the printed sha256 is what you then pin in your spec.

If the index declares a cosign identity for the release **and** the artifact
carries signature material (a sigstore `bundle`, or a detached `signature` +
`certificate`), the install **verifies the cosign signature automatically** —
keyless, with the index's identity and issuer as the expected signer — before
the binary is placed. No flags required; a failed verification blocks the
install. Manual `--cosign-*` flags still take precedence when given. So a signed
marketplace install enforces two independent checks: the curated sha256 pin and
the publisher's signature.

Override the index with `--registry <url>` or `ROLLOPS_PLUGIN_REGISTRY` (e.g. a
private registry). A source containing `://` or matching a local file is treated
as a direct path/URL install instead of a marketplace name (see below).

## Installing a Plugin

`rollops plugin install` also accepts a plugin binary directly (a local path or
`https://` URL), optionally verifies its cosign signature, installs it into the
plugin directory, and prints the sha256 to pin:

```sh
# from a release URL, verifying a keyless cosign signature
rollops plugin install https://example.com/rollops-plugin-cloudwatch \
  --signature cloudwatch.sig --certificate cloudwatch.pem \
  --cosign-identity 'https://github.com/acme/.github/...' \
  --cosign-issuer 'https://token.actions.githubusercontent.com'

# or key-based, or just install + hash a local binary
rollops plugin install ./rollops-plugin-cloudwatch --cosign-key cosign.pub
rollops plugin install ./rollops-plugin-cloudwatch
```

Default install dir is `~/.rollops/plugins` (override with `--dir` or
`ROLLOPS_PLUGIN_DIR`). The trust chain: the signature is verified once at
install; the printed sha256 is then pinned in the spec and enforced on every
launch, so the bytes that ran through cosign are the bytes that execute.

## Using a Plugin

Declare the target with the `plugin` kind. The binary's sha256 pin is
required — Rollops refuses to execute an unpinned or tampered binary:

```yaml
target:
  kind: plugin
  ref: acme/prod/exotic
  spec:
    binary: /usr/local/lib/rollops/plugins/exotic
    sha256: 4f5a…              # shasum -a 256 <binary>
    # everything else is your plugin's own configuration; it arrives
    # in the desired state spec
    region: eu-central
```

### Deploying files from the v1 release catalog

Declare `FileArtifact: true` in the manifest ceiling and return it from the
target's `Capabilities` method. For a file release, `DesiredState.Spec`
contains the exact file identified by `DesiredState.Checksum`. The plugin
reads deployment configuration from its operator-managed installation. Rollback
reapplies the saved file after the staged copy has been removed. Implement
read-only admission in `Plan` and return the deployed digest from `Inspect`
or `Observe` so Rollops can verify the deployment. Keep the installation
directory writable only by trusted operators.

To preview a rolling file deployment from a RolloutConfig, run
`rollops migrate config rollops.yaml --file-artifact dist/payload.bin` with
the release version, source repository, and source revision flags. For
example, with `ROLLOPS_PLUGIN_DIR=/usr/local/lib/rollops/plugins`, use
`/usr/local/lib/rollops/plugins/exotic` and its SHA-256 pin in the input.
The preview converts the path to the installed name `exotic` and records
the exact payload digest, size, and relative locator. Move any additional
target options into the operator-managed installation before migrating.
The preview runs offline. Catalog planning verifies the pin and checks
the plugin's declared file-artifact capability.

Per engine operation the host verifies the pin, launches the binary, completes
the handshake, calls Target v1 over gRPC on the Unix socket, and
tears the process down afterwards. A version or cookie mismatch, a missing
handshake, or a hash mismatch fails the operation before anything runs.

## Packaging

Ship a plugin as a plain binary plus its sha256. Recommended layout:

- install to `/usr/local/lib/rollops/plugins/<name>`
- publish `checksums.txt` next to your release artifacts
- operators copy the digest into the target spec's `sha256` field

Rebuilding the plugin changes the hash; update the pin in Git alongside the
binary rollout so the change is reviewed like any other desired-state change.

## Security model

A plugin is a subprocess that the daemon launches; treat it as you would any
binary you run as the daemon's user.

- **Binary integrity.** The `sha256` pin is verified before exec, and the
  path is symlink-resolved so the verified file is the executed file. One
  residual race remains: an attacker who can overwrite the binary's inode
  between the hash check and exec defeats the pin. Install plugins in a
  directory writable only by root (or the daemon's deploy user) — e.g.
  `/usr/local/lib/rollops/plugins/` on a trusted mount — never a
  world-writable or operator-writable location.
- **Provenance (signing).** Set `ROLLOPS_PLUGIN_PUBLIC_KEY` to a cosign public
  key (PEM) to additionally require a valid signature on every plugin binary —
  integrity (sha256) plus provenance (who signed it). Sign with cosign's
  key-based blob signing and ship the signature beside the binary as
  `<binary>.sig`:

  ```bash
  cosign sign-blob --key cosign.key --output-signature plugin.sig plugin
  # deploy: plugin, plugin.sig, and ROLLOPS_PLUGIN_PUBLIC_KEY=/etc/rollops/cosign.pub
  ```

  Verification is stdlib-only (ECDSA-P256, Ed25519, or RSA per the key type) —
  no sigstore dependency, so the daemon stays a single static binary. Keyless
  (Fulcio/Rekor) signing is not verified. When the env var is unset, signing is
  off and only the sha256 pin applies.
- **Secrets.** Plugins do **not** receive resolved secrets. `secret:<ref>`
  values in a plugin target's spec reach the plugin as the literal reference
  string, not the plaintext (secret resolution is reserved for first-party
  targets). A plugin that needs a credential should read it from its own
  environment or a path the operator controls, not from the target spec.
- **Trust.** A plugin runs with the daemon's privileges and can do anything
  that user can. Only run plugins you have reviewed or trust the publisher of,
  exactly as for the daemon binary itself.
