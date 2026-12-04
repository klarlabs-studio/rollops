package sqlite

import (
	"context"
	"fmt"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/policy"
)

// Approvals returns the plan approval repository over this store.
func (s *Store) Approvals() port.ApprovalRepository { return approvalRepo{s} }

type approvalRepo struct{ s *Store }

func (r approvalRepo) Create(ctx context.Context, a policy.Approval) error {
	if err := a.ValidateForPlan(); err != nil {
		return err
	}
	principal, err := encodePrincipal(a.Principal)
	if err != nil {
		return err
	}
	return r.s.WithinTransaction(ctx, func(ctx context.Context) error {
		q := r.s.conn(ctx)
		result, err := q.ExecContext(ctx, `
			INSERT INTO plan_approvals (id, plan_id, plan_hash, principal_id, principal, decision, reason, created_at, expires_at)
			SELECT ?, id, hash, ?, ?, ?, ?, ?, ? FROM plans WHERE id = ? AND hash = ?
			ON CONFLICT DO NOTHING`,
			a.ID, a.Principal.ID, principal, a.Decision, a.Reason,
			encodeTime(a.CreatedAt), encodeTime(a.ExpiresAt), a.Subject.ID, a.Subject.Revision)
		if err != nil {
			return wrap("insert plan approval", err)
		}
		n, err := result.RowsAffected()
		if err != nil || n == 1 {
			return err
		}
		if err := q.QueryRowContext(ctx, `SELECT 1 FROM plans WHERE id = ? AND hash = ?`, a.Subject.ID, a.Subject.Revision).Scan(new(int)); err != nil {
			return notFoundAs(err, "approval plan revision")
		}
		return port.ErrAlreadyExists
	})
}

func (r approvalRepo) ListForPlan(ctx context.Context, id identity.PlanID) ([]policy.Approval, error) {
	rows, err := r.s.conn(ctx).QueryContext(ctx, `
		SELECT id, plan_hash, principal, decision, reason, created_at, expires_at
		FROM plan_approvals WHERE plan_id = ? ORDER BY id`, id)
	if err != nil {
		return nil, wrap("list plan approvals", err)
	}
	defer func() { _ = rows.Close() }()
	var approvals []policy.Approval
	for rows.Next() {
		a := policy.Approval{Subject: policy.SubjectRef{Kind: policy.PlanSubject, ID: string(id)}}
		var principal, created, expires string
		if err := rows.Scan(&a.ID, &a.Subject.Revision, &principal, &a.Decision, &a.Reason, &created, &expires); err != nil {
			return nil, wrap("read plan approval", err)
		}
		a.Principal, err = decodePrincipal(principal)
		if err != nil {
			return nil, fmt.Errorf("sqlite: decode approver: %w", err)
		}
		a.CreatedAt, err = decodeTime(created)
		if err != nil {
			return nil, err
		}
		a.ExpiresAt, err = decodeTime(expires)
		if err != nil {
			return nil, err
		}
		if err := a.ValidateForPlan(); err != nil {
			return nil, err
		}
		approvals = append(approvals, a)
	}
	return approvals, rows.Err()
}
