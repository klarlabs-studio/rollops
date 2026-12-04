package porttest

import (
	"context"
	"errors"
	"testing"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
)

func runEvents(t *testing.T, newRepos Factory) {
	ctx := t.Context()
	repos := newRepos(t)
	f := newFixture()
	principal := identity.Principal{ID: "operator", Type: identity.PrincipalHuman}
	id, err := identity.NewDeploymentID(f.gen)
	if err != nil {
		t.Fatal(err)
	}
	first, err := event.New(f.gen, f.clock, principal, event.Event{
		Type: event.DeploymentStarted, AggregateType: event.AggregateDeployment,
		AggregateID: string(id), Payload: []byte(`{"phase":"deploying"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := event.New(f.gen, f.clock, principal, event.Event{
		Type: event.DeploymentVerificationStarted, AggregateType: event.AggregateDeployment,
		AggregateID: string(id), CorrelationID: first.ID, CausationID: first.ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := repos.Events.Append(ctx, first); !errors.Is(err, port.ErrNoTransaction) {
		t.Fatalf("append outside transaction = %v", err)
	}
	other := newRepos(t)
	rollback := errors.New("roll back")
	err = repos.Tx.WithinTransaction(ctx, func(ctx context.Context) error {
		if _, err := other.Events.Append(ctx, first); !errors.Is(err, port.ErrNoTransaction) {
			t.Fatalf("append to another store inside transaction = %v", err)
		}
		if _, err := repos.Events.Append(ctx, first); err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	if got, err := repos.Events.Timeline(ctx, port.Page{}); err != nil || len(got) != 0 {
		t.Fatalf("timeline after rollback = %+v, %v", got, err)
	}
	if _, err := repos.Events.LatestForAggregate(ctx, event.AggregateDeployment, string(id)); !errors.Is(err, port.ErrNotFound) {
		t.Fatalf("latest for empty aggregate = %v", err)
	}
	if err := repos.Tx.WithinTransaction(ctx, func(ctx context.Context) error {
		if _, err := repos.Events.Append(ctx, first); err != nil {
			return err
		}
		if _, err := repos.Events.Append(ctx, first); !errors.Is(err, port.ErrAlreadyExists) {
			t.Fatalf("duplicate event ID = %v", err)
		}
		_, err := repos.Events.Append(ctx, second)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	page, err := repos.Events.ForAggregate(ctx, event.AggregateDeployment, string(id), port.Page{Limit: 1})
	if err != nil || len(page) != 1 || page[0].ID != first.ID || page[0].Sequence != 1 {
		t.Fatalf("first page = %+v, %v", page, err)
	}
	page[0].Payload[0] = 'x'
	all, err := repos.Events.Timeline(ctx, port.Page{})
	if err != nil || len(all) != 2 || string(all[0].Payload) != string(first.Payload) {
		t.Fatalf("global timeline = %+v, %v", all, err)
	}
	next, err := repos.Events.ForCorrelation(ctx, first.ID, port.Page{After: page[0].Sequence})
	if err != nil || len(next) != 1 || next[0].ID != second.ID || next[0].Sequence != 2 {
		t.Fatalf("second page = %+v, %v", next, err)
	}
	latest, err := repos.Events.LatestForAggregate(ctx, event.AggregateDeployment, string(id))
	if err != nil || latest.ID != second.ID {
		t.Fatalf("latest = %+v, %v", latest, err)
	}
}
