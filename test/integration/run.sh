#!/usr/bin/env bash
# Run the live integration tests against real SSH + FTP servers in Docker.
#   ./test/integration/run.sh
# The Kubernetes and dogfood tests run only against the context named in
# ROLLOPS_IT_KUBE_CONTEXT (a disposable cluster such as minikube); unset, they
# skip. The current kube context is never used.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
cd "$here"

key="$here/keys/id_test"

# Each run has a compose project of its own, so its teardown removes its own
# containers and nobody else's: not another checkout's run, not a stack that
# happens to share an image. Every compose call goes through compose(), which
# names the project and the compose file by its absolute path; the script
# changes directory before the tests, so a relative -f would miss. (The cosign
# step's docker pull/tag/push touch images only, never containers.)
compose_file="$here/docker-compose.test.yml"
project="rollops-it-$$"
compose() { docker compose -p "$project" -f "$compose_file" "$@"; }

# The dev Vault's root token is drawn at random for this run and never written
# down; compose hands it to the vault service, and it dies with the stack.
ROLLOPS_IT_VAULT_TOKEN="$(od -An -tx1 -N16 /dev/urandom | tr -d ' \n')"
export ROLLOPS_IT_VAULT_TOKEN

# Teardown runs however the run ends: tests pass or fail, setup fails, or the
# run is interrupted (INT) or terminated (TERM). It stops a running go test
# first, then takes the project down with its volumes. A failed teardown
# leaves servers with well-known credentials running, so it fails the run and
# says how to remove them, even when the tests passed (#378).
test_pid=""
teardown() {
  local status=$?
  trap - EXIT INT TERM
  if [ -n "$test_pid" ] && kill -0 "$test_pid" 2>/dev/null; then
    # go test's children first: go does not pass TERM on to the compiled test
    # binary, which would keep running against a stack being removed.
    pkill -TERM -P "$test_pid" 2>/dev/null || :
    kill -TERM "$test_pid" 2>/dev/null || :
    wait "$test_pid" 2>/dev/null || :
  fi
  local out
  if ! out="$(compose down -v --remove-orphans 2>&1)"; then
    echo "run.sh: teardown of compose project $project failed; its containers may still be running:" >&2
    echo "$out" >&2
    echo "run.sh: remove them with: docker compose -p $project -f $compose_file down -v" >&2
    [ "$status" -ne 0 ] || status=1
  fi
  exit "$status"
}
trap teardown EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
echo "compose project: $project"

# 1. Fresh SSH keypair for the test. keys/ is gitignored, so a fresh clone
# has no such directory: create it before writing keys into it. It stays
# readable: sshd (PUID 1000) reads id_test.pub through the bind mount, and the
# private keys are written 0600 by ssh-keygen and cosign.
mkdir -p "$here/keys"
rm -f "$key" "$key.pub"
ssh-keygen -t ed25519 -N "" -f "$key" -q

# 2. Bring the environment up.
compose up -d

# 3. Wait for SSH to accept the key (up to ~40s).
echo "waiting for sshd..."
for i in $(seq 1 40); do
  if ssh -i "$key" -p 2222 \
        -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
        -o ConnectTimeout=2 -o BatchMode=yes -o IdentitiesOnly=yes -o IdentityAgent=none \
        deploy@127.0.0.1 'mkdir -p /config/deploy && true' >/dev/null 2>&1; then
    echo "sshd ready"; break
  fi
  sleep 1
  [ "$i" = 40 ] && { echo "sshd did not come up"; compose logs ssh; exit 1; }
done

# 4. Wait for FTP to accept a real login (up to ~30s).
echo "waiting for ftp..."
for i in $(seq 1 30); do
  if curl -s --connect-timeout 2 -u deploy:deploypass "ftp://127.0.0.1/" >/dev/null 2>&1; then
    echo "ftp ready"; break
  fi
  sleep 1
  [ "$i" = 30 ] && { echo "ftp did not come up"; compose logs ftp; exit 1; }
done

# 5. Vault: wait for the dev server, write a KV v2 secret.
echo "waiting for vault..."
for i in $(seq 1 30); do
  if curl -s -o /dev/null "http://127.0.0.1:8200/v1/sys/health"; then echo "vault ready"; break; fi
  sleep 1
  [ "$i" = 30 ] && { echo "vault did not come up"; compose logs vault; exit 1; }
done
# The header goes in on stdin, so the token is not among curl's arguments. A
# here-string, not a pipe: under pipefail a pipe fails with SIGPIPE (141)
# whenever curl exits before reading it, which is a matter of timing (#412).
curl -s -H @- -X POST <<<"X-Vault-Token: $ROLLOPS_IT_VAULT_TOKEN" \
  -d '{"data":{"password":"s3cr3t-live"}}' \
  "http://127.0.0.1:8200/v1/secret/data/myapp" >/dev/null

# 5b. Prometheus: wait for the HTTP API.
echo "waiting for prometheus..."
for i in $(seq 1 30); do
  if curl -s -o /dev/null "http://127.0.0.1:9090/-/ready"; then echo "prometheus ready"; break; fi
  sleep 1
  [ "$i" = 30 ] && { echo "prometheus did not come up"; compose logs prometheus; exit 1; }
done

# 6. cosign: push a signed and an unsigned image to the local registry.
cosign_pub=""; signed_image=""; unsigned_image=""
if command -v cosign >/dev/null 2>&1; then
  echo "setting up cosign..."
  echo "waiting for registry..."
  for i in $(seq 1 20); do curl -s -o /dev/null "http://127.0.0.1:5050/v2/" && break; sleep 1; done

  docker pull -q alpine:3.20 >/dev/null
  docker tag alpine:3.20 localhost:5050/signed:latest
  docker tag alpine:3.20 localhost:5050/unsigned:latest
  docker push -q localhost:5050/signed:latest   >/dev/null
  docker push -q localhost:5050/unsigned:latest >/dev/null

  keydir="$here/keys"
  rm -f "$keydir/cosign.key" "$keydir/cosign.pub"
  ( cd "$keydir" && COSIGN_PASSWORD="" cosign generate-key-pair >/dev/null 2>&1 )
  COSIGN_PASSWORD="" cosign sign --key "$keydir/cosign.key" --yes \
    --allow-http-registry localhost:5050/signed:latest >/dev/null 2>&1

  cosign_pub="$keydir/cosign.pub"
  signed_image="localhost:5050/signed:latest"
  unsigned_image="localhost:5050/unsigned:latest"
fi

# 7. Run the tagged integration tests. In the background with `wait`, so an
# INT or TERM reaches the traps at once instead of after the tests finish.
cd "$repo"
SSH_HOST=127.0.0.1 SSH_PORT=2222 SSH_USER=deploy SSH_KEY="$key" SSH_DEPLOY_PATH=/config/deploy/app \
FTP_HOST=127.0.0.1 FTP_PORT=21 FTP_USER=deploy FTP_PASSWORD=deploypass FTP_DEPLOY_PATH=index.html \
VAULT_ADDR=http://127.0.0.1:8200 VAULT_TOKEN="$ROLLOPS_IT_VAULT_TOKEN" \
PROM_ADDR=http://127.0.0.1:9090 \
COSIGN_PUB="$cosign_pub" COSIGN_SIGNED_IMAGE="$signed_image" COSIGN_UNSIGNED_IMAGE="$unsigned_image" \
  go test -tags integration -count=1 -v ./test/integration/... &
test_pid=$!
wait "$test_pid"
