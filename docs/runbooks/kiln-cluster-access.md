# Kiln cluster access: least-privilege kubeconfigs

This supervisor-run procedure reduces the production access used by Kiln and
agent sessions during the transition to SOPS + age. It follows
[delivery-chain finding F1](https://github.com/klarlabs-studio/rollops/pull/383).
Kiln retains `KILN_COSIGN_KEY=k8s://signing/cosign-key` throughout the cutover.

Run from the repository root in an owner-controlled Bash terminal with
`kubectl` and `jq`. Keep shell tracing off. Run one step at a time and stop
at any failed check. Record timestamps, box labels and verified artifact
digests in the operator's change log. Keep credentials and kubeconfig contents
out of logs, chat and Git.

## 1. Apply the RBAC

Select the known production context from the existing admin file. Record the
production `kube-system` UID privately and compare it to the owner's known
production UID. Prepare a private, explicitly approved list of application
namespaces using the live workload inventory and the production watch
configuration. Exclude signing and platform namespaces. The list also sets
the observer's initial default namespace through its first entry.

```bash
set +x
umask 077
rbac=deploy/rbac/least-privilege
admin_config="$HOME/.kube/config"
read -r -p 'Production context: ' prod_context
admin() { kubectl --kubeconfig "$admin_config" --context "$prod_context" "$@"; }

admin get namespace kube-system -o jsonpath='{.metadata.uid}{"\n"}'
admin get namespaces
admin get deployments.apps -A \
  -o custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name
read -r -a app_namespaces -p 'Approved app namespaces, space-separated: '
```

Check that the allowlist is nonempty and that each namespace already exists.
Use the three files individually so the RoleBinding always receives an
explicit namespace. The observer's ClusterRole is a reusable rule set with a
RoleBinding in each approved namespace. Server dry-run exercises admission
without persistence.

```bash
admin apply --dry-run=server -f "$rbac/kiln-signer.yaml" -f "$rbac/observer.yaml"
for ns in "${app_namespaces[@]}"; do
  admin -n "$ns" apply --dry-run=server -f "$rbac/observer-binding.yaml" || break
done
```

After reviewing every dry-run result, apply in the same order. Check that the
named resources are absent beforehand. Resolve any existing objects or
bindings with the owner before proceeding so rollback only removes this
change. Run the [authorization checks](#authorization-checks) before
minting tokens.

```bash
admin apply -f "$rbac/kiln-signer.yaml" -f "$rbac/observer.yaml"
for ns in "${app_namespaces[@]}"; do
  admin -n "$ns" apply -f "$rbac/observer-binding.yaml" || break
done
```

**Rollback.** Once no box or observer client relies on these identities, delete
the observer RoleBindings in the same namespaces with
`admin -n "$ns" delete -f "$rbac/observer-binding.yaml" --ignore-not-found`.
Then run
`admin delete -f "$rbac/observer.yaml" -f "$rbac/kiln-signer.yaml" --ignore-not-found`.
If the apply stopped partway, check which objects were created and remove only
those. The existing `signing` namespace and `cosign-key` Secret are outside
these manifests.

## 2. Generate the two kubeconfigs

Use the function below to stage a candidate file, preserving the production
TLS endpoint and CA and including only the new ServiceAccount token. It
requires the existing production kubeconfig to use a verified CA. The API
sets the actual expiration, which the function displays separately. Start
with a 24-hour request and use the returned expiration to schedule rotation.

```bash
stage_kubeconfig() (
  set -euo pipefail
  umask 077
  namespace=$1 account=$2 default_namespace=$3 candidate=$4
  [[ ! -e "$candidate" && ! -L "$candidate" ]] || exit 1
  view_field() {
    admin config view --minify --flatten --raw -o "jsonpath=$1"
  }

  server=$(view_field '{.clusters[0].cluster.server}') || exit 1
  ca=$(view_field '{.clusters[0].cluster.certificate-authority-data}') || exit 1
  tls_name=$(view_field '{.clusters[0].cluster.tls-server-name}') || exit 1
  insecure=$(view_field '{.clusters[0].cluster.insecure-skip-tls-verify}') || exit 1
  [[ "$server" == https://* && -n "$ca" && "$insecure" != true ]] || exit 1

  tmp=$(mktemp -d "$HOME/.kube/.kiln-token.XXXXXXXX") || exit 1
  trap 'rm -rf "$tmp"' EXIT
  admin -n "$namespace" create token "$account" --duration=24h -o json > "$tmp/token" || exit 1
  jq -er '.status.expirationTimestamp | select(type == "string" and length > 0)
    | "Token expires at " + .' "$tmp/token" || exit 1
  jq -e --arg server "$server" --arg ca "$ca" --arg tls "$tls_name" \
    --arg account "$account" --arg ns "$default_namespace" '
      .status.token as $token
      | select(($token | type == "string") and ($token | length > 0))
      | {
          apiVersion: "v1", kind: "Config",
          clusters: [{name: "production", cluster: (
            {server: $server, "certificate-authority-data": $ca}
            + (if $tls == "" then {} else {"tls-server-name": $tls} end)
          )}],
          contexts: [{name: "production", context: {
            cluster: "production", user: $account, namespace: $ns
          }}],
          "current-context": "production",
          users: [{name: $account, user: {token: $token}}]
        }
    ' "$tmp/token" > "$tmp/config" || exit 1
  chmod 600 "$tmp/config" || exit 1
  mv "$tmp/config" "$candidate"
)

signer="$HOME/.kube/kiln-signer.config"
observer="$HOME/.kube/observer.config"
stage_kubeconfig signing kiln-signer signing "$signer.next"
stage_kubeconfig rollops-system observer "${app_namespaces[0]}" "$observer.next"
kubectl --kubeconfig "$signer.next" -n signing auth can-i get secrets/cosign-key
kubectl --kubeconfig "$observer.next" -n "${app_namespaces[0]}" auth can-i list pods
```

Require `yes` for both. Also use each candidate kubeconfig to confirm that
`auth can-i list secrets -n signing` returns `no` with exit status 1. Confirm
that `$signer` and `$observer` are free paths before moving the validated
candidates into place with `mv "$signer.next" "$signer"` and
`mv "$observer.next" "$observer"`. Both files already have mode `0600`.
Use the recorded expiration to ensure both tokens will last through cutover
and its rollback window.

**Rollback.** Before any consumer switches, remove the new files and any
unused candidates. Deleting a kubeconfig removes its local token copy. If a
token must be invalidated before expiration, first migrate any active
consumers away, then delete the affected ServiceAccount and reapply its
manifest before requesting fresh tokens.

## 3. Switch all eight Kiln LaunchAgents, one box at a time

Inspect the eight `~/Library/LaunchAgents/de.klarlabs.kiln.*.plist` jobs in the
owner's logged-in GUI session. Keep the existing default admin kubeconfig
available throughout this step. Agree on a window with no new release
triggers for the box being changed, wait until it has no active or queued
job, and save its original plist in a private rollback directory outside
Git. Verify the plist's `Label` and that the job is loaded in the owner's
`gui/$(id -u)` domain. Preserve all other plist settings and keep
`KILN_COSIGN_KEY` as it is.

For each reviewed plist, set `plist` to its absolute path and use a separate
private backup file for that label. Stage and lint the replacement before
unloading the job.

```bash
box_domain="gui/$(id -u)"
backup_dir=$(mktemp -d "$HOME/.kube/.kiln-box-plists.XXXXXXXX")  # Once for all eight
```

```bash
label=$(/usr/libexec/PlistBuddy -c 'Print :Label' "$plist")
launchctl print "$box_domain/$label" >/dev/null
cp -p "$plist" "$backup_dir/$label.plist"
chmod 600 "$backup_dir/$label.plist"
candidate=$(mktemp "${plist}.new.XXXXXXXX")
cp -p "$plist" "$candidate"
plutil -replace EnvironmentVariables.KUBECONFIG -string "$signer" "$candidate" ||
  plutil -insert EnvironmentVariables.KUBECONFIG -string "$signer" "$candidate"
plutil -lint "$candidate"
```

After the staging checks pass, run these commands in order for that box.

```bash
launchctl bootout "$box_domain/$label" &&
mv "$candidate" "$plist" &&
launchctl bootstrap "$box_domain" "$plist" &&
launchctl print "$box_domain/$label" >/dev/null
```

Release the hold for that box and confirm a healthy poll. Where supported,
use Kiln's `KILN_DRY=1` in an isolated rehearsal with no shared run state to
check the publish plan. Dry mode skips cosign. For each box that publishes
with this key, run the next approved release through the reloaded LaunchAgent
or use an approved publish test target. Confirm the new Kiln run reports
signing success, then verify its registry digest with the public key for
that release.

```bash
cosign verify --key "$reviewed_public_key" "$published_digest_ref"
```

Use a digest reference such as `repository@sha256:…` and the existing public
trust configuration for that repository. Verify any attestations normally
required by that pipeline. For boxes without a Kiln publishing path, verify
a healthy poll and a normal gate run. Require all eight plist migrations and
the real signed publishes before changing the default kubeconfig.

**Rollback.** Hold new triggers and drain the affected box. If loaded, boot
out the job with `launchctl bootout "$box_domain/$label"`. Copy the
label's private backup to a temporary file beside the live plist, lint it,
and atomically move it over `$plist`. Reload with
`launchctl bootstrap "$box_domain" "$plist"`. Confirm a healthy poll and retry the failed signed
publish through the normal owner-approved release procedure. If step 4
already happened, first use its rollback before restoring any plist that
relies on the old default file.

## 4. Switch the owner default and agent clients to observer

Keep the boxes on their dedicated signer config. Pause the agent sessions and
their Kubernetes MCP servers before switching clients. Inventory explicit
`KUBECONFIG` settings in agent and MCP configuration, exported shell
variables and duplicate admin kubeconfigs, including the agent copy and older
backups identified in F1.

Confirm that `$HOME/.kube/prod-admin.config` is a free path. Move the old
admin configuration there and install the observer copy as the new default.
Keep both files in the same directory so any relative certificate paths
continue to resolve.

```bash
chmod 600 "$HOME/.kube/config" &&
default_candidate=$(mktemp "$HOME/.kube/.default.XXXXXXXX") &&
cp "$observer" "$default_candidate" &&
chmod 600 "$default_candidate" &&
mv "$HOME/.kube/config" "$HOME/.kube/prod-admin.config" &&
mv "$default_candidate" "$HOME/.kube/config"
```

Once both moves succeed, update the current shell and check both paths.

```bash
admin_config="$HOME/.kube/prod-admin.config"
unset KUBECONFIG

kadmin() {
  kubectl --kubeconfig "$HOME/.kube/prod-admin.config" --context "$prod_context" "$@"
}
kubectl config current-context                         # production
kubectl -n "${app_namespaces[0]}" auth can-i list pods   # yes
kubectl -n signing auth can-i get secrets/cosign-key   # no
kadmin get namespace kube-system -o jsonpath='{.metadata.uid}{"\n"}'
```

Point every Kubernetes MCP server at the absolute observer path
`$HOME/.kube/observer.config` and context `production` where a context is set.
Remove inherited admin kubeconfig settings from agent launch environments.
Retire duplicate admin copies from agent-accessible storage after checking
the owner's recovery copy. Restart the MCP servers and start fresh agent
sessions. Confirm a permitted workload read and a denied Secret permission
check against each effective config, and run the next signed publish through
the boxes as usual.

Keep `kadmin` in the owner's interactive shell and use it explicitly for
privileged operations. File mode `0600` still allows every process running
as the owner to read `prod-admin.config` and the signer config. For isolation
from those processes, keep the admin credential in an owner-only OS account
or on a separate owner-controlled host after cutover, and continue admin
operations and token minting there. This is a staged reduction of default
access. Any previously copied admin certificate remains valid until revoked
through the cluster's client CA procedure.

**Rollback.** If the observer default or MCP clients fail, keep them paused
while repairing or restoring their previous settings. If the owner needs to
restore the old default, atomically copy the secured admin configuration
back to `$HOME/.kube/config` through a `0600` temporary file in `$HOME/.kube`.
Keep the explicit admin copy available and keep agents paused while the
default contains admin credentials. The boxes can continue using their signer
file. Restore older box plists only if rolling back step 3 as well.

## Token rotation

On the owner's Mac the launchd job `de.klarlabs.kiln-token-rotate` does this
automatically. It runs `~/.kube/kiln-token-rotate.sh` at load and every 12
hours, mints 48-hour tokens for both identities with the admin kubeconfig
(`~/.kube/prod-admin.config` once step 4 is done, `~/.kube/config` before),
checks the production `kube-system` UID first, runs the same `can-i` checks
on each candidate and only then moves it into place. It never prints token
values; its log is `~/.kube/kiln-token-rotate.log`. A `FAILED` line there
means the current files were left unchanged and still hold their previous
token, which expires 48 hours after it was minted. To stop rotation, run
`launchctl bootout gui/$(id -u)/de.klarlabs.kiln-token-rotate` and remove its
plist from `~/Library/LaunchAgents`.

The manual procedure below is the same steps, for a separate admin host or
when the job is not installed.

Assign an owner and backup owner before switching the first box. For each
token, schedule renewal halfway through its actual lifetime and alert if
the replacement has not been installed by the time one quarter of that
lifetime remains. Choose an issuance window that covers operator availability
and the longest expected publish, including retries. Reassess the schedule
if the server returns a shorter lifetime.

1. With the explicit admin config, run `stage_kubeconfig` for both identities
   using fresh `.next` paths as in step 2. If the owner uses a separate host,
   transfer only the candidate files over the owner's approved private
   channel. Run the same authorization checks against the candidates.
2. Keep the previous files as private `0600` rollback copies until the new
   tokens are proven. Atomically replace the signer and observer files with
   their respective candidates, using `mv` within `$HOME/.kube`. Copy the
   observer candidate to a `0600` temporary file in the same directory
   before promoting it, then atomically move that copy to the default
   `$HOME/.kube/config` as well. Kiln's next cosign subprocess reads the new
   file. Restart MCP clients that cache their connection or token, and
   reconnect long-running watches before the previous token expires.
3. Confirm observer reads through the default and MCP clients, and verify
   the next approved signed publish before the old signer token expires.
   Record the new expirations and remove the previous local token copies
   after verification. If a replacement fails, atomically restore the
   still-valid previous version of each affected file, reconnect affected
   clients and reissue promptly. If a token has already expired, issue and
   validate a replacement using the explicit admin path before retrying.

## Authorization checks

Run these as the owner after applying the RBAC. Include the ServiceAccount
groups when impersonating so group grants are included. For an expected
denial, require `no` with exit status 1. Investigate API, discovery or
impersonation errors before interpreting results. These commands ask about
permissions without retrieving any Secret.

```bash
signer_can() {
  admin auth can-i --as=system:serviceaccount:signing:kiln-signer \
    --as-group=system:serviceaccounts --as-group=system:serviceaccounts:signing \
    --as-group=system:authenticated "$@"
}
observer_can() {
  admin auth can-i --as=system:serviceaccount:rollops-system:observer \
    --as-group=system:serviceaccounts --as-group=system:serviceaccounts:rollops-system \
    --as-group=system:authenticated "$@"
}

signer_can get secrets/cosign-key -n signing              # yes
signer_can get secrets/some-other-secret -n signing    # no
signer_can get secrets -n signing                        # no
signer_can list secrets -n signing                       # no
signer_can watch secrets -n signing                      # no
signer_can patch secrets/cosign-key -n signing            # no
signer_can create pods -n signing                        # no
signer_can get secrets/cosign-key -n "${app_namespaces[0]}" # no

observer_can get secrets/cosign-key -n signing           # no
observer_can list pods -n signing                        # no
observer_can list pods -n kube-system                    # no
observer_can list pods --all-namespaces                  # no
observer_can create serviceaccounts --subresource=token -n rollops-system # no
observer_can patch namespaces                            # no
for ns in "${app_namespaces[@]}"; do
  for resource in pods deployments.apps replicasets.apps events events.events.k8s.io configmaps; do
    for verb in get list watch; do
      observer_can "$verb" "$resource" -n "$ns"            # yes
    done
  done
  for verb in get list watch; do
    observer_can "$verb" secrets -n "$ns"                  # no
  done
  observer_can create pods -n "$ns"                        # no
  observer_can create pods --subresource=exec -n "$ns"     # no
  observer_can get pods --subresource=exec -n "$ns"        # no
  observer_can patch deployments.apps -n "$ns"            # no
  observer_can delete replicasets.apps -n "$ns"            # no
  observer_can update configmaps -n "$ns"                  # no
done
```

Kubernetes RBAC combines all applicable grants. Review
`signer_can --list -n "$ns"` and `observer_can --list -n "$ns"` in every
production namespace for grants outside the intended rules, along with
existing ClusterRoleBindings for these identities and their groups. Standard
authenticated API discovery and self-access reviews can appear in the
results. Resolve any additional workload, Secret or write grant before
switching clients. Repeat the checks whenever the namespace allowlist or
production RBAC changes.

See the Kubernetes references for
[namespaced RoleBindings](https://kubernetes.io/docs/reference/access-authn-authz/rbac/)
and [TokenRequest duration](https://kubernetes.io/docs/reference/kubectl/generated/kubectl_create/kubectl_create_token/).
