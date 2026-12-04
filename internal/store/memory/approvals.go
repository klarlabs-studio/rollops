package memory

import (
	"context"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/policy"
)

// Approvals returns the plan approval repository over this store.
func (s *Store) Approvals() port.ApprovalRepository { return approvals{s} }

type approvals struct{ s *Store }

func (r approvals) Create(ctx context.Context, a policy.Approval) error {
	if err := a.ValidateForPlan(); err != nil {
		return err
	}
	return r.s.write(ctx, func(st *state) error {
		p, ok := st.plans[identity.PlanID(a.Subject.ID)]
		if !ok || p.Hash.String() != a.Subject.Revision {
			return port.ErrNotFound
		}
		for id, prior := range st.approvals {
			if id == a.ID || (prior.Subject == a.Subject && prior.Principal.ID == a.Principal.ID) {
				return port.ErrAlreadyExists
			}
		}
		a.Principal = a.Principal.Redacted()
		st.approvals[a.ID] = a
		return nil
	})
}

func (r approvals) ListForPlan(ctx context.Context, id identity.PlanID) ([]policy.Approval, error) {
	var list []policy.Approval
	err := r.s.read(ctx, func(st *state) error {
		for _, a := range sortedByID(st.approvals, func(a policy.Approval) bool {
			return a.Subject.ID == string(id)
		}) {
			a.Principal = a.Principal.Redacted()
			list = append(list, a)
		}
		return nil
	})
	return list, err
}
