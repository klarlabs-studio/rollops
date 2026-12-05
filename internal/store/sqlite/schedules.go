package sqlite

import (
	"context"
	"fmt"
	"time"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
)

func (s *Store) PlanSchedules() port.PlanScheduleRepository { return scheduleRepo{s} }

type scheduleRepo struct{ s *Store }

const scheduleFields = `s.plan_id, s.target_ref, s.actor_id, s.actor_kind, s.queued_at, s.finished_at, s.cancelled`

func scheduledPlanTime(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return encodeTime(at)
}

func (r scheduleRepo) Enqueue(ctx context.Context, schedule plan.Schedule, at time.Time) (bool, error) {
	result, err := r.s.conn(ctx).ExecContext(ctx, `INSERT INTO deployment_schedules
		(plan_id, target_ref, actor_id, actor_kind, queued_at, due_unix_us) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (plan_id) DO NOTHING`, schedule.PlanID, schedule.TargetRef, schedule.ActorID, schedule.ActorKind, encodeTime(schedule.QueuedAt), at.UnixMicro())
	if err != nil {
		return false, wrap("enqueue deployment plan", err)
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (r scheduleRepo) Get(ctx context.Context, id identity.PlanID) (plan.Schedule, error) {
	schedule, err := scanSchedule(r.s.conn(ctx).QueryRowContext(ctx,
		`SELECT `+scheduleFields+` FROM deployment_schedules s WHERE s.plan_id = ?`, id))
	return schedule, notFoundAs(err, fmt.Sprintf("schedule for plan %s", id))
}

func (r scheduleRepo) Due(ctx context.Context, now time.Time) ([]plan.Schedule, error) {
	return r.list(ctx, `SELECT `+scheduleFields+` FROM deployment_schedules s
		WHERE s.finished_at = '' AND s.due_unix_us <= ? AND NOT EXISTS (SELECT 1 FROM rollouts WHERE id = s.plan_id)
		ORDER BY s.due_unix_us, s.plan_id`, now.UnixMicro())
}

func (r scheduleRepo) Pending(ctx context.Context) ([]plan.Schedule, error) {
	return r.list(ctx, `SELECT `+scheduleFields+` FROM deployment_schedules s
		WHERE s.finished_at = '' AND NOT EXISTS (SELECT 1 FROM rollouts WHERE id = s.plan_id)
		ORDER BY s.due_unix_us, s.plan_id`)
}

func (r scheduleRepo) ListForEnvironment(ctx context.Context, id identity.EnvironmentID) ([]plan.Schedule, error) {
	return r.list(ctx, `SELECT `+scheduleFields+` FROM deployment_schedules s JOIN plans p ON p.id = s.plan_id
		WHERE p.environment_id = ? AND NOT EXISTS (SELECT 1 FROM rollouts WHERE id = s.plan_id)`, id)
}

func (r scheduleRepo) FinishWithoutAdmission(ctx context.Context, id identity.PlanID, now time.Time, cancelled bool) (bool, error) {
	result, err := r.s.conn(ctx).ExecContext(ctx, `UPDATE deployment_schedules SET finished_at = ?, cancelled = ?
		WHERE plan_id = ? AND finished_at = '' AND NOT EXISTS (SELECT 1 FROM rollouts WHERE id = ?)`, encodeTime(now), cancelled, id, id)
	if err != nil {
		return false, wrap("finish deployment schedule", err)
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (r scheduleRepo) list(ctx context.Context, query string, args ...any) ([]plan.Schedule, error) {
	rows, err := r.s.conn(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, wrap("read deployment schedules", err)
	}
	defer func() { _ = rows.Close() }()
	var schedules []plan.Schedule
	for rows.Next() {
		schedule, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		schedules = append(schedules, schedule)
	}
	return schedules, rows.Err()
}

func scanSchedule(row scanner) (plan.Schedule, error) {
	var schedule plan.Schedule
	var queued, finished string
	if err := row.Scan(&schedule.PlanID, &schedule.TargetRef, &schedule.ActorID, &schedule.ActorKind, &queued, &finished, &schedule.Cancelled); err != nil {
		return schedule, err
	}
	var err error
	if schedule.QueuedAt, err = decodeTime(queued); err != nil {
		return schedule, err
	}
	if finished != "" {
		schedule.FinishedAt, err = decodeTime(finished)
	}
	return schedule, err
}
