package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// sortableRolloutTimes rewrites rollout times written as RFC3339Nano, which
// trims trailing zeros, in sortableTimeFormat, so the rollout lists sort by
// time (#438). The instants are unchanged; only their text is.
func sortableRolloutTimes(ctx context.Context, tx *sql.Tx) error {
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
	for _, r := range rewrites {
		created, err := resortable(r.created)
		if err != nil {
			return fmt.Errorf("rollout row %d created_at: %w", r.rowid, err)
		}
		updated, err := resortable(r.updated)
		if err != nil {
			return fmt.Errorf("rollout row %d updated_at: %w", r.rowid, err)
		}
		if created == r.created && updated == r.updated {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE rollouts SET created_at = ?, updated_at = ? WHERE rowid = ?`, created, updated, r.rowid); err != nil {
			return err
		}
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
