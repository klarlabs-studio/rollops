package sqlite

import (
	"context"

	"go.klarlabs.de/rollops/internal/app/port"
)

type replayRepo struct{ store *Store }

func (s *Store) Replays() port.ReplayRepository { return replayRepo{s} }

func (r replayRepo) Claim(ctx context.Context, rec port.Replay) (port.Replay, bool, error) {
	conn := r.store.conn(ctx)
	insert, err := conn.ExecContext(ctx, `
		INSERT INTO command_replay (owner, operation, key, fingerprint)
		VALUES (?, ?, ?, ?) ON CONFLICT (owner, operation, key) DO NOTHING`,
		rec.Owner, rec.Operation, rec.Key, rec.Fingerprint)
	if err != nil {
		return port.Replay{}, false, err
	}
	n, err := insert.RowsAffected()
	if err != nil || n == 1 {
		return rec, n == 1, err
	}
	err = conn.QueryRowContext(ctx, `
		SELECT fingerprint, result FROM command_replay
		WHERE owner = ? AND operation = ? AND key = ?`, rec.Owner, rec.Operation, rec.Key).
		Scan(&rec.Fingerprint, &rec.Result)
	return rec, false, err
}

func (r replayRepo) Complete(ctx context.Context, rec port.Replay, result string) error {
	return replayWrite(r.store.conn(ctx), ctx, `
		UPDATE command_replay SET result = ?
		WHERE owner = ? AND operation = ? AND key = ? AND fingerprint = ? AND result = ''`,
		result, rec.Owner, rec.Operation, rec.Key, rec.Fingerprint)
}

func (r replayRepo) Discard(ctx context.Context, rec port.Replay) error {
	return replayWrite(r.store.conn(ctx), ctx, `
		DELETE FROM command_replay
		WHERE owner = ? AND operation = ? AND key = ? AND fingerprint = ? AND result = ''`,
		rec.Owner, rec.Operation, rec.Key, rec.Fingerprint)
}

func replayWrite(conn querier, ctx context.Context, query string, args ...any) error {
	written, err := conn.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := written.RowsAffected()
	if err == nil && n != 1 {
		return port.ErrRevisionConflict
	}
	return err
}
