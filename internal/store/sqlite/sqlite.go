// Package sqlite is the default Store backend: a single-file, pure-Go SQLite
// database (modernc.org/sqlite, no cgo) that keeps the lean single-binary story
// intact. It persists runtime state only — in-flight rollouts, observed
// fingerprints, schedules, and history. Desired state always comes from Git.
//
// Crash safety: every SaveRollout upserts the rollout and appends a history row
// in one transaction, so an interrupted rollout's last durable phase is always
// recoverable and the transition log is never lost.
package sqlite

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	driver "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store"
)

//go:embed migrations/0001_init.sql
var migration0001 string

//go:embed migrations/0002_step_progress.sql
var migration0002 string

//go:embed migrations/0003_db_rollback.sql
var migration0003 string

//go:embed migrations/0004_db_migrate_gate.sql
var migration0004 string

//go:embed migrations/0005_db_migrate_when.sql
var migration0005 string

//go:embed migrations/0006_rollout_note.sql
var migration0006 string

//go:embed migrations/0007_delivery_reset.sql
var migration0007 string

//go:embed migrations/0008_analysis.sql
var migration0008 string

//go:embed migrations/0009_smoke_test.sql
var migration0009 string

//go:embed migrations/0010_freeze.sql
var migration0010 string

//go:embed migrations/0011_stepper_snap.sql
var migration0011 string

//go:embed migrations/0012_rollback_blocked.sql
var migration0012 string

const timeFormat = time.RFC3339Nano

// sortableTimeFormat keeps every fraction digit, so times that are compared
// or sorted as text, such as lease expiries (#423) and rollout times (#438),
// keep time order within a second as well. RFC3339Nano trims trailing
// zeros, and "12:00:01Z" sorts after "12:00:01.5Z". Write it in UTC only.
const sortableTimeFormat = "2006-01-02T15:04:05.000000000Z07:00"

// sortableTime renders t for a column that is compared or sorted as text.
func sortableTime(t time.Time) string {
	return t.UTC().Format(sortableTimeFormat)
}

// ErrCorruptStore identifies structural corruption in the SQLite database.
var ErrCorruptStore = errors.New("sqlite: corrupt store")

// Store is the SQLite-backed implementation of store.Store.
type Store struct {
	db *sql.DB
}

// Open opens (creating if needed) the database at path and applies migrations.
// It is safe to call on an existing database; migrations are idempotent.
func Open(path string, opts ...OpenOption) (*Store, error) {
	return open(context.Background(), path, nil, opts...)
}

// OpenChecked checks the existing database before applying migrations. A
// failed check leaves the database at its original path for operator recovery.
func OpenChecked(ctx context.Context, path string, opts ...OpenOption) (*Store, error) {
	return open(ctx, path, checkStartupIntegrity, opts...)
}

// OpenForV1 checks for unfinished original rollouts and queued schedules before applying any migrations.
func OpenForV1(ctx context.Context, path string, opts ...OpenOption) (*Store, error) {
	return open(ctx, path, checkV1Startup, opts...)
}

func checkStartupIntegrity(ctx context.Context, db *sql.DB) error {
	return checkIntegrity(db.QueryRowContext(ctx, "PRAGMA integrity_check(1)"), "integrity_check")
}

func open(ctx context.Context, path string, check func(context.Context, *sql.DB) error, opts ...OpenOption) (*Store, error) {
	var cfg openConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	// Busy timeout + WAL keep the single-writer daemon and one-shot CLI from
	// tripping over each other on the same file.
	// _txlock=immediate: a write transaction takes the write lock when it
	// begins, where busy_timeout applies. Begun deferred, one that read
	// first failed at once with SQLITE_BUSY when another connection wrote
	// in between, from this process or another (rollopsd and the CLI).
	// Read-only transactions stay deferred.
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(on)&_txlock=immediate", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open: %w", err)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: ping: %w", classifyCorruption(err))
	}
	if check != nil {
		if err := check(ctx, db); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	// A store a migration will change is copied first, under the lock the
	// migration below then runs in (#444).
	release, err := prepareMigration(ctx, db, path, cfg.backup)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	defer release()
	if err := applyLegacySchema(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := baselineLegacySchema(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := applyVersioned(ctx, db, domainMigrations); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// applyLegacySchema upgrades the rollout tables used by released binaries.
func applyLegacySchema(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, migration0001); err != nil {
		return fmt.Errorf("sqlite: migrate: %w", err)
	}
	// 0002+ add columns. ALTER TABLE ADD COLUMN is not idempotent in SQLite, so
	// each statement runs separately and "duplicate column" is ignored.
	for _, m := range []struct {
		name, sql string
	}{
		{"0002", migration0002},
		{"0003", migration0003},
		{"0004", migration0004},
		{"0005", migration0005},
		{"0006", migration0006},
		{"0007", migration0007},
		{"0008", migration0008},
		{"0009", migration0009},
	} {
		if err := applyAddColumns(ctx, db, m.sql); err != nil {
			return fmt.Errorf("sqlite: migrate %s: %w", m.name, err)
		}
	}
	if _, err := db.ExecContext(ctx, migration0010); err != nil {
		return fmt.Errorf("sqlite: migrate 0010: %w", err)
	}
	if err := applyAddColumns(ctx, db, migration0011); err != nil {
		return fmt.Errorf("sqlite: migrate 0011: %w", err)
	}
	if err := applyAddColumns(ctx, db, migration0012); err != nil {
		return fmt.Errorf("sqlite: migrate 0012: %w", err)
	}
	return nil
}

func classifyCorruption(err error) error {
	var sqliteErr *driver.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() & 0xff {
		case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
			return fmt.Errorf("%w: %w", ErrCorruptStore, err)
		}
	}
	return err
}

// applyAddColumns runs each statement in an ADD COLUMN migration separately,
// ignoring "duplicate column" so re-running on an existing database is a no-op.
func applyAddColumns(ctx context.Context, db *sql.DB, migration string) error {
	// Drop comment lines first, so a stray ';' inside a comment can't split a
	// statement, then execute each ';'-terminated statement on its own.
	var sb strings.Builder
	for line := range strings.SplitSeq(migration, "\n") {
		if l := strings.TrimSpace(line); l != "" && !strings.HasPrefix(l, "--") {
			sb.WriteString(l)
			sb.WriteByte('\n')
		}
	}
	for chunk := range strings.SplitSeq(sb.String(), ";") {
		stmt := strings.TrimSpace(strings.ReplaceAll(chunk, "\n", " "))
		if stmt == "" {
			continue
		}
		if _, err := db.ExecContext(ctx, stmt); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	return nil
}

// Close releases the underlying database handle.
func (s *Store) Close() error { return s.db.Close() }

// SaveRollout upserts the rollout and appends a history row atomically.
func (s *Store) SaveRollout(ctx context.Context, r rollout.Rollout) error {
	manifest, err := json.Marshal(r.Desired)
	if err != nil {
		return fmt.Errorf("sqlite: marshal manifest: %w", err)
	}
	dbCmd, err := encodeDBCmd(r.DBRollbackCmd)
	if err != nil {
		return fmt.Errorf("sqlite: marshal db rollback cmd: %w", err)
	}
	migCmd, err := encodeDBCmd(r.DBMigrateCmd)
	if err != nil {
		return fmt.Errorf("sqlite: marshal db migrate cmd: %w", err)
	}
	return s.WithinTransaction(ctx, func(ctx context.Context) error {
		tx := s.conn(ctx)
		_, err := tx.ExecContext(ctx, `
		INSERT INTO rollouts (id, target_ref, phase, strategy, manifest, risk_score, initiator_kind, initiator_name, step_index, step_total, step_weight, db_rollback_cmd, db_rollback_timeout, db_migrate_cmd, db_backward_compatible, db_migrate_timeout, db_migrate_when, delivery_traffic, delivery_flag, analysis, smoke_test, stepper_snap, rollback_blocked, note, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			phase=excluded.phase, strategy=excluded.strategy, manifest=excluded.manifest,
			risk_score=excluded.risk_score, step_index=excluded.step_index,
			step_total=excluded.step_total, step_weight=excluded.step_weight,
			db_rollback_cmd=excluded.db_rollback_cmd, db_rollback_timeout=excluded.db_rollback_timeout,
			db_migrate_cmd=excluded.db_migrate_cmd, db_backward_compatible=excluded.db_backward_compatible,
			db_migrate_timeout=excluded.db_migrate_timeout, db_migrate_when=excluded.db_migrate_when,
			delivery_traffic=excluded.delivery_traffic, delivery_flag=excluded.delivery_flag,
			analysis=excluded.analysis, smoke_test=excluded.smoke_test,
			stepper_snap=excluded.stepper_snap, rollback_blocked=excluded.rollback_blocked,
			note=excluded.note, updated_at=excluded.updated_at`,
			r.ID, r.TargetRef, string(r.Phase), string(r.Strategy), manifest, r.RiskScore,
			r.Initiator.Kind, r.Initiator.Name, r.StepIndex, r.StepTotal, r.StepWeight,
			dbCmd, r.DBRollbackTimeout, migCmd, r.DBBackwardCompatible, r.DBMigrateTimeout, r.DBMigrateWhen,
			string(r.DeliveryTraffic), string(r.DeliveryFlag), string(r.Analysis), string(r.SmokeTest),
			string(r.StepperSnap), r.RollbackBlocked,
			r.Note, sortableTime(r.CreatedAt), sortableTime(r.UpdatedAt))
		if err != nil {
			return fmt.Errorf("sqlite: save rollout: %w", err)
		}
		if len(r.ReviewedDatabase) != 0 {
			// Only created here: once it exists, a hook checkpoint changes only
			// through SaveDatabaseCheckpoint, bound to its run (#423).
			_, err := tx.ExecContext(ctx, `INSERT INTO reviewed_database_progress (rollout_id, checkpoint)
				VALUES (?, ?) ON CONFLICT(rollout_id) DO NOTHING`, r.ID, string(r.ReviewedDatabase))
			if err != nil {
				return fmt.Errorf("sqlite: save database checkpoint: %w", err)
			}
		}
		if len(r.ReviewedPrune) != 0 {
			_, err := tx.ExecContext(ctx, `INSERT INTO reviewed_prune_progress (rollout_id, checkpoint)
				VALUES (?, ?) ON CONFLICT(rollout_id) DO UPDATE SET checkpoint=excluded.checkpoint`, r.ID, string(r.ReviewedPrune))
			if err != nil {
				return fmt.Errorf("sqlite: save prune checkpoint: %w", err)
			}
		}
		_, err = tx.ExecContext(ctx, `
		INSERT INTO history (rollout_id, target_ref, phase, note, initiator_kind, initiator_name, at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.TargetRef, string(r.Phase), r.Note, r.Initiator.Kind, r.Initiator.Name, r.UpdatedAt.Format(timeFormat))
		if err != nil {
			return fmt.Errorf("sqlite: append history: %w", err)
		}
		return nil
	})
}

// encodeDBCmd marshals a database rollback argv to a JSON column value; an empty
// command stores "" so the no-hook case stays a plain empty string.
func encodeDBCmd(cmd []string) (string, error) {
	if len(cmd) == 0 {
		return "", nil
	}
	b, err := json.Marshal(cmd)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// blobBytes converts a TEXT column holding an opaque JSON descriptor back to
// bytes; "" (the no-descriptor default) yields a nil slice so len()==0 checks
// on the model stay meaningful.
func blobBytes(s string) []byte {
	if s == "" {
		return nil
	}
	return []byte(s)
}

// decodeDBCmd parses a db_rollback_cmd column back to argv; "" yields a nil slice.
func decodeDBCmd(s string) ([]string, error) {
	if s == "" {
		return nil, nil
	}
	var cmd []string
	if err := json.Unmarshal([]byte(s), &cmd); err != nil {
		return nil, err
	}
	return cmd, nil
}

// LoadRollout retrieves a rollout by id, returning store.ErrNotFound if absent.
func (s *Store) LoadRollout(ctx context.Context, id string) (rollout.Rollout, error) {
	var (
		r                                               rollout.Rollout
		phase, strategy                                 string
		manifest                                        []byte
		dbCmd, migCmd                                   string
		deliveryTraffic, deliveryFlag, reviewedDatabase string
		analysis, smokeTest                             string
		stepperSnap                                     string
		created, updated, reviewedPrune                 string
	)
	err := s.conn(ctx).QueryRowContext(ctx, `
		SELECT id, target_ref, phase, strategy, manifest, risk_score, initiator_kind, initiator_name, step_index, step_total, step_weight, db_rollback_cmd, db_rollback_timeout, db_migrate_cmd, db_backward_compatible, db_migrate_timeout, db_migrate_when, delivery_traffic, delivery_flag, analysis, smoke_test, stepper_snap, rollback_blocked, note, created_at, updated_at,
		COALESCE((SELECT checkpoint FROM reviewed_database_progress WHERE rollout_id = rollouts.id), ''),
		COALESCE((SELECT checkpoint FROM reviewed_prune_progress WHERE rollout_id = rollouts.id), '')
		FROM rollouts WHERE id = ?`, id).
		Scan(&r.ID, &r.TargetRef, &phase, &strategy, &manifest, &r.RiskScore, &r.Initiator.Kind, &r.Initiator.Name, &r.StepIndex, &r.StepTotal, &r.StepWeight, &dbCmd, &r.DBRollbackTimeout, &migCmd, &r.DBBackwardCompatible, &r.DBMigrateTimeout, &r.DBMigrateWhen, &deliveryTraffic, &deliveryFlag, &analysis, &smokeTest, &stepperSnap, &r.RollbackBlocked, &r.Note, &created, &updated, &reviewedDatabase, &reviewedPrune)
	if errors.Is(err, sql.ErrNoRows) {
		return rollout.Rollout{}, store.ErrNotFound
	}
	if err != nil {
		return rollout.Rollout{}, fmt.Errorf("sqlite: load rollout: %w", err)
	}
	r.Phase = rollout.Phase(phase)
	r.Strategy = rollout.Strategy(strategy)
	r.DeliveryTraffic = blobBytes(deliveryTraffic)
	r.DeliveryFlag = blobBytes(deliveryFlag)
	r.ReviewedDatabase = blobBytes(reviewedDatabase)
	r.ReviewedPrune = blobBytes(reviewedPrune)
	r.Analysis = blobBytes(analysis)
	r.SmokeTest = blobBytes(smokeTest)
	r.StepperSnap = blobBytes(stepperSnap)
	if r.DBRollbackCmd, err = decodeDBCmd(dbCmd); err != nil {
		return rollout.Rollout{}, fmt.Errorf("sqlite: unmarshal db rollback cmd: %w", err)
	}
	if r.DBMigrateCmd, err = decodeDBCmd(migCmd); err != nil {
		return rollout.Rollout{}, fmt.Errorf("sqlite: unmarshal db migrate cmd: %w", err)
	}
	if err := json.Unmarshal(manifest, &r.Desired); err != nil {
		return rollout.Rollout{}, fmt.Errorf("sqlite: unmarshal manifest: %w", err)
	}
	if r.CreatedAt, err = time.Parse(timeFormat, created); err != nil {
		return rollout.Rollout{}, fmt.Errorf("sqlite: parse created_at: %w", err)
	}
	if r.UpdatedAt, err = time.Parse(timeFormat, updated); err != nil {
		return rollout.Rollout{}, fmt.Errorf("sqlite: parse updated_at: %w", err)
	}
	return r, nil
}

// ListRollouts returns the most recent rollouts, newest first.
func (s *Store) ListRollouts(ctx context.Context, limit int) ([]rollout.Rollout, error) {
	q := rolloutColumns + ` FROM rollouts ORDER BY updated_at DESC, rowid DESC`
	args := []any{}
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	return s.queryRollouts(ctx, q, args...)
}

// LatestRollouts returns the most recently updated rollout of every target,
// newest first. It picks one row per target through the target index and
// decodes only those, instead of every rollout ever made (#353).
func (s *Store) LatestRollouts(ctx context.Context) ([]rollout.Rollout, error) {
	return s.queryRollouts(ctx, rolloutColumns+` FROM rollouts WHERE rowid IN (
		SELECT (SELECT r.rowid FROM rollouts r WHERE r.target_ref = t.target_ref ORDER BY r.updated_at DESC, r.rowid DESC LIMIT 1)
		FROM (SELECT DISTINCT target_ref FROM rollouts) t)
		ORDER BY updated_at DESC, rowid DESC`)
}

const rolloutColumns = `SELECT id, target_ref, phase, strategy, manifest, risk_score, initiator_kind, initiator_name, step_index, step_total, step_weight, db_rollback_cmd, db_rollback_timeout, db_migrate_cmd, db_backward_compatible, db_migrate_timeout, db_migrate_when, delivery_traffic, delivery_flag, analysis, smoke_test, stepper_snap, rollback_blocked, note, created_at, updated_at,
		COALESCE((SELECT checkpoint FROM reviewed_database_progress WHERE rollout_id = rollouts.id), ''),
		COALESCE((SELECT checkpoint FROM reviewed_prune_progress WHERE rollout_id = rollouts.id), '')`

func (s *Store) queryRollouts(ctx context.Context, q string, args ...any) ([]rollout.Rollout, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list rollouts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []rollout.Rollout
	for rows.Next() {
		var (
			r                                               rollout.Rollout
			phase, strategy                                 string
			manifest                                        []byte
			dbCmd, migCmd                                   string
			deliveryTraffic, deliveryFlag, reviewedDatabase string
			analysis, smokeTest                             string
			stepperSnap                                     string
			created, updated, reviewedPrune                 string
		)
		if err := rows.Scan(&r.ID, &r.TargetRef, &phase, &strategy, &manifest, &r.RiskScore,
			&r.Initiator.Kind, &r.Initiator.Name, &r.StepIndex, &r.StepTotal, &r.StepWeight, &dbCmd, &r.DBRollbackTimeout, &migCmd, &r.DBBackwardCompatible, &r.DBMigrateTimeout, &r.DBMigrateWhen, &deliveryTraffic, &deliveryFlag, &analysis, &smokeTest, &stepperSnap, &r.RollbackBlocked, &r.Note, &created, &updated, &reviewedDatabase, &reviewedPrune); err != nil {
			return nil, fmt.Errorf("sqlite: scan rollout: %w", err)
		}
		r.Phase = rollout.Phase(phase)
		r.Strategy = rollout.Strategy(strategy)
		r.DeliveryTraffic = blobBytes(deliveryTraffic)
		r.DeliveryFlag = blobBytes(deliveryFlag)
		r.ReviewedDatabase = blobBytes(reviewedDatabase)
		r.ReviewedPrune = blobBytes(reviewedPrune)
		r.Analysis = blobBytes(analysis)
		r.SmokeTest = blobBytes(smokeTest)
		r.StepperSnap = blobBytes(stepperSnap)
		// Decode exactly as LoadRollout does. Keeping an undecodable row with
		// zero values let it read as in flight while every load of it failed.
		var err error
		if r.DBRollbackCmd, err = decodeDBCmd(dbCmd); err != nil {
			return nil, fmt.Errorf("sqlite: rollout %s: unmarshal db rollback cmd: %w", r.ID, err)
		}
		if r.DBMigrateCmd, err = decodeDBCmd(migCmd); err != nil {
			return nil, fmt.Errorf("sqlite: rollout %s: unmarshal db migrate cmd: %w", r.ID, err)
		}
		if err := json.Unmarshal(manifest, &r.Desired); err != nil {
			return nil, fmt.Errorf("sqlite: rollout %s: unmarshal manifest: %w", r.ID, err)
		}
		if r.CreatedAt, err = time.Parse(timeFormat, created); err != nil {
			return nil, fmt.Errorf("sqlite: rollout %s: parse created_at: %w", r.ID, err)
		}
		if r.UpdatedAt, err = time.Parse(timeFormat, updated); err != nil {
			return nil, fmt.Errorf("sqlite: rollout %s: parse updated_at: %w", r.ID, err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SaveObservedState upserts the last observed fingerprint for a target.
func (s *Store) SaveObservedState(ctx context.Context, ts rollout.TargetState) error {
	meta, err := json.Marshal(ts.Observed.Meta)
	if err != nil {
		return fmt.Errorf("sqlite: marshal fingerprint meta: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO target_state (target_ref, fingerprint, meta, observed_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(target_ref) DO UPDATE SET
			fingerprint=excluded.fingerprint, meta=excluded.meta, observed_at=excluded.observed_at`,
		ts.TargetRef, ts.Observed.Value, meta, ts.ObservedAt.Format(timeFormat))
	if err != nil {
		return fmt.Errorf("sqlite: save observed state: %w", err)
	}
	return nil
}

// ObservedState returns the last observed fingerprint for a target.
func (s *Store) ObservedState(ctx context.Context, targetRef string) (rollout.Fingerprint, error) {
	var (
		fp   rollout.Fingerprint
		meta []byte
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT fingerprint, meta FROM target_state WHERE target_ref = ?`, targetRef).
		Scan(&fp.Value, &meta)
	if errors.Is(err, sql.ErrNoRows) {
		return rollout.Fingerprint{}, store.ErrNotFound
	}
	if err != nil {
		return rollout.Fingerprint{}, fmt.Errorf("sqlite: observed state: %w", err)
	}
	if len(meta) > 0 {
		if err := json.Unmarshal(meta, &fp.Meta); err != nil {
			return rollout.Fingerprint{}, fmt.Errorf("sqlite: unmarshal meta: %w", err)
		}
	}
	return fp, nil
}

// SaveWatchObservation upserts by target ref, keeping the check that started
// last. Start times are compared as integers: the text form does not sort
// reliably once fractional seconds vary.
func (s *Store) SaveWatchObservation(ctx context.Context, o rollout.WatchObservation) (bool, error) {
	res, err := s.conn(ctx).ExecContext(ctx, `
		INSERT INTO watch_observations (target_ref, drifted, payload_compared, expected, observed, started_at, started_unix_nano)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(target_ref) DO UPDATE SET
			drifted=excluded.drifted, payload_compared=excluded.payload_compared,
			expected=excluded.expected, observed=excluded.observed,
			started_at=excluded.started_at, started_unix_nano=excluded.started_unix_nano
		WHERE excluded.started_unix_nano > watch_observations.started_unix_nano`,
		o.TargetRef, o.Drifted, o.PayloadCompared, o.Expected, o.Observed,
		o.StartedAt.UTC().Format(timeFormat), o.StartedAt.UnixNano())
	if err != nil {
		return false, fmt.Errorf("sqlite: save watch observation: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("sqlite: save watch observation: %w", err)
	}
	return n > 0, nil
}

// WatchObservations returns the latest watch check of every target.
func (s *Store) WatchObservations(ctx context.Context) (map[string]rollout.WatchObservation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT target_ref, drifted, payload_compared, expected, observed, started_at FROM watch_observations`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: watch observations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]rollout.WatchObservation)
	for rows.Next() {
		var o rollout.WatchObservation
		var started string
		if err := rows.Scan(&o.TargetRef, &o.Drifted, &o.PayloadCompared, &o.Expected, &o.Observed, &started); err != nil {
			return nil, fmt.Errorf("sqlite: scan watch observation: %w", err)
		}
		if o.StartedAt, err = time.Parse(timeFormat, started); err != nil {
			return nil, fmt.Errorf("sqlite: watch observation %s: %w", o.TargetRef, err)
		}
		out[o.TargetRef] = o
	}
	return out, rows.Err()
}

// PhaseEnteredAt returns, for each given rollout, its latest phase and when
// it entered the current run of that phase. It walks each target's history
// newest first through the (target_ref, seq) index and stops where the run
// began, so the cost follows the run, not the size of the history (#353).
// Sequence orders the rows; their time text does not sort reliably.
func (s *Store) PhaseEnteredAt(ctx context.Context, rollouts []rollout.Rollout) (map[string]rollout.PhaseSince, error) {
	out := make(map[string]rollout.PhaseSince, len(rollouts))
	for _, r := range rollouts {
		since, ok, err := s.phaseEnteredAt(ctx, r.TargetRef, r.ID)
		if err != nil {
			return nil, err
		}
		if ok {
			out[r.ID] = since
		}
	}
	return out, nil
}

func (s *Store) phaseEnteredAt(ctx context.Context, targetRef, rolloutID string) (rollout.PhaseSince, bool, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT rollout_id, phase, at FROM history WHERE target_ref = ? ORDER BY seq DESC`, targetRef)
	if err != nil {
		return rollout.PhaseSince{}, false, fmt.Errorf("sqlite: phase history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var (
		run   rollout.PhaseSince
		found bool
	)
	for rows.Next() {
		var id, phase, at string
		if err := rows.Scan(&id, &phase, &at); err != nil {
			return rollout.PhaseSince{}, false, fmt.Errorf("sqlite: scan phase history: %w", err)
		}
		if id != rolloutID {
			continue // another rollout of the same target
		}
		if found && run.Phase != rollout.Phase(phase) {
			break // the run began at the row after this one
		}
		since, err := time.Parse(timeFormat, at)
		if err != nil {
			return rollout.PhaseSince{}, false, fmt.Errorf("sqlite: phase history %s: %w", id, err)
		}
		run, found = rollout.PhaseSince{Phase: rollout.Phase(phase), Since: since}, true
	}
	return run, found, rows.Err()
}

// History returns the audit/history records for a target, newest first.
func (s *Store) History(ctx context.Context, targetRef string) ([]rollout.RolloutRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT seq, rollout_id, target_ref, phase, note, initiator_kind, initiator_name, at
		FROM history WHERE target_ref = ? ORDER BY seq DESC`, targetRef)
	if err != nil {
		return nil, fmt.Errorf("sqlite: history: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []rollout.RolloutRecord
	for rows.Next() {
		var (
			rec   rollout.RolloutRecord
			phase string
			at    string
		)
		if err := rows.Scan(&rec.Sequence, &rec.RolloutID, &rec.TargetRef, &phase, &rec.Note, &rec.Initiator.Kind, &rec.Initiator.Name, &at); err != nil {
			return nil, fmt.Errorf("sqlite: scan history: %w", err)
		}
		rec.Phase = rollout.Phase(phase)
		if rec.At, err = time.Parse(timeFormat, at); err != nil {
			return nil, fmt.Errorf("sqlite: parse history at: %w", err)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

const freezeRowID = 1

// SaveFreeze upserts the single kill-switch row.
func (s *Store) SaveFreeze(ctx context.Context, f store.FreezeState) error {
	active := 0
	if f.Active {
		active = 1
	}
	at := f.At.UTC().Format(timeFormat)
	if f.At.IsZero() {
		at = ""
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO runtime_freeze (id, active, reason, by_kind, by_name, at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			active=excluded.active, reason=excluded.reason,
			by_kind=excluded.by_kind, by_name=excluded.by_name, at=excluded.at`,
		freezeRowID, active, f.Reason, f.By.Kind, f.By.Name, at)
	if err != nil {
		return fmt.Errorf("sqlite: save freeze: %w", err)
	}
	return nil
}

// LoadFreeze returns the persisted kill-switch, or a zero value if none.
func (s *Store) LoadFreeze(ctx context.Context) (store.FreezeState, error) {
	var (
		f      store.FreezeState
		active int
		at     string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT active, reason, by_kind, by_name, at FROM runtime_freeze WHERE id = ?`, freezeRowID).
		Scan(&active, &f.Reason, &f.By.Kind, &f.By.Name, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return store.FreezeState{}, nil
	}
	if err != nil {
		return store.FreezeState{}, fmt.Errorf("sqlite: load freeze: %w", err)
	}
	f.Active = active != 0
	if at != "" {
		if f.At, err = time.Parse(timeFormat, at); err != nil {
			return store.FreezeState{}, fmt.Errorf("sqlite: parse freeze at: %w", err)
		}
	}
	return f, nil
}

// SaveDatabaseCheckpoint writes a hook checkpoint for its own run, in one
// statement: the update applies only while the stored run id of the stage
// is expectedRunID, so a superseded run's late result changes nothing.
func (s *Store) SaveDatabaseCheckpoint(ctx context.Context, rolloutID string, checkpoint []byte, stage, expectedRunID string) (bool, error) {
	path := map[string]string{"forward": "$.ForwardRun.runId", "reverse": "$.ReverseRun.runId"}[stage]
	if path == "" {
		return false, fmt.Errorf("sqlite: database checkpoint: unknown stage %q", stage)
	}
	var expected any
	if expectedRunID != "" {
		expected = expectedRunID
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO reviewed_database_progress (rollout_id, checkpoint) VALUES (?, ?)
		ON CONFLICT(rollout_id) DO UPDATE SET checkpoint = excluded.checkpoint
		WHERE json_extract(reviewed_database_progress.checkpoint, ?) IS ?`,
		rolloutID, string(checkpoint), path, expected)
	if err != nil {
		return false, fmt.Errorf("sqlite: save database checkpoint: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("sqlite: database checkpoint rows affected: %w", err)
	}
	return n > 0, nil
}

// RenewLease extends owner's lease only while it is still held: unexpired
// and never taken by another owner since.
func (s *Store) RenewLease(ctx context.Context, key, owner string, ttl time.Duration, now time.Time) (bool, error) {
	if ttl <= 0 {
		return false, fmt.Errorf("sqlite: renew lease: ttl must be positive")
	}
	now = now.UTC()
	res, err := s.db.ExecContext(ctx, `UPDATE leases SET expires_at = ? WHERE key = ? AND owner = ? AND expires_at > ?`,
		now.Add(ttl).Format(sortableTimeFormat), key, owner, now.Format(sortableTimeFormat))
	if err != nil {
		return false, fmt.Errorf("sqlite: renew lease: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("sqlite: renew lease rows affected: %w", err)
	}
	return n > 0, nil
}

// AcquireLease takes or renews a runtime lease. A lease can be acquired when it
// is absent, expired, or already owned by the caller.
func (s *Store) AcquireLease(ctx context.Context, key, owner string, ttl time.Duration, now time.Time) (bool, error) {
	if ttl <= 0 {
		return false, fmt.Errorf("sqlite: acquire lease: ttl must be positive")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("sqlite: lease begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now = now.UTC() // expiry is compared as text: one zone, or two clocks disagree
	nowText := now.Format(sortableTimeFormat)
	expires := now.Add(ttl).Format(sortableTimeFormat)
	if _, err := tx.ExecContext(ctx, `DELETE FROM leases WHERE key = ? AND expires_at <= ?`, key, nowText); err != nil {
		return false, fmt.Errorf("sqlite: expire lease: %w", err)
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO leases (key, owner, expires_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET owner=excluded.owner, expires_at=excluded.expires_at
		WHERE leases.owner = excluded.owner`,
		key, owner, expires)
	if err != nil {
		return false, fmt.Errorf("sqlite: acquire lease: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("sqlite: lease rows affected: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("sqlite: lease commit: %w", err)
	}
	return n > 0, nil
}

// ReleaseLease releases a runtime lease only if the caller still owns it.
func (s *Store) ReleaseLease(ctx context.Context, key, owner string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM leases WHERE key = ? AND owner = ?`, key, owner); err != nil {
		return fmt.Errorf("sqlite: release lease: %w", err)
	}
	return nil
}
