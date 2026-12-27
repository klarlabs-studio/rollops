package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"time"
)

// migrationLog receives the one line a migration says about rows it left
// as they were. Whoever opens the store first runs the migration: rollopsd
// or the in-process CLI.
var migrationLog io.Writer = os.Stderr

// sortableRolloutTimes rewrites rollout times written as RFC3339Nano, which
// trims trailing zeros, in sortableTimeFormat, so the rollout lists sort by
// time (#438). The instants are unchanged; only their text is. A row whose
// time does not parse is left as it is and counted, so one damaged row
// cannot keep the store from opening after an upgrade.
func sortableRolloutTimes(ctx context.Context, tx *sql.Tx) error {
	// The legacy schema creates the table on every real open; the domain
	// migrations alone, as their own test applies them, have none.
	var tables int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'rollouts'`).Scan(&tables); err != nil || tables == 0 {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT rowid, created_at, updated_at FROM rollouts`)
	if err != nil {
		return err
	}
	type rewrite struct {
		rowid            int64
		created, updated string
	}
	var rewrites []rewrite
	for rows.Next() {
		var r rewrite
		if err := rows.Scan(&r.rowid, &r.created, &r.updated); err != nil {
			_ = rows.Close()
			return err
		}
		rewrites = append(rewrites, r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	unparsed := 0
	for _, r := range rewrites {
		created, createdErr := resortable(r.created)
		updated, updatedErr := resortable(r.updated)
		if createdErr != nil || updatedErr != nil {
			unparsed++
			continue
		}
		if created == r.created && updated == r.updated {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE rollouts SET created_at = ?, updated_at = ? WHERE rowid = ?`, created, updated, r.rowid); err != nil {
			return err
		}
	}
	if unparsed > 0 {
		_, _ = fmt.Fprintf(migrationLog, "sqlite: %d rollout row(s) have a time that does not parse and were left as they are; such a row cannot be read, and the rollout lists fail on it until it is repaired (#438)\n", unparsed)
	}
	return nil
}

func resortable(text string) (string, error) {
	t, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return "", err
	}
	return sortableTime(t), nil
}
