package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"time"

	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
)

// V1CutoverInventory reports saved work that still needs the original runtime.
type V1CutoverInventory struct {
	ExecutionReady   bool               `json:"execution_ready"`
	OriginalRollouts int                `json:"original_rollouts"`
	ActiveRollouts   []OriginalRollout  `json:"active_rollouts"`
	QueuedSchedules  []OriginalSchedule `json:"queued_schedules"`
}

// OriginalRollout identifies an original rollout with unfinished execution.
type OriginalRollout struct {
	ID        string        `json:"rollout_id"`
	TargetRef string        `json:"target_ref"`
	Phase     rollout.Phase `json:"phase"`
}

// OriginalSchedule identifies a queued schedule from the original runtime.
type OriginalSchedule struct {
	ID        string    `json:"schedule_id"`
	TargetRef string    `json:"target_ref"`
	DueAt     time.Time `json:"due_at"`
}

// InspectV1Cutover reads a consistent snapshot, including committed WAL data.
// Opening an original database for inspection neither creates nor upgrades it.
func InspectV1Cutover(ctx context.Context, path string) (V1CutoverInventory, error) {
	var result V1CutoverInventory
	if path == "" {
		return result, errors.New("sqlite: a database path is required")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return result, err
	}
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return result, err
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := readOriginalRollouts(ctx, tx, &result); err != nil {
		return V1CutoverInventory{}, fmt.Errorf("sqlite: inspect original rollouts: %w", err)
	}
	if result.QueuedSchedules, err = readOriginalSchedules(ctx, tx); err != nil {
		return V1CutoverInventory{}, fmt.Errorf("sqlite: inspect original schedules: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return V1CutoverInventory{}, err
	}
	result.ExecutionReady = len(result.ActiveRollouts) == 0 && len(result.QueuedSchedules) == 0
	return result, nil
}

func readOriginalRollouts(ctx context.Context, tx *sql.Tx, result *V1CutoverInventory) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, target_ref, phase FROM rollouts ORDER BY id`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	result.ActiveRollouts = []OriginalRollout{}
	for rows.Next() {
		var r OriginalRollout
		if err := rows.Scan(&r.ID, &r.TargetRef, &r.Phase); err != nil {
			return err
		}
		if _, err := identity.ParsePlanID(r.ID); err == nil {
			continue
		}
		result.OriginalRollouts++
		if r.Phase.Settled() || r.Phase == rollout.PhaseFailed || r.Phase == rollout.PhaseCancelled {
			continue
		}
		if !r.Phase.Active() && r.Phase != rollout.PhaseAwaitingApproval {
			r.Phase = "unknown"
		}
		result.ActiveRollouts = append(result.ActiveRollouts, r)
	}
	return rows.Err()
}

func readOriginalSchedules(ctx context.Context, tx *sql.Tx) ([]OriginalSchedule, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, target_ref, due_at FROM schedules ORDER BY due_at, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := []OriginalSchedule{}
	for rows.Next() {
		var s OriginalSchedule
		var due string
		if err := rows.Scan(&s.ID, &s.TargetRef, &due); err != nil {
			return nil, err
		}
		s.DueAt, err = time.Parse(timeFormat, due)
		if err != nil {
			return nil, errors.New("invalid saved schedule time")
		}
		result = append(result, s)
	}
	return result, rows.Err()
}

// ErrOriginalWorkPending identifies a refusal to upgrade while original work is unfinished.
var ErrOriginalWorkPending = errors.New("inspect pending work with rollops migrate state")

func checkV1Startup(ctx context.Context, db *sql.DB) error {
	if err := checkStartupIntegrity(ctx, db); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var hasRollouts, hasSchedules bool
	if err := tx.QueryRowContext(ctx, `SELECT
        EXISTS (SELECT 1 FROM sqlite_schema WHERE name = 'rollouts' AND type = 'table'),
        EXISTS (SELECT 1 FROM sqlite_schema WHERE name = 'schedules' AND type = 'table')`).Scan(&hasRollouts, &hasSchedules); err != nil {
		return fmt.Errorf("check original rollout tables: %w", err)
	}
	if hasRollouts {
		var result V1CutoverInventory
		if err := readOriginalRollouts(ctx, tx, &result); err != nil {
			return fmt.Errorf("check original rollouts: %w", err)
		}
		if len(result.ActiveRollouts) > 0 {
			return fmt.Errorf("resolve unfinished original rollouts before v1 startup: %w", ErrOriginalWorkPending)
		}
	}
	if hasSchedules {
		var queued bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM schedules)`).Scan(&queued); err != nil {
			return fmt.Errorf("check original rollout schedules: %w", err)
		}
		if queued {
			return fmt.Errorf("resolve original rollout schedules before v1 startup: %w", ErrOriginalWorkPending)
		}
	}
	return tx.Commit()
}
