package engine

import (
	"context"
	"testing"

	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func TestFreeze_BlocksApplyUntilLifted(t *testing.T) {
	g := &security.Guardrails{Freeze: security.NewFreeze(), Floor: security.DefaultPolicyFloor()}
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	e, _ := newEngine(t, fake, WithGuardrails(g))
	ctx := context.Background()
	by := rollout.Identity{Kind: "human", Name: "felix"}

	active, reason, err := e.Freeze(ctx, true, by, "incident-42")
	if err != nil || !active || reason != "incident-42" {
		t.Fatalf("engage = active:%v reason:%q err:%v", active, reason, err)
	}
	if a, _, err := e.FreezeStatus(ctx); err != nil || !a {
		t.Error("FreezeStatus should report active")
	}
	if _, err := e.Apply(ctx, ApplyRequest{Config: loadConfig(t)}); err == nil {
		t.Fatal("apply must be blocked while frozen")
	}

	active, _, err = e.Freeze(ctx, false, by, "")
	if err != nil || active {
		t.Fatalf("lift = active:%v err:%v", active, err)
	}
	if _, err := e.Apply(ctx, ApplyRequest{Config: loadConfig(t)}); err != nil {
		t.Fatalf("apply after unfreeze: %v", err)
	}
}

func TestFreeze_SurvivesStoreReopen(t *testing.T) {
	g := &security.Guardrails{Freeze: security.NewFreeze(), Floor: security.DefaultPolicyFloor()}
	fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
	e, db := newEngine(t, fake, WithGuardrails(g))
	ctx := context.Background()
	by := rollout.Identity{Kind: "human", Name: "felix"}

	if _, _, err := e.Freeze(ctx, true, by, "incident-42"); err != nil {
		t.Fatal(err)
	}

	g2 := &security.Guardrails{Freeze: security.NewFreeze(), Floor: security.DefaultPolicyFloor()}
	rec, err := db.LoadFreeze(ctx)
	if err != nil {
		t.Fatalf("LoadFreeze: %v", err)
	}
	if !rec.Active || rec.Reason != "incident-42" {
		t.Fatalf("persisted freeze = %+v", rec)
	}
	g2.Freeze.Engage(rec.By, rec.Reason)
	e2 := New(db, e.reg, WithGuardrails(g2))
	if _, err := e2.Apply(ctx, ApplyRequest{Config: loadConfig(t)}); err == nil {
		t.Fatal("apply after reopen must be blocked by restored freeze")
	}
}

func TestFreezeStatusReadsSharedStore(t *testing.T) {
	ctx := t.Context()
	fake := &fakeTarget{}
	writer, db := newEngine(t, fake, WithGuardrails(&security.Guardrails{Freeze: security.NewFreeze()}))
	reader := New(db, writer.reg, WithGuardrails(&security.Guardrails{
		Freeze: security.NewFreeze(),
		FreezeSource: func(ctx context.Context) (bool, string, error) {
			state, err := db.LoadFreeze(ctx)
			return state.Active, state.Reason, err
		},
	}))
	operator := rollout.Identity{Kind: "human", Name: "responder"}
	if _, _, err := writer.Freeze(ctx, true, operator, "incident-42"); err != nil {
		t.Fatal(err)
	}
	if active, reason, err := reader.FreezeStatus(ctx); err != nil || !active || reason != "incident-42" {
		t.Fatalf("second replica reported active=%t reason=%q error=%v", active, reason, err)
	}
	if _, _, err := writer.Freeze(ctx, false, operator, "incident resolved"); err != nil {
		t.Fatal(err)
	}
	if active, reason, err := reader.FreezeStatus(ctx); err != nil || active || reason != "" {
		t.Fatalf("second replica missed the lift: active=%t reason=%q error=%v", active, reason, err)
	}
}

func TestFreeze_NotConfigured(t *testing.T) {
	e, _ := newEngine(t, &fakeTarget{}) // no guardrails wired
	if _, _, err := e.Freeze(context.Background(), true, rollout.Identity{}, ""); err == nil {
		t.Fatal("freeze without guardrails must error")
	}
}
