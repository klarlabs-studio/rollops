package sqlite

import (
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
)

func TestPlansUpgradeFromDomainSchema0013(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "rollops.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	err = func() error {
		defer func() { _ = db.Close() }()
		if err := applyLegacySchema(ctx, db); err != nil {
			return err
		}
		if err := baselineLegacySchema(ctx, db); err != nil {
			return err
		}
		if err := applyVersioned(ctx, db, []migration{{version: 13, name: "domain_model", sql: migration0013}}); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, `
			INSERT INTO projects (id, name, created_at, updated_at)
			VALUES ('prj_1', 'checkout', '2026-09-19T12:00:00Z', '2026-09-19T12:00:00Z');
			INSERT INTO environments (id, project_id, name, kind, revision)
			VALUES ('env_1', 'prj_1', 'production', 'production', 4);
			INSERT INTO target_bindings (environment_id, name, driver, position)
			VALUES ('env_1', 'primary', 'kubernetes', 0);
			INSERT INTO releases (id, project_id, version, fingerprint, source, created_by, created_at)
			VALUES ('rel_1', 'prj_1', '2.0.0', 'fixture-fingerprint', '{}', '{}', '2026-09-19T12:00:00Z');`)
		return err
	}()
	if err != nil {
		t.Fatalf("seed schema 0013: %v", err)
	}

	s, err := OpenChecked(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if got := appliedVersions(t, s.db); !slices.Equal(got, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32, 33, 34, 35, 36}) {
		t.Fatalf("schema versions after upgrade: %v", got)
	}
	env, err := s.Environments().Get(ctx, "env_1")
	if err != nil || env.Revision != 4 || len(env.Targets) != 1 ||
		env.Targets[0].ApprovalRiskHistory != (policy.RiskHistory{}) || env.Targets[0].ApprovalRiskCondition != "" {
		t.Fatalf("load pre-upgrade environment: %+v, %v", env, err)
	}

	p, err := plan.New(identity.NewSequenceGenerator(),
		identity.NewFixedClock(time.Date(2026, 9, 19, 12, 0, 0, 456, time.UTC)),
		identity.Principal{ID: "u1", Type: identity.PrincipalHuman, Claims: map[string]string{"token": "fixture-value"}},
		time.Hour, plan.DeploymentPlan{
			ProjectID: env.ProjectID, EnvironmentID: env.ID, ReleaseID: "rel_1",
			BaseRevision: env.Revision, Strategy: deployment.StrategyRolling,
			Operations: []plan.PlannedOperation{{
				ID: "op_1", Target: "primary", Kind: plan.OperationApply, Summary: "update checkout",
				Diff: plan.Diff{Changes: []plan.Change{{Path: "env.AUTH", Sensitive: true}}},
			}},
			Policy: policy.Decision{Allowed: true, Risk: policy.RiskAssessment{Level: policy.RiskLow}},
		})
	if err != nil {
		t.Fatal(err)
	}
	// The repository must sanitize its input even after construction.
	p.CreatedBy.Claims["token"] = "fixture-value"
	p.Operations[0].Diff.Changes[0].To = "fixture-value"
	if err := s.Plans().Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	var encoded string
	if err := s.db.QueryRowContext(ctx, `SELECT operations || created_by FROM plans WHERE id = ?`, p.ID).Scan(&encoded); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(encoded, "fixture-value") {
		t.Fatal("SQLite stored a sensitive value")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenChecked(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	stored, err := reopened.Plans().Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := stored.CheckApplicable(p.CreatedAt, env.Revision); err != nil {
		t.Fatalf("persisted plan failed applicability: %v", err)
	}
	if _, err := reopened.db.ExecContext(ctx, `UPDATE plans SET strategy = 'recreate' WHERE id = ?`, p.ID); err != nil {
		t.Fatal(err)
	}
	edited, err := reopened.Plans().Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := edited.CheckApplicable(p.CreatedAt, env.Revision); !errors.Is(err, plan.ErrPlanTampered) {
		t.Fatalf("edited stored plan applicability = %v, want ErrPlanTampered", err)
	}
}
