# ADR-0013 — A watch can trust its own signing key

- **Status:** proposed
- **Date:** 2026-12-10
- **Spec:** `docs/architecture/rollops-next.md` §12 · ADR-0010
- **Invariants touched:** INV-004, INV-005, INV-012
- **Decides:** which public key admits a watch's declared releases when its
  images are not signed with the fleet key

## Context

ADR-0010 admits a release declared in Git when its image signature and SLSA
provenance verify. The verifier has **one** authority: `ROLLOPS_COSIGN_KEY`, or
one keyless identity, for every watch.

The fleet does not have one signer. kraftsport-coach cuts releases on a
workstation and signs them with its own release key
(`deploy/cosign-release.pub` in that repository). Its images carry kiln
provenance of the right commit, but the signature and the provenance are made
with that key, so the fleet key refuses both. kraftsport-coach can never declare
an OCI image release. It stays on its cutover manifest bundles, and image
automation cannot move it.

## Decision

### 1. The operator gives a watch its own public key

A watch entry may set `admissionKeyFile`: an absolute path to a mounted public
key, for example from a ConfigMap.

```json
{
  "name": "kraftsport-coach",
  "url": "https://github.com/klarlabs-studio/kraftsport-coach",
  "admissionKeyFile": "/etc/rollops/watch-keys/kraftsport-coach.pub",
  "catalogBatch": [ "…" ]
}
```

- The key comes only from the operator's watch configuration. A declaration
  cannot carry a key. `DesiredRelease` is decoded with unknown fields
  disallowed, so a repository that writes one is refused.
- When the configuration loads, the file must hold exactly one PEM
  `PUBLIC KEY` that parses, and no private key of any kind. Otherwise the daemon
  does not start with that configuration.

### 2. The key replaces the fleet authority for that watch, and only that watch

For a watch with a key, admission authenticates the signature and the provenance
with that key alone:

- The fleet key and any keyless identity are not consulted. The watch key does
  not widen what the fleet admits, and the fleet key does not vouch for the
  watch.
- The rest of admission is unchanged. `ROLLOPS_PROVENANCE_BUILDERS`, the join
  to the declared commit and repository (ADR-0010), and the source gate all
  apply. The source gate joins its verdict to the provenance the watch key
  verified.
- Every member of a `catalogBatch` belongs to its watch and uses the watch's
  key. A key never applies to another watch's declarations.
- Image automation's candidate check (`AdmitBuilt`) uses the same per-watch
  admission. A watch never proposes an image its own key cannot admit.

A watch without `admissionKeyFile` is admitted exactly as before. The fleet
admission remains the default.

### 3. Fail closed

- If no admission is configured (no fleet key or identity, or no builder
  policy), a watch's key does not configure one. Its declarations are refused,
  as before.
- A watch key cannot be used without the matching verifier, for example in an
  embedding that wires no factory. Its declarations are then refused with the
  watch and key named. They are never verified with the fleet key.
- A daemon older than this ADR ignores the unknown watch field and verifies
  with the fleet key. A watch that needs its own key is then refused, not
  admitted.

## Scope

This changes **declaration admission** only. The deploy-time artifact gate
(`ROLLOPS_ARTIFACT_GATE`) still verifies every deployed image with the fleet
authority. A watch with its own key therefore needs that gate off, as
production runs today, or a follow-up that gives the gate the same per-watch
scope.

## Consequences

- kraftsport-coach can declare its running v0.37.0 as an OCI image release,
  and image automation can propose v0.37.1 against its own key.
- Trust stays scoped: compromising one repository's release key admits images
  for that repository's watch only.
- Rotating a watch key means replacing the mounted file and restarting the
  daemon. A list of keys per watch, for overlap during rotation, is not part of
  this decision.

## Alternatives rejected

- **Sign kraftsport-coach with the fleet key.** That needs the fleet private key
  on another workstation and re-signing published releases. It ends the
  repository's own key ownership, and it spreads the fleet key further.
- **A global list of trusted keys.** Any listed key would admit any watch's
  images, which widens trust for every repository to admit one.
- **A key named in the declaration.** A repository could then choose who it
  trusts, which defeats admission.
