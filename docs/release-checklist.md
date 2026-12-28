# Release Checklist

Use this before tagging an OSS release.

## Local Gate

```sh
(cd internal/ui/web && npm ci)
make release-check
```

This runs:

- UI TypeScript typecheck.
- UI bundle rebuild.
- Example config validation.
- Systemd/package helper validation.
- Cross-platform release archive generation and checksum verification.
- Go formatting check, vet, tests, and binary build.

The build injects git-derived version metadata into `bin/rollops version` and
`bin/rollopsd version`.

`make dist` writes `dist/rollops_<version>_<os>_<arch>.tar.gz` archives and
`dist/checksums.txt`. Each archive contains both binaries plus README,
changelog, the v1 guides and protobuf contracts, a v1 GitOps example, and
systemd install assets.

## Optional Live Gate

```sh
make integration
```

The integration harness exercises live SSH and FTP targets and skips optional
Kubernetes, Vault, and cosign checks when their local infrastructure is absent.

The Kubernetes and dogfood tests create and delete namespaces. They run only
against the context named in `ROLLOPS_IT_KUBE_CONTEXT` and skip when it is
unset; kubectl's current context is never used. Name a disposable cluster, and
keep production contexts out of the kubeconfig the checklist runs under:

```sh
export KUBECONFIG="$(mktemp)"
minikube start -p rollops-it
ROLLOPS_IT_KUBE_CONTEXT=rollops-it make integration
```

## Manual Smoke

Run the [v1 first-run guide](first-run.md) against a disposable Kubernetes
cluster. Verify the deployment and its timeline. Start the daemon with
`make run-daemon` using the rehearsal database. Open `/ui`, check the dashboard
attention queue, and run the daemon-mode `doctor` probe below.

```sh
ROLLOPS_DAEMON=127.0.0.1:8090 ROLLOPS_TOKEN=devtoken bin/rollops doctor
```

## Before Tagging

- For the first stable v1 tag, verify the transport, GitOps, target, and
  upgrade rehearsals in [ADR-0008](adr/0008-first-v1-cutover.md).
- Confirm `README.md` quickstart matches the shipped binaries and env names.
- Confirm `CHANGELOG.md` describes the release, under a `## vX.Y.Z - <title>`
  heading for the tag: the release run publishes that section as the release
  notes and stops before publishing anything if it is missing.
  `scripts/release-notes.sh vX.Y.Z` prints what will be published.
- Confirm `dist/checksums.txt` verifies with `cd dist && shasum -a 256 -c checksums.txt`.
- Confirm `docs/first-run.md`, `docs/deploy-systemd.md`,
  `docs/security-rbac.md`, `docs/oidc-auth.md`,
  `docs/target-plugins.md`, `docs/image-automation.md`,
  `docs/studio-boundary.md`, `docs/optional-integrations.md`,
  `docs/multi-instance.md`,
  `docs/database-rollback.md`, `docs/risk-history.md`, and
  `docs/metric-analysis.md` still match behavior.

## After Tagging: Verify the Release Before Pinning It

The release run signs the image and attests its provenance keyless, by the
release workflow's identity for the tag, and fails if either does not verify.
`:latest` moves only after that. Check the same thing yourself before a pin
PR, against the index digest you will pin. Never pin a digest that fails
these checks.

One read-only command runs all of them, and the negative checks that must
fail, and compares the release notes with the tag's CHANGELOG section. It
prints one line per check, names its download directory, and exits non-zero
when any check fails:

```sh
scripts/verify-release.sh "$TAG"
```

The commands below are what it runs, for reading and for checking by hand.

```sh
TAG=v1.5.0
DIGEST=sha256:...   # the multi-arch index: docker buildx imagetools inspect ghcr.io/klarlabs-studio/rollopsd:$TAG
IDENTITY="https://github.com/klarlabs-studio/rollops/.github/workflows/release.yml@refs/tags/$TAG"
ISSUER=https://token.actions.githubusercontent.com

# The signature.
cosign verify "ghcr.io/klarlabs-studio/rollopsd@$DIGEST" \
  --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER"

# The provenance: signed by the same identity, naming the tagged commit.
cosign verify-attestation --type https://slsa.dev/provenance/v1 "ghcr.io/klarlabs-studio/rollopsd@$DIGEST" \
  --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER" |
  jq -r '.payload | @base64d | fromjson | .predicate.buildDefinition.resolvedDependencies[].digest.gitCommit'
git rev-parse "$TAG^{commit}"   # must print the same commit

# The binaries: the checksum manifest's signature, then the archives.
gh release download "$TAG" --repo klarlabs-studio/rollops --pattern 'checksums.txt*' --pattern '*.tar.gz' --dir "rollops-$TAG"
cosign verify-blob --bundle "rollops-$TAG/checksums.txt.bundle" \
  --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER" "rollops-$TAG/checksums.txt"
(cd "rollops-$TAG" && shasum -a 256 -c checksums.txt --ignore-missing)

# The SBOMs. Each archive's SBOM is named in checksums.txt, so the check above
# covers it once it is downloaded beside the archives.
gh release download "$TAG" --repo klarlabs-studio/rollops --pattern '*.sbom.json' --dir "rollops-$TAG"
(cd "rollops-$TAG" && shasum -a 256 -c checksums.txt --ignore-missing)
# Each platform image carries its own signed CycloneDX attestation, on the
# platform digest, not on the index.
for platform in linux/amd64 linux/arm64; do
  PLATFORM_DIGEST=$(docker buildx imagetools inspect --raw "ghcr.io/klarlabs-studio/rollopsd@$DIGEST" |
    jq -r --arg os "${platform%/*}" --arg arch "${platform#*/}" \
      '.manifests[] | select(.platform.os == $os and .platform.architecture == $arch) | .digest')
  cosign verify-attestation --type cyclonedx "ghcr.io/klarlabs-studio/rollopsd@$PLATFORM_DIGEST" \
    --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER" |
    jq -r '.payload | @base64d | fromjson | .subject[].digest.sha256'   # must print $PLATFORM_DIGEST without "sha256:"
done
```

The pin PR names the digest and says that all four checks passed: signature,
provenance, binaries and SBOMs. Merging the pin PR does not update a running
rollopsd: rollopsd does not deploy itself, so apply the merged manifest by hand,
after the backup the release's upgrade notes ask for. v1.5.0 and earlier carry no SBOMs. The
image's BuildKit provenance inside the index is unsigned and is not relied on.
