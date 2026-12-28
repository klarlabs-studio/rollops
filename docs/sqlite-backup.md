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

## The copy before a schema migration

When a new version must migrate the store's schema, rollopsd and the
`rollops` CLI first write a copy of the store with the same code as
`rollopsd backup`, check it, and only then migrate. A normal start, with no
migration pending, writes nothing new.

- **Name and place:** `<store>.pre-migration-<n>-<from>-to-<to>.db` beside
  the store, for example `rollops.db.pre-migration-4-v35-to-v37.db`. `<n>`
  is a running number, one above the highest copy in the folder; `<from>`
  is the schema the copy holds (`v35`, or `legacy` for a store from before
  versioned migrations), and `<to>` the schema the upgrade goes to. The
  number alone gives the order; file times do not count. `ROLLOPS_MIGRATION_BACKUP_DIR` names
  another folder; it must exist, on persistent storage. An `emptyDir` such
  as the pod's `/tmp` is lost at the next restart. Give each store its own
  folder: copies are told apart by the store's file name, so two stores
  named `rollops.db` sharing one folder would prune each other's copies.
- **Mode `0600`,** owned by the user rollopsd runs as, even when the store
  itself is readable by others. A backup job that runs as another user
  cannot read the copies.
- **Room:** the copy needs free space of the store and its `-wal` file in
  its folder, and the migration as much again beside the store; twice that
  where both share a volume. Without it, rollopsd stops before migrating
  and says so.
- **Kept:** 3 copies in that folder: the oldest copy of the upgrade under
  way (the same `<to>`), then the highest numbers. So when one migration
  step commits and a later one fails at every start, the copy from before
  the upgrade stays, beside the two newest. Older ones are removed once the new copy is checked, before
  the migration runs, so a migration that fails at every start does not
  fill the volume. `rollopsd backup` files and other files are not touched.
- **When the copy fails** (no room, a folder that cannot be written, a
  failed check): rollopsd does not migrate and does not start. Free space,
  set `ROLLOPS_MIGRATION_BACKUP_DIR` to a folder with room, or set
  `ROLLOPS_MIGRATION_BACKUP=off` to migrate without a copy on purpose. `off`
  is the only accepted value; any other stops the start.
- **Two processes at once:** every opener takes `<store>.migrate.lock`
  around the check, the copy and the migration (and around creating a new
  store), so a copy is never taken of a store another process is changing.
  The empty lock file stays; it is never followed through a symlink.
- **A crash** after the copy and before the migration leaves a complete
  copy; the next start copies again and migrates. A crash during the copy
  can leave a `.rollops-backup-*` folder, as an interrupted
  `rollopsd backup` can; delete it once no backup is running.

To go back with a copy: stop every writer, move `rollops.db` and its
`-wal` and `-shm` files aside together, copy the pre-migration file to
`rollops.db` with the daemon's ownership, and start the version that wrote
that schema, the one before the upgrade. Starting the new version on the
restored copy migrates it again and writes a new copy.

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
