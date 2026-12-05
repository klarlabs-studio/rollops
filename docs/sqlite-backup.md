# Back Up and Restore the Rollops SQLite Store

Take an online snapshot with the same Rollops version as the running daemon.

```sh
ROLLOPS_DB=/var/lib/rollops/rollops.db rollopsd backup /mnt/rollops-backups/rollops-20261204T030000Z.db
```

The backup includes transactions already committed to the WAL when the
snapshot starts. It is a standalone SQLite file with mode `0600`. Rollops
checks integrity, foreign keys, and core state tables before publishing it.
The destination directory must exist and support hard links. Each invocation
needs a fresh filename. Treat backups as sensitive runtime state and keep them
on independent storage. This command backs up the Rollops control plane
database. Back up workload databases and deployment configuration separately.

## Schedule on a systemd host

Mount the backup volume at `/mnt/rollops-backups` and give the `rollops` account
write access. Save this unit as
`/etc/systemd/system/rollops-sqlite-backup.service`. Set `ROLLOPS_DB` to the same
absolute path used by the daemon.

```ini
[Unit]
Description=Back up the Rollops SQLite store
RequiresMountsFor=/mnt/rollops-backups
AssertPathIsMountPoint=/mnt/rollops-backups

[Service]
Type=oneshot
User=rollops
Group=rollops
Environment=ROLLOPS_DB=/var/lib/rollops/rollops.db
UMask=0077
NoNewPrivileges=true
ExecStart=/bin/sh -eu -c 'exec /usr/local/bin/rollopsd backup "/mnt/rollops-backups/rollops-$$(date -u +%%Y%%m%%dT%%H%%M%%SZ).db"'
```

Save the timer as `/etc/systemd/system/rollops-sqlite-backup.timer`.

```ini
[Unit]
Description=Schedule daily Rollops SQLite backups

[Timer]
OnCalendar=*-*-* 03:00:00 UTC
Persistent=true

[Install]
WantedBy=timers.target
```

```sh
sudo systemctl daemon-reload
sudo systemctl start rollops-sqlite-backup.service
sudo systemctl enable --now rollops-sqlite-backup.timer
sudo journalctl -u rollops-sqlite-backup.service -n 20
```

Alert on a failed job or an absent successful backup by the recovery-point
deadline. Set retention on the backup destination and keep at least one
snapshot that passed a restore drill. For Kubernetes, schedule the same
command in a process with access to the live database and its WAL and
shared-memory files. Respect the source PVC access mode and write the snapshot
to independent storage.

## Drill a restore

Choose a historical backup and a rollout ID known to predate it. Restore the
backup to a private, disposable directory. This uses the local CLI with a clean
environment so it cannot contact the production daemon.

```sh
umask 077
drill=$(mktemp -d)
cp /mnt/rollops-backups/rollops-20261204T030000Z.db "$drill/rollops.db"
test "$(sqlite3 -batch -bail -readonly "$drill/rollops.db" 'PRAGMA integrity_check;')" = ok
violations=$(sqlite3 -batch -bail -readonly "$drill/rollops.db" 'PRAGMA foreign_key_check;')
test -z "$violations"
sqlite3 -batch -bail -readonly "$drill/rollops.db" 'SELECT count(*) FROM history;'
env -i PATH="$PATH" ROLLOPS_DB="$drill/rollops.db" rollops target-history --rollout-id "$known_rollout_id"
```

Check each command's exit status. Compare the rollout phase and history count
with evidence from the selected backup window. Record the snapshot timestamp,
validation result, and elapsed time. Remove the disposable copy after review.

For production cutover, stop every writer, including any peer daemon, and
preserve the current database and its `-wal`, `-shm`, or `-journal` sidecars
together. Install the tested backup at `ROLLOPS_DB` with the daemon's ownership
and permissions before restarting. Verify `/readyz`, confirm known rollouts and
history, and review the first reconcile against current desired state. Keep the
preserved files until the cutover has been verified.
