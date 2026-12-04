package porttest

import (
	"context"
	"errors"
	"testing"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/policy"
)

func runApprovals(t *testing.T, newRepos Factory) {
	ctx := t.Context()
	w, p := storedPlan(t, newRepos)
	id, err := identity.NewApprovalID(w.f.gen)
	if err != nil {
		t.Fatal(err)
	}
	a := policy.Approval{
		ID:        id,
		Subject:   policy.SubjectRef{Kind: policy.PlanSubject, ID: string(p.ID), Revision: p.Hash.String()},
		Principal: identity.Principal{ID: "reviewer", Type: identity.PrincipalHuman, Claims: map[string]string{"token": "private"}},
		Decision:  policy.ApprovalGranted,
		CreatedAt: w.f.clock.Now(),
	}
	repo := w.r.Approvals
	wrong := a
	wrong.Subject.Revision = digest.Of([]byte("previous revision")).String()
	if err := repo.Create(ctx, wrong); !errors.Is(err, port.ErrNotFound) {
		t.Fatalf("create for missing plan revision = %v", err)
	}
	stop := errors.New("abort approval")
	err = w.r.Tx.WithinTransaction(ctx, func(ctx context.Context) error {
		if err := repo.Create(ctx, a); err != nil {
			return err
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("approval transaction returned %v", err)
	}
	got, err := repo.ListForPlan(ctx, p.ID)
	if err != nil || len(got) != 0 {
		t.Fatalf("aborted approval = %+v, %v", got, err)
	}
	if err := repo.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	a.ID, err = identity.NewApprovalID(w.f.gen)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Create(ctx, a); !errors.Is(err, port.ErrAlreadyExists) {
		t.Fatalf("duplicate principal record = %v", err)
	}
	got, err = repo.ListForPlan(ctx, p.ID)
	if err != nil || len(got) != 1 || got[0].ID != id || got[0].Subject != a.Subject || got[0].Principal.Claims["token"] != "[redacted]" {
		t.Fatalf("stored approval = %+v, %v", got, err)
	}
}
