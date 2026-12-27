#!/usr/bin/env bash
# Verifies a published release before it is pinned, read-only: the image's
# signature and provenance, the signed checksums of the binaries, the SBOMs,
# the release notes, and the negative checks that must fail. It prints one
# line per check and fails when any check fails. Nothing is pushed, signed or
# changed; downloads go to a new temporary directory, which it names.
#
# Usage: scripts/verify-release.sh <tag>
# Needs: cosign, syft, gh, docker (buildx), jq, git, shasum, tar.
set -uo pipefail

passed=0 failed=0
pass() { echo "PASS  $*"; passed=$((passed + 1)); }
fail() { echo "FAIL  $*"; failed=$((failed + 1)); }
skip() { echo "SKIP  $*"; }
check() { local name=$1; shift; if "$@" >/dev/null 2>&1; then pass "$name"; else fail "$name"; fi; }

# refused <name> <reason> <command…>: a negative check. It passes only when
# the command fails and its error names <reason>, the refusal the check is
# about. Any other failure (a dropped connection, a missing login) proves
# nothing and fails as "could not be judged".
refused() {
  local name=$1 reason=$2 err
  shift 2
  if err=$("$@" 2>&1 >/dev/null); then
    fail "$name (passed, must fail)"
  elif [[ "$err" == *"$reason"* ]]; then
    pass "$name (refused: $reason)"
  else
    fail "$name could not be judged: $(printf '%s\n' "$err" | tail -1)"
  fi
}
# The refusals cosign gives: a valid signature by another identity, and no
# attestation of the asked type.
another_identity() { echo "expected SAN value \"$1\""; }
NO_SBOM="none of the attestations matched the predicate type: cyclonedx"

# binary_version <signed> <matched> <archive> <host>: runs the downloaded
# binary only when checksums.txt's signature and its checksums both passed.
binary_version() {
  local signed=$1 matched=$2 archive=$3 host=$4 binary out
  if [[ "$signed" != yes || "$matched" != yes ]]; then
    skip "the $host binary was not run: checksums.txt's signature or checksums did not pass"
    failed=$((failed + 1))
    return
  fi
  mkdir -p bin && tar -xzf "$archive" -C bin
  binary=$(find bin -name rollops -type f | head -1)
  out=$("${binary:-bin/rollops}" version 2>&1 | head -1)
  [[ "$out" == *"$TAG"* ]] && pass "the $host binary says $TAG ($out)" || fail "the $host binary says '$out'"
}

[[ -z "${VERIFY_RELEASE_FUNCTIONS_ONLY:-}" ]] || return 0 2>/dev/null || exit 0

usage() {
  echo "usage: scripts/verify-release.sh <tag>   (a release tag, vX.Y.Z)" >&2
  exit 2
}
[[ $# -eq 1 ]] || usage
TAG=$1
[[ "$TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || usage

missing=()
for tool in cosign syft gh docker jq git shasum tar; do
  command -v "$tool" >/dev/null 2>&1 || missing+=("$tool")
done
if ((${#missing[@]})); then
  echo "verify-release.sh: missing tools: ${missing[*]}" >&2
  exit 1
fi

ROOT=$(cd "${BASH_SOURCE[0]%/*}/.." && pwd)
REPO=klarlabs-studio/rollops
IMG=ghcr.io/klarlabs-studio/rollopsd
ISSUER=https://token.actions.githubusercontent.com
PLATFORMS="linux/amd64 linux/arm64" # release.yml's image platforms
identity() { echo "https://github.com/$REPO/.github/workflows/release.yml@refs/tags/$1"; }
IDENTITY=$(identity "$TAG")

index_digest() { docker buildx imagetools inspect "$IMG:$1" --format '{{json .Manifest.Digest}}' 2>/dev/null | tr -d '"'; }

W=$(mktemp -d "${TMPDIR:-/tmp}/verify-release-$TAG.XXXXXX")
cd "$W" || exit 1
echo "verifying $TAG in $W"

# The tag's commit and the release before it, from the public repository.
REMOTE=https://github.com/$REPO.git
COMMIT=$(git ls-remote "$REMOTE" "refs/tags/$TAG^{}" | cut -f1)
[[ -n "$COMMIT" ]] || COMMIT=$(git ls-remote "$REMOTE" "refs/tags/$TAG" | cut -f1)
git ls-remote --tags --refs "$REMOTE" 'v*' | sed 's|.*refs/tags/||' |
  grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sort -V >tags.txt
PREVIOUS=$(grep -x -B1 "$TAG" tags.txt | grep -vx "$TAG" | tail -1)
NEWEST=$(tail -1 tags.txt)
DIGEST=$(index_digest "$TAG")
echo "tag commit:   ${COMMIT:-?}"
echo "index digest: ${DIGEST:-?}"
echo "previous:     ${PREVIOUS:-none}"
[[ -n "$COMMIT" && -n "$DIGEST" ]] || { fail "the tag and its image exist"; echo "$passed passed, $failed failed"; exit 1; }

echo "== image signature and provenance"
check "the index is signed by the tag's release run" \
  cosign verify "$IMG@$DIGEST" --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER"
cosign verify-attestation "$IMG@$DIGEST" --type https://slsa.dev/provenance/v1 \
  --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER" >slsa.jsonl 2>/dev/null
payload() { jq -r ".payload | @base64d | fromjson | $1" "$2" 2>/dev/null | sort -u; }
got=$(payload '.predicate.buildDefinition.resolvedDependencies[].digest.gitCommit // empty' slsa.jsonl)
[[ "$got" == "$COMMIT" ]] && pass "the provenance names the tag's commit" || fail "the provenance names commit '${got}', the tag is $COMMIT"
got=$(payload '.predicate.runDetails.builder.id' slsa.jsonl)
[[ "$got" == "$IDENTITY" ]] && pass "the provenance's builder is the release run" || fail "the provenance's builder is '${got}'"
got=$(payload '.subject[].digest.sha256' slsa.jsonl)
[[ "sha256:$got" == "$DIGEST" ]] && pass "the provenance's subject is the index" || fail "the provenance's subject is sha256:${got}"

echo "== release files"
gh release download "$TAG" -R "$REPO" -D files >/dev/null 2>&1 || fail "download the release files"
ls files | sort >assets.txt
signed=no matched=no
if cosign verify-blob files/checksums.txt --bundle files/checksums.txt.bundle \
  --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER" >/dev/null 2>&1; then
  signed=yes; pass "checksums.txt is signed by the tag's release run"
else
  fail "checksums.txt is signed by the tag's release run"
fi
if (cd files && shasum -a 256 -c checksums.txt) >/dev/null 2>&1; then
  matched=yes; pass "every file named in checksums.txt matches"
else
  fail "every file named in checksums.txt matches"
fi
archives=$(grep -cE '\.(tar\.gz|zip)$' assets.txt)
sboms=$(grep -cE '\.sbom\.json$' assets.txt)
named=$(wc -l <files/checksums.txt | tr -d ' ')
((archives > 0 && archives == sboms)) && pass "$archives archives, each with an SBOM" || fail "$archives archives, $sboms SBOMs"
((named == archives + sboms)) && pass "checksums.txt names every archive and SBOM" || fail "checksums.txt names $named files"
other=$(grep -vE '\.(tar\.gz|zip)$|\.sbom\.json$|^checksums\.txt(\.bundle)?$' assets.txt)
[[ -z "$other" ]] && pass "nothing else is attached" || fail "unexpected files: $other"
shopt -s nullglob # no SBOM file means no SBOM line; the count above already failed
for s in files/*.sbom.json; do
  format=$(jq -r .bomFormat "$s")
  version=$(jq -r '.components[]? | select(.name == "go.klarlabs.de/rollops") | .version' "$s" | head -1)
  [[ "$format" == CycloneDX && "$version" == "$TAG" ]] &&
    pass "${s#files/} is CycloneDX, rollops at $TAG" || fail "${s#files/}: format $format, rollops at $version"
done

echo "== release notes"
# Trailing spaces and trailing empty lines are not content; anything else is.
trim() { sed -e 's/[[:space:]]*$//' | awk 'NF { for (; blank > 0; blank--) print ""; print; next } { blank++ }'; }
gh release view "$TAG" -R "$REPO" --json body -q .body | trim >notes-published.md
gh api "repos/$REPO/contents/CHANGELOG.md?ref=$TAG" -q .content | base64 -d >CHANGELOG-at-tag.md 2>/dev/null
"$ROOT/scripts/release-notes.sh" "$TAG" CHANGELOG-at-tag.md 2>/dev/null | trim >notes-expected.md
if [[ -s notes-expected.md ]] && diff -q notes-expected.md notes-published.md >/dev/null; then
  pass "the release notes are the tag's CHANGELOG section"
else
  fail "the release notes differ from the tag's CHANGELOG section (diff $W/notes-expected.md $W/notes-published.md)"
fi

echo "== platform images and their SBOM attestations"
docker buildx imagetools inspect --raw "$IMG@$DIGEST" >index.json
for platform in $PLATFORMS; do
  p=$(jq -r --arg os "${platform%/*}" --arg arch "${platform#*/}" \
    '.manifests[] | select(.platform.os == $os and .platform.architecture == $arch) | .digest' index.json)
  [[ -n "$p" ]] || { fail "$platform is in the index"; continue; }
  att=att-${platform#*/}.jsonl
  check "$platform's SBOM attestation is signed by the release run" \
    cosign verify-attestation "$IMG@$p" --type cyclonedx --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER"
  cosign verify-attestation "$IMG@$p" --type cyclonedx --certificate-identity "$IDENTITY" \
    --certificate-oidc-issuer "$ISSUER" >"$att" 2>/dev/null
  got=$(payload '.subject[].digest.sha256' "$att")
  [[ "sha256:$got" == "$p" ]] && pass "$platform's SBOM is about $platform's own digest" || fail "$platform's SBOM subject is sha256:${got}"
  jq -r '.payload | @base64d | fromjson | .predicate.components[] | "\(.name)@\(.version)"' "$att" | sort -u >attached.txt
  syft scan "registry:$IMG@$p" -q -o cyclonedx-json 2>/dev/null | jq -r '.components[] | "\(.name)@\(.version)"' | sort -u >scanned.txt
  [[ -s attached.txt ]] && diff -q attached.txt scanned.txt >/dev/null &&
    pass "$platform's attached SBOM matches a fresh syft scan" || fail "$platform's attached SBOM differs from a fresh syft scan"
  if [[ -n "$PREVIOUS" ]]; then
    refused "$platform's SBOM with $PREVIOUS's identity" "$(another_identity "$(identity "$PREVIOUS")")" cosign verify-attestation "$IMG@$p" --type cyclonedx \
      --certificate-identity "$(identity "$PREVIOUS")" --certificate-oidc-issuer "$ISSUER"
  fi
done

echo "== negative checks"
refused "an SBOM attestation on the index" "$NO_SBOM" \
  cosign verify-attestation "$IMG@$DIGEST" --type cyclonedx --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER"
if [[ -n "$PREVIOUS" ]]; then
  refused "the index with $PREVIOUS's identity" "$(another_identity "$(identity "$PREVIOUS")")" \
    cosign verify "$IMG@$DIGEST" --certificate-identity "$(identity "$PREVIOUS")" --certificate-oidc-issuer "$ISSUER"
  old=$(index_digest "$PREVIOUS")
  if [[ -n "$old" ]]; then
    refused "$PREVIOUS's index with $TAG's identity" "$(another_identity "$IDENTITY")" \
      cosign verify "$IMG@$old" --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER"
  else
    fail "$PREVIOUS's image exists, for the negative check"
  fi
else
  fail "a previous release exists, for the negative checks"
fi

echo "== latest and version"
if [[ "$TAG" == "$NEWEST" ]]; then
  [[ "$(index_digest latest)" == "$DIGEST" ]] && pass ":latest is $TAG" || fail ":latest is not $TAG"
else
  skip ":latest ($TAG is not the newest release, $NEWEST is)"
fi
case "$(uname -s)/$(uname -m)" in
  Darwin/arm64) host=darwin_arm64 ;; Linux/x86_64) host=linux_amd64 ;; Linux/aarch64 | Linux/arm64) host=linux_arm64 ;; *) host= ;;
esac
archive=$(grep -E "_${host}\.tar\.gz$" assets.txt | head -1)
if [[ -n "$host" && -n "$archive" ]]; then
  binary_version "$signed" "$matched" "files/$archive" "$host"
else
  skip "the binary's version (no archive for this machine)"
fi

echo "$passed passed, $failed failed"
((failed == 0))
