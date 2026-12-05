package engine

import (
	"math"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/rollout"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func TestApplyCompletionWithoutHealthEvidenceBlocksPromotion(t *testing.T) {
	fake := &fakeTarget{}
	e, db := newEngine(t, fake)
	ctx := t.Context()
	cfg := loadConfig(t)
	r, err := e.Apply(ctx, ApplyRequest{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if r.Phase != rollout.PhaseVerifying {
		t.Fatalf("apply = %+v, %v; want verifying", r, err)
	}

	report, err := e.Verify(ctx, r.ID)
	if err != nil || report.OK || gateByName(t, report, GateHealth).Status != GateInconclusive {
		t.Fatalf("verify ok=%t gates=%+v err=%v; want inconclusive health", report.OK, report.Gates, err)
	}
	if _, err := e.Promote(ctx, r.ID, rollout.Identity{}, false); err == nil {
		t.Fatal("manual promotion accepted unknown health")
	}
	if _, err := e.VerifyOrRollback(ctx, r.ID, r.Desired, cfg); err == nil {
		t.Fatal("automatic promotion accepted unknown health")
	}
	saved, err := db.LoadRollout(ctx, r.ID)
	if err != nil || saved.Phase != rollout.PhaseVerifying || len(fake.applied) != 1 {
		t.Fatalf("stored rollout = %+v, %v; apply calls = %d", saved, err, len(fake.applied))
	}
}

func TestMissingMetricBlocksPromotionWithoutRollback(t *testing.T) {
	for _, tc := range []struct {
		name          string
		removeFromGit bool
		legacyRollout bool
	}{
		{name: "same config"},
		{name: "live config removed analysis", removeFromGit: true},
		{name: "legacy rollout uses supplied config", legacyRollout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeTarget{health: targetv1.HealthStatus{State: targetv1.HealthHealthy}}
			e, db := newEngine(t, fake, WithMetricAnalysis(), WithMetricsProvider(fixedMetrics(math.NaN())))
			ctx := t.Context()
			cfg, err := config.Load([]byte(analysisYAML))
			if err != nil {
				t.Fatal(err)
			}
			// A non-finite provider sample must never be treated as evidence
			// even when the CEL expression would accept the measurement.
			cfg.Spec.Analysis.Condition = "true"
			r, err := e.Apply(ctx, ApplyRequest{Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			if tc.removeFromGit {
				cfg.Spec.Analysis = nil
			}

			report, err := e.Verify(ctx, r.ID)
			if err != nil || report.OK || gateByName(t, report, GateAnalysis).Status != GateInconclusive {
				t.Fatalf("verify ok=%t gates=%+v err=%v; want inconclusive analysis", report.OK, report.Gates, err)
			}
			if _, err := e.Promote(ctx, r.ID, rollout.Identity{}, false); err == nil {
				t.Fatal("manual promotion accepted missing metrics")
			}
			if tc.legacyRollout {
				r.Analysis = nil // a rollout written before descriptors were captured
				if err := db.SaveRollout(ctx, *r); err != nil {
					t.Fatal(err)
				}
			}
			prior := rollout.Manifest{Kind: "fake", Checksum: "prior"}
			out, err := e.VerifyOrRollback(ctx, r.ID, prior, cfg)
			if err == nil || !strings.Contains(err.Error(), "inconclusive") || out.RolledBack {
				t.Fatalf("automatic verification = %+v, %v; want blocked without rollback", out, err)
			}
			saved, err := db.LoadRollout(ctx, r.ID)
			if err != nil || saved.Phase != rollout.PhaseVerifying || len(fake.applied) != 1 {
				t.Fatalf("stored rollout = %+v, %v; apply calls = %d", saved, err, len(fake.applied))
			}
		})
	}
}
