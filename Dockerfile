# rollopsd container image. Pure-Go build (modernc sqlite, no cgo) with the UI
# bundle embedded via go:embed, on a minimal Alpine base carrying kubectl — the
# Kubernetes target and traffic-router plugin drive the cluster through kubectl.
# Pinned by digest, with the tag kept in the comment so a human can still read what this is.
#
# A tag is mutable: golang:1.27-alpine resolves to whatever was last pushed under that name, so
# two builds of the same commit can use different compilers and neither says so. The digest makes
# the build reproducible and makes a base-image change a reviewable diff.
#
# The cost is that a pinned digest stops receiving base-image security patches until somebody
# bumps it, which trades one supply-chain risk for another — so this lands together with the
# Dependabot config that opens that bump as a pull request. A pin without something to move it
# is worse than a tag.
#
# Index digests, not per-architecture ones: both resolve to a manifest list covering amd64 and
# arm64, so this does not quietly restrict where the image can be built.
# golang:1.27-alpine
# TAG AND DIGEST, both, and the tag is not decoration.
#
# A bare `FROM golang@sha256:...` gives Dependabot no variant to stay within, so
# it resolves the bare name — `latest`, which is Debian — and writes that digest
# back. That is #152: the base moved from Alpine to Debian under a builder that
# runs `apk`, and every image build failed with "apk: not found" for three weeks
# under a commit message reading only "bump golang from 70b4654 to 0d1d3a7".
#
# With the tag present the updater can only move the digest WITHIN that tag, so
# the distro cannot change underneath. Naming it also gives a reviewer something
# to check; a bare digest swap is unreadable by design.
#
# The build stage runs on the build platform and cross-compiles for each target
# platform. Without --platform it ran once per target, so the linux/arm64 compile
# ran under QEMU emulation and took most of the release run. Go cross-compiles
# natively with CGO off; the flags and the version stamp are the same either way.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
# The APK repository has security fixes ahead of the published base layers.
RUN apk upgrade --no-cache \
 && apk add --no-cache git 'libcrypto3>=3.5.10-r0' 'libssl3>=3.5.10-r0' \
      'busybox>=1.38.0-r13'
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build \
    -ldflags "-s -w -X go.klarlabs.de/rollops/internal/version.Version=${VERSION}" \
    -o /out/rollopsd ./cmd/rollopsd

# alpine:3.25
# Tag + digest, same reasoning as the builder above. alpine:3.25 resolves to
# exactly this digest today, so naming it changes nothing about what is built —
# it only stops a future bump from moving the base somewhere else.
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
# Supplied by BuildKit for the platform being built. Declared here because ARG scope is
# per-stage: without this line TARGETARCH is empty in this stage and the kubectl download
# below would silently build a URL with a missing path segment.
ARG TARGETARCH
# Link this image to its source repo on GHCR (provenance + lets the repo's
# GITHUB_TOKEN inherit push access, so releases don't need a standing PAT).
LABEL org.opencontainers.image.source="https://github.com/klarlabs-studio/rollops"
# Who to contact about this image. Deliberately the org handle and not a mailbox:
# an address here is PII baked into every published layer, and the repo's issue
# tracker is the route that stays correct when maintainers change.
LABEL maintainer="klarlabs-studio"
# kubectl is verified against a pinned sha256, not merely downloaded.
#
# This binary is what drives the user's cluster: whatever lands here applies
# manifests, patches HTTPRoutes and shifts production traffic. An unverified
# download makes the image's integrity depend on the CDN object being what it was
# when the tag was written.
#
# Pinned rather than fetched from the adjacent .sha256 file, because a checksum
# retrieved from the same host as the artifact is not an independent check — a host
# able to serve a substituted binary can serve a matching digest with it. Pinning
# moves the trust decision to a reviewed commit.
#
# Rollops already holds plugin binaries to exactly this standard
# (pluginhost.VerifyArtifact refuses a plugin whose sha256 does not match the pin),
# so the image was the one place shipping an unpinned executable.
#
# Written to a file and checked, rather than piped into sha256sum. The verification is
# identical either way, but a pipe on a RUN line that also mentions curl matches the
# "remote script piped directly to shell" pattern (nox IAC-023, CWE-94) — and that rule is
# worth keeping sharp for the case where it is right, which is more valuable than winning
# the argument here with a waiver.
#
# One checksum per architecture, because the binary differs per architecture.
#
# This used to fetch linux/amd64 unconditionally, which made the image unrunnable on an arm64
# node: the amd64 kubectl crashes the Go runtime under emulation with "fatal error:
# lfstack.push", and the failure surfaces at the first reconcile rather than at startup. The
# base images are multi-arch, so the image built and advertised portability its contents did
# not have.
#
# Selected by TARGETARCH rather than by uname, so a cross-build produces the kubectl for the
# platform it is building *for* and not for the machine doing the building — which is the
# whole point on a CI runner emitting arm64 images from an amd64 host.
#
# An unrecognized architecture fails the build loudly. The alternative, defaulting to amd64,
# reproduces exactly the bug this replaces and hides it one layer deeper.
#
# To bump: set the version and both checksums, from
# https://dl.k8s.io/release/<version>/bin/linux/<arch>/kubectl.sha256
#
# kubectl supports API servers one minor version older or newer than itself, so
# this pin sets the range of clusters rollopsd can drive: v1.37 supports API
# servers 1.36 to 1.38. Moving it is an upgrade note in the CHANGELOG.
ARG KUBECTL_VERSION=v1.37.4
ARG KUBECTL_SHA256_AMD64=dbb78632a3ce9f64c5dbe98bf4200d3063ef67f806745cdf95caf0e1497f4ca8
ARG KUBECTL_SHA256_ARM64=266da77a984d697e61062c7e37ddfee81b95804913ea7e564a9188a04784d871
# cosign verifies signatures and SLSA provenance: at apply time (artifact gate)
# and before a release declared in Git is registered (ADR-0010). Pinned and
# checksum-verified exactly like kubectl. To bump: set the version and both
# checksums from https://github.com/sigstore/cosign/releases/download/<version>/cosign_checksums.txt
ARG COSIGN_VERSION=v3.1.7
ARG COSIGN_SHA256_AMD64=51c91de4d1a42872db0067b48518175e8cb08f6c1d53c21bdc8cb1c552f53afe
ARG COSIGN_SHA256_ARM64=c84ae4e7cf6e53144927a255cc74f160d737d916332d2e78eec681ec33b90977
# Keep the minimum fixed versions enforced even when rebuilding the same digest.
# A floor names one Alpine branch's package: after a base bump an old floor is
# met by every version of the new branch and enforces nothing. On a bump, check
# each floor against the new branch's APKINDEX and update the line below with
# them; cmd/rollopsd/image_test.go fails until it names the base's branch.
# apk floors checked against alpine 3.25
RUN apk upgrade --no-cache \
 && apk add --no-cache ca-certificates curl git sqlite \
      'busybox>=1.38.0-r13' 'musl>=1.2.6-r3' 'zlib>=1.4-r0' \
      'libcrypto3>=3.5.10-r0' 'libssl3>=3.5.10-r0' \
 && case "${TARGETARCH}" in \
      amd64) KUBECTL_SHA256="${KUBECTL_SHA256_AMD64}"; COSIGN_SHA256="${COSIGN_SHA256_AMD64}" ;; \
      arm64) KUBECTL_SHA256="${KUBECTL_SHA256_ARM64}"; COSIGN_SHA256="${COSIGN_SHA256_ARM64}" ;; \
      *) echo "unsupported TARGETARCH [${TARGETARCH}]: add its kubectl and cosign checksums" >&2; exit 1 ;; \
    esac \
 && curl -fsSLo /usr/local/bin/kubectl \
      "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${TARGETARCH}/kubectl" \
 && echo "${KUBECTL_SHA256}  /usr/local/bin/kubectl" > /tmp/kubectl.sha256 \
 && sha256sum -c /tmp/kubectl.sha256 \
 && rm /tmp/kubectl.sha256 \
 && chmod +x /usr/local/bin/kubectl \
 && curl -fsSLo /usr/local/bin/cosign \
      "https://github.com/sigstore/cosign/releases/download/${COSIGN_VERSION}/cosign-linux-${TARGETARCH}" \
 && echo "${COSIGN_SHA256}  /usr/local/bin/cosign" > /tmp/cosign.sha256 \
 && sha256sum -c /tmp/cosign.sha256 \
 && rm /tmp/cosign.sha256 \
 && chmod +x /usr/local/bin/cosign \
 && apk del curl \
 && apk add --no-cache tini \
 && adduser -D -u 10001 rollops \
 && mkdir -p /var/lib/rollops && chown rollops:rollops /var/lib/rollops
COPY --from=build /out/rollopsd /usr/local/bin/rollopsd
USER 10001
ENV ROLLOPS_DB=/var/lib/rollops/rollops.db \
    ROLLOPS_ADDR=:8080
EXPOSE 8080
# tini as PID 1, for one reason: to REAP ORPHANS.
#
# rollopsd shells out to git, and git forks its own transport helper. A cancelled
# fetch leaves that helper orphaned, and an orphan reparents to PID 1. A Go binary
# as PID 1 never reaps a child it did not start, so each one became a permanent
# zombie: ~11 PIDs/min, reaching the cgroup pids.max of 8050 in about twelve
# hours, after which EVERY reconcile failed with "cannot fork()" and no target in
# any watched project deployed — while the pod reported 1/1 Ready throughout.
#
# The process-group kill in internal/git removes the cause; this removes the
# CLASS, for any subprocess anything in this image ever forks. Both are wanted:
# the first stops git leaking, the second means the next tool that forks a helper
# does not reintroduce a twelve-hour outage.
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/rollopsd"]
