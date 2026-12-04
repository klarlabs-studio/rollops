package sqlite

import (
	"context"
	"errors"
	"testing"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store"
)

func TestEventAndRolloutTransaction(t *testing.T) {
	db := openTemp(t)
	ctx := t.Context()
	ids := identity.NewSequenceGenerator()
	deploymentID, err := identity.NewDeploymentID(ids)
	if err != nil {
		t.Fatal(err)
	}
	e, err := event.New(ids, identity.NewSystemClock(), identity.Principal{
		ID: "felix", Type: identity.PrincipalHuman, Claims: map[string]string{"token": "secret claim"},
	}, event.Event{
		Type: event.DeploymentStarted, AggregateType: event.AggregateDeployment,
		AggregateID: string(deploymentID), Metadata: map[string]string{"password": "secret metadata"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Events().Append(ctx, e); !errors.Is(err, port.ErrNoTransaction) {
		t.Fatalf("append outside transaction = %v", err)
	}

	for _, fail := range []bool{true, false} {
		r := sampleRollout(e.AggregateID, rollout.PhaseDeploying)
		err := db.WithinTransaction(ctx, func(ctx context.Context) error {
			if err := db.SaveRollout(ctx, r); err != nil {
				return err
			}
			if _, err := db.Events().Append(ctx, e); err != nil {
				return err
			}
			if fail {
				_, err := db.Events().Append(ctx, e)
				return err
			}
			return nil
		})
		got, readErr := db.Events().Timeline(ctx, port.Page{})
		if readErr != nil {
			t.Fatal(readErr)
		}
		_, loadErr := db.LoadRollout(ctx, r.ID)
		if fail {
			if !errors.Is(err, port.ErrAlreadyExists) || len(got) != 0 || !errors.Is(loadErr, store.ErrNotFound) {
				t.Fatalf("rollback: mutation = %v, events = %v, state = %v", err, got, loadErr)
			}
		} else if err != nil || loadErr != nil || len(got) != 1 || got[0].Sequence != 1 ||
			got[0].Principal.Claims["token"] == "secret claim" || got[0].Metadata["password"] == "secret metadata" {
			t.Fatalf("commit: mutation = %v, events = %v, state = %v", err, got, loadErr)
		}
	}
}

func TestEventReaderPreservesUnknownTypes(t *testing.T) {
	db := openTemp(t)
	ctx := t.Context()
	_, err := db.db.ExecContext(ctx, `
		INSERT INTO events (id, type, version, aggregate_type, aggregate_id, at, principal, correlation_id, payload)
		VALUES ('evt_future', 'deployment.future', 2, 'deployment', 'dep_future', '2026-12-04T10:00:00Z',
		        '{"ID":"ops","Type":"system"}', 'evt_future', '{"code":"future"}')`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.Events().Timeline(ctx, port.Page{})
	if err != nil || len(got) != 1 || got[0].Type != "deployment.future" ||
		got[0].Version != 2 || string(got[0].Payload) != `{"code":"future"}` {
		t.Fatalf("future event = %+v, %v", got, err)
	}
}
