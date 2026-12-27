package sqlite

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
)

// legacySchemaVersion is the highest migration that predates the version
// table. The legacy path still applies versions 1 through 12 on open. The
// version table records their baseline after that path completes (ADR-0003).
const legacySchemaVersion = 12

// migration is one ordered schema change. Unlike the legacy migrations it runs
// exactly once, so it need not be idempotent.
type migration struct {
	version int
	name    string
	sql     string
	// apply runs instead of sql for a change SQL cannot express, in the
	// migration's transaction.
	apply func(context.Context, *sql.Tx) error
}

//go:embed migrations/0013_domain_model.sql
var migration0013 string

//go:embed migrations/0014_deployment_plans.sql
var migration0014 string

//go:embed migrations/0015_event_log.sql
var migration0015 string

//go:embed migrations/0016_plan_approvals.sql
var migration0016 string

//go:embed migrations/0017_command_replay.sql
var migration0017 string

//go:embed migrations/0018_canary_steps.sql
var migration0018 string

//go:embed migrations/0019_prometheus_checks.sql
var migration0019 string

//go:embed migrations/0020_http_probes.sql
var migration0020 string

//go:embed migrations/0021_reviewed_schedules.sql
var migration0021 string

//go:embed migrations/0022_command_checks.sql
var migration0022 string

//go:embed migrations/0023_tcp_probes.sql
var migration0023 string

//go:embed migrations/0024_approval_risk_threshold.sql
var migration0024 string

//go:embed migrations/0025_approval_risk_history.sql
var migration0025 string

//go:embed migrations/0026_approval_risk_condition.sql
var migration0026 string

//go:embed migrations/0027_feature_flag_control.sql
var migration0027 string

//go:embed migrations/0028_gateway_traffic.sql
var migration0028 string

//go:embed migrations/0029_release_database_hooks.sql
var migration0029 string

//go:embed migrations/0030_reviewed_prune.sql
var migration0030 string

//go:embed migrations/0031_retirement_intents.sql
var migration0031 string

//go:embed migrations/0032_retirement_reactivation.sql
var migration0032 string

//go:embed migrations/0033_metric_plugin_checks.sql
var migration0033 string

//go:embed migrations/0034_watch_observations.sql
var migration0034 string

//go:embed migrations/0035_canary_inconclusive_timeout.sql
var migration0035 string

// domainMigrations holds the schema for the domain model, starting above the
// legacy baseline.
var domainMigrations = []migration{
	{version: 13, name: "domain_model", sql: migration0013},
	{version: 14, name: "deployment_plans", sql: migration0014},
	{version: 15, name: "event_log", sql: migration0015},
	{version: 16, name: "plan_approvals", sql: migration0016},
	{version: 17, name: "command_replay", sql: migration0017},
	{version: 18, name: "canary_steps", sql: migration0018},
	{version: 19, name: "prometheus_checks", sql: migration0019},
	{version: 20, name: "http_probes", sql: migration0020},
	{version: 21, name: "reviewed_schedules", sql: migration0021},
	{version: 22, name: "command_checks", sql: migration0022},
	{version: 23, name: "tcp_probes", sql: migration0023},
	{version: 24, name: "approval_risk_threshold", sql: migration0024},
	{version: 25, name: "approval_risk_history", sql: migration0025},
	{version: 26, name: "approval_risk_condition", sql: migration0026},
	{version: 27, name: "feature_flag_control", sql: migration0027},
	{version: 28, name: "gateway_traffic", sql: migration0028},
	{version: 29, name: "release_database_hooks", sql: migration0029},
	{version: 30, name: "reviewed_prune", sql: migration0030},
	{version: 31, name: "retirement_intents", sql: migration0031},
	{version: 32, name: "retirement_reactivation", sql: migration0032},
	{version: 33, name: "metric_plugin_checks", sql: migration0033},
	{version: 34, name: "watch_observations", sql: migration0034},
	{version: 35, name: "canary_inconclusive_timeout", sql: migration0035},
	{version: 36, name: "rollout_times_sortable", apply: sortableRolloutTimes},
}

// applyVersioned brings db up to the last migration in ms. Each migration runs
// in its own transaction with its version record, so both roll back on failure.
func applyVersioned(ctx context.Context, db *sql.DB, ms []migration) error {
	if err := validateMigrations(ms); err != nil {
		return err
	}
	if err := ensureMigrationTable(ctx, db); err != nil {
		return err
	}
	applied, err := appliedSet(ctx, db)
	if err != nil {
		return err
	}
	for _, m := range ms {
		if name, done := applied[m.version]; done {
			if name != m.name {
				return fmt.Errorf("sqlite: migration %d recorded under a different name", m.version)
			}
			continue
		}
		if err := applyOne(ctx, db, m); err != nil {
			return err
		}
	}
	return nil
}

// baselineLegacySchema records versions 1..12 as applied. It is called only
// after the legacy path has run, so the schema it claims is a fact rather than
// an inference about what an older build might have shipped.
func baselineLegacySchema(ctx context.Context, db *sql.DB) error {
	if err := ensureMigrationTable(ctx, db); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `
		WITH RECURSIVE legacy(version) AS (
			SELECT 1
			UNION ALL SELECT version + 1 FROM legacy WHERE version < ?
		)
		INSERT INTO schema_migrations (version, name)
		SELECT version, printf('legacy-%04d', version) FROM legacy WHERE true
		ON CONFLICT (version) DO NOTHING`, legacySchemaVersion); err != nil {
		return fmt.Errorf("sqlite: baseline legacy schema: %w", err)
	}
	return nil
}

func ensureMigrationTable(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    INTEGER PRIMARY KEY,
			name       TEXT NOT NULL,
			applied_at TEXT NOT NULL DEFAULT (datetime('now'))
		)`); err != nil {
		return fmt.Errorf("sqlite: create schema_migrations: %w", err)
	}
	return nil
}

func validateMigrations(ms []migration) error {
	previous := legacySchemaVersion
	for _, m := range ms {
		if m.version <= previous {
			return fmt.Errorf(
				"sqlite: migration %q has version %d, which is not above %d",
				m.name, m.version, previous,
			)
		}
		previous = m.version
	}
	return nil
}

func appliedSet(ctx context.Context, db *sql.DB) (map[int]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT version, name FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: read schema_migrations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	applied := map[int]string{}
	for rows.Next() {
		var v int
		var name string
		if err := rows.Scan(&v, &name); err != nil {
			return nil, fmt.Errorf("sqlite: read schema_migrations: %w", err)
		}
		applied[v] = name
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: read schema_migrations: %w", err)
	}
	return applied, nil
}

func applyOne(ctx context.Context, db *sql.DB, m migration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: migrate %d %q: begin: %w", m.version, m.name, err)
	}
	defer func() { _ = tx.Rollback() }()

	// The first statement takes SQLite's writer lock. A concurrent opener
	// that saw the same missing version waits here and observes the commit.
	claim, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, name) VALUES (?, ?)
		 ON CONFLICT (version) DO NOTHING`,
		m.version, m.name,
	)
	if err != nil {
		return fmt.Errorf("sqlite: migrate %d %q: record: %w", m.version, m.name, err)
	}
	inserted, err := claim.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: migrate %d %q: claim: %w", m.version, m.name, err)
	}
	if inserted == 0 {
		var name string
		if err := tx.QueryRowContext(ctx, `SELECT name FROM schema_migrations WHERE version = ?`, m.version).Scan(&name); err != nil {
			return fmt.Errorf("sqlite: read migration %d: %w", m.version, err)
		}
		if name != m.name {
			return fmt.Errorf("sqlite: migration %d recorded under a different name", m.version)
		}
		return nil
	}
	if m.apply != nil {
		err = m.apply(ctx, tx)
	} else {
		_, err = tx.ExecContext(ctx, m.sql)
	}
	if err != nil {
		return fmt.Errorf("sqlite: migrate %d %q: %w", m.version, m.name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: migrate %d %q: commit: %w", m.version, m.name, err)
	}
	return nil
}
