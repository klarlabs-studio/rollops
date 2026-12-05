# Database migrations and rollback

Register named database hooks in `ROLLOPS_DATABASE_HOOKS` and reference them in
the v1 release request. The reviewed plan binds each hook to its target scope
and registered command. Use `rollops plan show "$plan_id"` to inspect the plan
before approval.

A forward hook runs before target apply or after the promotion gates and
before promotion is recorded, according to its reviewed timing. A rollback
can restore a reviewed application snapshot after a database migration when
the release declares the migration backward-compatible or supplies a reviewed
reverse hook to revert it.

```sh
rollops rollback "$deployment_id"
rollops timeline "$deployment_id"
```

Follow the [v1 database hook setup](api-v1.md#reviewed-database-hooks) for command
registration, credential handling, retry requirements, and recovery after an
interrupted hook.
