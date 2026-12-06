package migrate_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/app/migrate"
)

func TestTranslateKubernetesPrune(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "workload.yaml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		bundle    bool
		setting   any
		wantPrune bool
		wantLoss  bool
	}{
		{name: "bundle removes reviewed objects", bundle: true, setting: true, wantPrune: true},
		{name: "disabled bundle", bundle: true, setting: false},
		{name: "disabled inline", setting: false},
		{name: "inline lacks a supporting object inventory", setting: true, wantLoss: true},
		{name: "malformed value", bundle: true, setting: "sometimes", wantLoss: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := minimal()
			cfg.Spec.Target.Spec["prune"] = tc.setting
			opts := options()
			if tc.bundle {
				delete(cfg.Spec.Target.Spec, "manifest")
				cfg.Spec.Target.Spec["manifestFrom"] = map[string]any{"path": "workload.yaml"}
				opts.ConfigRoot = root
			}
			b, err := migrate.TranslateRolloutConfig(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantLoss {
				if b.Release != nil || !slices.ContainsFunc(b.Losses, func(loss migrate.Loss) bool {
					return loss.Field == "spec.target.spec.prune"
				}) {
					t.Fatalf("expected a blocking prune loss, got %+v", b)
				}
				return
			}
			if len(b.Losses) > 0 || !b.Environments[0].CanDeploy() {
				t.Fatalf("expected deployable environment, got %+v", b)
			}
			ref, present := b.Environments[0].Targets[0].Config["prune"]
			if present != tc.wantPrune {
				t.Fatalf("prune present=%v, want %v", present, tc.wantPrune)
			}
			if present {
				if got, err := ref.Resolve(nil); err != nil || got != "true" {
					t.Fatalf("prune = %q, err=%v", got, err)
				}
			}
		})
	}
}

func TestTranslateKubernetesReapDisabled(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "workload.yaml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		bundle   bool
		setting  any
		hasTypes bool
		wantLoss bool
	}{
		{name: "disabled inline", setting: false},
		{name: "disabled bundle", bundle: true, setting: false, hasTypes: true},
		{name: "types without opt in", hasTypes: true},
		{name: "enabled inline", setting: true, wantLoss: true},
		{name: "enabled bundle", bundle: true, setting: true, hasTypes: true, wantLoss: true},
		{name: "malformed value", bundle: true, setting: "true", wantLoss: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, opts := minimal(), options()
			if tc.setting != nil {
				cfg.Spec.Target.Spec["reapOnDelete"] = tc.setting
			}
			if tc.hasTypes {
				cfg.Spec.Target.Spec["reapTypes"] = []string{"deployment", "service"}
			}
			if tc.bundle {
				delete(cfg.Spec.Target.Spec, "manifest")
				cfg.Spec.Target.Spec["manifestFrom"] = map[string]any{"path": "workload.yaml"}
				opts.ConfigRoot = root
			}
			b, err := migrate.TranslateRolloutConfig(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantLoss {
				if b.Release != nil || !slices.ContainsFunc(b.Losses, func(loss migrate.Loss) bool {
					return loss.Field == "spec.target.spec.reapOnDelete"
				}) {
					t.Fatalf("expected a blocking teardown loss, got %+v", b)
				}
				if tc.setting == true && !slices.ContainsFunc(b.Losses, func(loss migrate.Loss) bool {
					return loss.Field == "spec.target.spec.reapOnDelete" && strings.Contains(loss.Reason, "rollops retire plan")
				}) {
					t.Fatalf("enabled teardown did not identify the v1 replacement: %+v", b.Losses)
				}
				return
			}
			if len(b.Losses) > 0 || !b.Environments[0].CanDeploy() {
				t.Fatalf("expected deployable environment, got %+v", b)
			}
			config := b.Environments[0].Targets[0].Config
			for _, key := range []string{"reapOnDelete", "reapTypes", "prune"} {
				if _, present := config[key]; present {
					t.Fatalf("disabled teardown leaked into the binding as %s", key)
				}
			}
		})
	}
}
