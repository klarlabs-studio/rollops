package migrate_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/migrate"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/environment"
)

const image = "registry.example.com/payments/api@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
const manifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  namespace: payments
spec:
  selector:
    matchLabels: {app: api}
  template:
    metadata:
      labels: {app: api}
    spec:
      containers:
        - name: app
          image: ` + image + `
`

func minimal() config.Config {
	return config.Config{
		APIVersion: config.SchemaVersion, Kind: config.Kind,
		Metadata: config.Metadata{Name: "payments-api", Labels: map[string]string{"rollops.version": "1.2.0"}},
		Spec: config.Spec{
			Target: config.Target{Kind: "kubernetes", Ref: "payments/prod/api", Env: "prod", Criticality: "high",
				Spec: map[string]any{"namespace": "payments", "resource": "deployment/api", "manifest": manifest}},
			Strategy: config.Strategy{Type: "rolling"},
		},
	}
}

func options() migrate.Options {
	return migrate.Options{SourceRepository: "https://github.com/example/payments", SourceRevision: strings.Repeat("a", 40)}
}

func TestTranslatePinnedImage(t *testing.T) {
	t.Parallel()
	for _, override := range []bool{false, true} {
		cfg := minimal()
		if override {
			cfg.Spec.Target.Spec["image"] = image
			cfg.Spec.Target.Spec["manifest"] = strings.ReplaceAll(manifest, image, "registry.example.com/payments/api:old")
		}
		b, err := migrate.TranslateRolloutConfig(cfg, options())
		if err != nil {
			t.Fatal(err)
		}
		if len(b.Losses) != 0 || !b.Environments[0].CanDeploy() || b.Artifact == nil || b.Release == nil {
			t.Fatalf("expected deployable project, environment and release: %+v", b)
		}
		if b.Artifact.Kind != artifact.KindOCIImage || b.Artifact.Locator != "oci://"+image ||
			b.Release.Version != "1.2.0" || b.Release.Source.Revision != options().SourceRevision ||
			len(b.Release.Artifacts) != 1 || b.Release.Artifacts[0].Role != "app" {
			t.Fatalf("artifact or release differs: %+v %+v", b.Artifact, b.Release)
		}
		if critical, _ := b.Environments[0].Targets[0].Config["criticality"].Resolve(nil); critical != "high" {
			t.Fatalf("lost criticality: %q", critical)
		}
	}
}

func TestTranslateRegisteredHealthCommand(t *testing.T) {
	t.Parallel()
	argv := []string{"/opt/rollops/readiness", "private-argument"}
	for _, tc := range []struct {
		name        string
		timeout     string
		registry    map[string][]string
		smoke       *config.SmokeTest
		wantTimeout time.Duration
	}{
		{name: "registered", registry: map[string][]string{"ready": argv}, timeout: "2s", wantTimeout: 2 * time.Second},
		{name: "unregistered"},
		{name: "ambiguous", registry: map[string][]string{"ready": argv, "other": argv}},
		{name: "timeout too long", registry: map[string][]string{"ready": argv}, timeout: "2m"},
		{name: "separate smoke command", registry: map[string][]string{"ready": argv, "smoke": {"/opt/rollops/smoke"}},
			smoke: &config.SmokeTest{Command: []string{"/opt/rollops/smoke"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, opts := minimal(), options()
			opts.SmokeCommands = tc.registry
			cfg.Spec.Rollback.HealthCheck = &config.HealthCheck{Command: argv, Timeout: tc.timeout}
			cfg.Spec.Rollback.SmokeTest = tc.smoke
			bundle, err := migrate.TranslateRolloutConfig(cfg, opts)
			requireOK(t, err)
			if tc.wantTimeout == 0 {
				if len(bundle.Losses) != 1 || bundle.Losses[0].Field != "spec.rollback.healthCheck" || bundle.Release != nil {
					t.Fatalf("expected a blocking health-check loss: %+v", bundle.Losses)
				}
				return
			}
			if len(bundle.Losses) != 0 || bundle.Release == nil || !bundle.Environments[0].CanDeploy() {
				t.Fatalf("expected a deployable health check: %+v", bundle.Losses)
			}
			check := bundle.Environments[0].Targets[0].CommandCheck
			if check == nil || check.Command != "ready" || check.ExpectExit != 0 || check.Timeout != tc.wantTimeout {
				t.Fatalf("unexpected command check: %+v", check)
			}
		})
	}
}

func TestTranslateReviewedAutomaticRollback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		auto         bool
		verification string
		trigger      string
		wantLoss     string
	}{
		{name: "full GitOps reviewed rollback", auto: true, verification: "full"},
		{name: "marker-only GitOps reviewed rollback", auto: true, verification: "shallow"},
		{name: "read-only watch", auto: true, verification: "detect"},
		{name: "custom trigger retains the loss", auto: true, trigger: "failed", wantLoss: "spec.rollback.trigger"},
		{name: "default stays manual"},
		{name: "reviewed rolling restore", auto: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, opts := minimal(), options()
			cfg.Spec.Verification = tc.verification
			cfg.Spec.Rollback = config.Rollback{Auto: tc.auto, Trigger: tc.trigger}
			opts.AutomaticRollback = true
			bundle, err := migrate.TranslateRolloutConfig(cfg, opts)
			requireOK(t, err)
			if tc.wantLoss != "" {
				if len(bundle.Losses) != 1 || bundle.Losses[0].Field != tc.wantLoss || bundle.Release != nil {
					t.Fatalf("expected a blocking rollback loss: %+v", bundle)
				}
				return
			}
			if len(bundle.Losses) != 0 || bundle.Release == nil || bundle.AutomaticRollback != tc.auto {
				t.Fatalf("unexpected automatic rollback migration: %+v", bundle)
			}
		})
	}
}

func TestTranslateSeparatesUnsupportedRollbackSettings(t *testing.T) {
	t.Parallel()
	cfg, opts := minimal(), options()
	cfg.Spec.Verification = "full"
	cfg.Spec.Rollback = config.Rollback{
		Auto: true, Trigger: "nonportable-custom-condition",
		Database: &config.DatabaseRollback{Command: []string{"private-db-operation"}},
	}
	bundle, err := migrate.TranslateRolloutConfig(cfg, opts)
	requireOK(t, err)
	want := []string{"spec.rollback.auto", "spec.rollback.trigger", "spec.rollback.database"}
	if bundle.Release != nil || len(bundle.Losses) != len(want) {
		t.Fatalf("expected separate blocking rollback losses: %+v", bundle)
	}
	if !strings.Contains(bundle.Losses[0].Reason, "distinct reviewed baseline") {
		t.Fatalf("GitOps rollback guidance = %q", bundle.Losses[0].Reason)
	}
	for i, loss := range bundle.Losses {
		if loss.Field != want[i] || strings.Contains(loss.Reason, "nonportable-custom-condition") ||
			strings.Contains(loss.Reason, "private-db-operation") {
			t.Fatalf("rollback loss %d = %+v, want field %q and redacted reason", i, loss, want[i])
		}
	}
}

func TestTranslateGitOpsDriftRepair(t *testing.T) {
	t.Parallel()
	for _, check := range []struct {
		name           string
		verification   string
		strategy       string
		schedule       string
		wantMode       config.CatalogMode
		wantMarkerOnly bool
		wantLoss       bool
	}{
		{name: "rolling repair", verification: "full", strategy: "rolling", wantMode: config.CatalogReconcile},
		{name: "canary repair", verification: "full", strategy: "canary", wantMode: config.CatalogReconcile},
		{name: "scheduled repair", verification: "full", strategy: "rolling", schedule: time.Now().Add(time.Hour).Format(time.RFC3339), wantMode: config.CatalogReconcile},
		{name: "scheduled shallow", verification: "shallow", strategy: "canary", schedule: time.Now().Add(time.Hour).Format(time.RFC3339), wantMode: config.CatalogReconcile, wantMarkerOnly: true},
		{name: "shallow", verification: "shallow", strategy: "rolling", wantMode: config.CatalogReconcile, wantMarkerOnly: true},
		{name: "shallow canary", verification: "shallow", strategy: "canary", wantMode: config.CatalogReconcile, wantMarkerOnly: true},
		{name: "detect", verification: "detect", strategy: "rolling", wantMode: config.CatalogAlert},
		{name: "default detect", strategy: "canary", wantMode: config.CatalogAlert},
		{name: "scheduled detect", verification: "detect", strategy: "rolling", schedule: time.Now().Add(time.Hour).Format(time.RFC3339), wantMode: config.CatalogAlert},
	} {
		t.Run(check.name, func(t *testing.T) {
			cfg := minimal()
			cfg.Spec.Verification = check.verification
			cfg.Spec.Strategy.Type = check.strategy
			cfg.Spec.Schedule = check.schedule
			result, err := migrate.TranslateRolloutConfig(cfg, options())
			requireOK(t, err)
			if result.GitOpsMode != check.wantMode || result.GitOpsMarkerOnly != check.wantMarkerOnly {
				t.Errorf("GitOps mode = %q, marker only = %t; want %q, %t",
					result.GitOpsMode, result.GitOpsMarkerOnly, check.wantMode, check.wantMarkerOnly)
			}
			if check.wantLoss {
				if len(result.Losses) != 1 || result.Losses[0].Field != "spec.verification" || result.Release != nil {
					t.Fatalf("drift behavior needs a review, got losses %v and release %v", result.Losses, result.Release)
				}
			} else if len(result.Losses) != 0 || result.Release == nil {
				t.Fatalf("unexpected migration loss, got %v and release %v", result.Losses, result.Release)
			}
		})
	}
}

func TestTranslateImagePolicy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode     string
		wantLoss bool
	}{
		{mode: "none"},
		{mode: "digest", wantLoss: true},
		{mode: "patch", wantLoss: true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			cfg := minimal()
			cfg.Spec.ImagePolicy = &config.ImagePolicy{Mode: tc.mode}
			bundle, err := migrate.TranslateRolloutConfig(cfg, options())
			requireOK(t, err)
			if tc.wantLoss {
				if len(bundle.Losses) != 1 || bundle.Losses[0].Field != "spec.imagePolicy" || bundle.Release != nil {
					t.Fatalf("expected active image automation to require review: %+v", bundle)
				}
				return
			}
			if len(bundle.Losses) != 0 || bundle.Release == nil || bundle.Artifact == nil || bundle.Artifact.Locator != "oci://"+image {
				t.Fatalf("expected migration with the exact image and no registry automation: %+v", bundle)
			}
		})
	}
}

func TestLossesPreventDeployment(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		field  string
		change func(*config.Config, *migrate.Options)
	}{
		{"spec.target.spec.image", func(c *config.Config, _ *migrate.Options) { c.Spec.Target.Spec["image"] = "example.com/app:latest" }},
		{"spec.target.spec.image", func(c *config.Config, _ *migrate.Options) {
			c.Spec.Target.Spec["image"] = "https://secret@example.com/app@" + strings.SplitN(image, "@", 2)[1]
		}},
		{"spec.target.spec.manifest", func(c *config.Config, _ *migrate.Options) {
			c.Spec.Target.Spec["manifest"] = manifest + "---\nkind: Secret\n"
		}},
		{"spec.target.spec.image", func(c *config.Config, _ *migrate.Options) {
			c.Spec.Target.Spec["image"] = "api@" + strings.SplitN(image, "@", 2)[1]
		}},
		{"spec.target.spec.manifest", func(c *config.Config, _ *migrate.Options) {
			c.Spec.Target.Spec["manifest"] = strings.ReplaceAll(manifest, "labels: {app: api}", "labels: {app: api, token: dont-copy}")
		}},
		{"spec.target.spec.manifest", func(c *config.Config, _ *migrate.Options) {
			c.Spec.Target.Spec["manifest"] = strings.ReplaceAll(manifest, "          image: "+image, "")
			c.Spec.Target.Spec["image"] = image
		}},
		{"spec.target.spec.context", func(c *config.Config, _ *migrate.Options) { c.Spec.Target.Spec["context"] = "private-cluster" }},
		{"spec.target.spec", func(c *config.Config, _ *migrate.Options) { c.Spec.Target.Spec["password"] = "supersecret" }},
		{"spec.target.env", func(c *config.Config, _ *migrate.Options) { c.Spec.Target.Env = "production" }},
		{"spec.environments", func(c *config.Config, _ *migrate.Options) {
			c.Spec.Environments = []config.Environment{{Name: "dev"}, {Name: "prod", Promote: true}}
		}},
		{"spec.rollback.auto", func(c *config.Config, _ *migrate.Options) { c.Spec.Rollback.Auto = true }},
		{"spec.strategy.steps", func(c *config.Config, _ *migrate.Options) {
			c.Spec.Strategy = config.Strategy{Type: "canary", Steps: []config.StrategyStep{{Weight: 25, Pause: "2minutes"}}}
		}},
		{"spec.strategy.steps", func(c *config.Config, _ *migrate.Options) {
			c.Spec.Strategy = config.Strategy{Type: "canary", Steps: []config.StrategyStep{{Weight: 50}, {Weight: 25}}}
		}},
		{"spec.risk", func(c *config.Config, _ *migrate.Options) { c.Spec.Risk.Threshold = 1.1 }},
		{"spec.risk", func(c *config.Config, _ *migrate.Options) {
			c.Spec.Risk = config.Risk{Threshold: 0.1, History: config.RiskHistory{Lookback: -5}}
		}},
		{"release.source", func(_ *config.Config, o *migrate.Options) { o.SourceRevision = "main" }},
		{"release.source", func(_ *config.Config, o *migrate.Options) {
			o.SourceRepository = "https://user:secret@example.com/org/repo"
		}},
		{"release.version", func(c *config.Config, _ *migrate.Options) { delete(c.Metadata.Labels, "rollops.version") }},
	} {
		t.Run(tt.field, func(t *testing.T) {
			cfg, opts := minimal(), options()
			tt.change(&cfg, &opts)
			b, err := migrate.TranslateRolloutConfig(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(b.Losses, func(l migrate.Loss) bool { return l.Field == tt.field }) {
				t.Fatalf("missing loss %q in %+v", tt.field, b.Losses)
			}
			if b.Artifact != nil || b.Release != nil || b.Strategy != "" || slices.ContainsFunc(b.Environments, func(e environment.Environment) bool { return e.CanDeploy() }) {
				t.Fatalf("lossy config produced deployable output: %+v", b)
			}
		})
	}
}

func TestTranslateOneExplicitEnvironment(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		stage    config.Environment
		wantLoss bool
	}{
		{name: "matching", stage: config.Environment{Name: "prod"}},
		{name: "changed scope", stage: config.Environment{Name: "dev"}, wantLoss: true},
		{name: "promotion", stage: config.Environment{Name: "prod", Promote: true}, wantLoss: true},
		{name: "strategy override", stage: config.Environment{Name: "prod", Strategy: &config.Strategy{Type: "blue-green"}}, wantLoss: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := minimal()
			cfg.Spec.Environments = []config.Environment{tc.stage}
			bundle, err := migrate.TranslateRolloutConfig(cfg, options())
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantLoss {
				if bundle.Environments[0].CanDeploy() || !slices.ContainsFunc(bundle.Losses, func(loss migrate.Loss) bool {
					return loss.Field == "spec.environments"
				}) {
					t.Fatalf("expected a blocking environment loss, got %+v", bundle)
				}
				return
			}
			if len(bundle.Losses) != 0 || !bundle.Environments[0].CanDeploy() || bundle.Environments[0].Name != cfg.Spec.Target.Env {
				t.Fatalf("expected a deployable environment in the original scope, got %+v", bundle)
			}
		})
	}
}

func TestShippedExamples(t *testing.T) {
	t.Parallel()
	want := map[string]string{
		"canary-with-analysis.example.yaml":      "spec.analysis",
		"canary-with-feature-flags.example.yaml": "spec.featureFlags",
		"helm-rollout.example.yaml":              "spec.target.spec.helm",
		"hetero/kubernetes.yaml":                 "spec.risk",
		"hetero/ssh.yaml":                        "artifact.file",
		"kubernetes-rollout.example.yaml":        "spec.target.spec.context",
		"manifest-from.example.yaml":             "spec.target.spec.manifestFrom",
		"rollout-config.example.yaml":            "spec.environments",
		"rolloutset-list.example.yaml":           "spec.target.kind",
	}
	const root = "../../../examples"
	seen := map[string]bool{}
	if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.Contains(string(data), "apiVersion: "+config.SchemaVersion) {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		seen[relative] = true
		t.Run(relative, func(t *testing.T) {
			expected, ok := want[relative]
			if !ok {
				t.Fatal("missing example expectation")
			}
			docs, err := config.LoadDocuments(data, path)
			if err != nil {
				t.Fatal(err)
			}
			for _, doc := range docs {
				b, err := migrate.TranslateRolloutConfig(*doc.Config, migrate.Options{})
				if err != nil {
					t.Fatal(err)
				}
				if b.Project.Name != doc.Config.Metadata.Name || len(b.Environments) == 0 || b.Release != nil ||
					!slices.ContainsFunc(b.Losses, func(l migrate.Loss) bool { return l.Field == expected }) {
					t.Fatalf("unexpected translation for %s: %+v", doc.Config.Metadata.Name, b)
				}
			}
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != len(want) {
		t.Fatalf("saw %v, want %v", seen, want)
	}
}

func TestTranslatePrometheusCheck(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, configEndpoint, operatorEndpoint string
		wantCheck                              bool
	}{
		{"matching endpoints", "https://metrics.example.com/prometheus/", "https://metrics.example.com/prometheus", true},
		{"endpoint is different", "https://metrics.example.com/old", "https://metrics.example.com/new", false},
		{"endpoint uses credentials", "https://reader:password@metrics.example.com", "https://reader:password@metrics.example.com", false},
		{"operator endpoint unset", "https://metrics.example.com", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := minimal()
			cfg.Spec.Analysis = &config.Analysis{Provider: "prometheus", Address: tt.configEndpoint,
				Metrics:   []config.AnalysisMetric{{Name: "failures", Query: "checkout_request_failure_ratio", Aggregation: "max"}},
				Condition: "failures < 0.02", Interval: "5s", Count: 3, FailureLimit: 1}
			opts := options()
			opts.PrometheusEndpoint = tt.operatorEndpoint
			bundle, err := migrate.TranslateRolloutConfig(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			if !tt.wantCheck {
				if len(bundle.Losses) != 1 || bundle.Losses[0].Field != "spec.analysis" || bundle.Release != nil {
					t.Fatalf("expected a migration loss: %+v", bundle)
				}
				return
			}
			if len(bundle.Losses) != 0 || bundle.Release == nil {
				t.Fatalf("expected a complete migration: %+v", bundle)
			}
			check := bundle.Environments[0].Targets[0].Prometheus
			if check == nil || check.Count != 3 || check.FailureLimit != 1 || check.Interval.String() != "5s" ||
				check.Condition != cfg.Spec.Analysis.Condition || check.Metrics[0].Query != cfg.Spec.Analysis.Metrics[0].Query ||
				check.Metrics[0].Aggregation != "max" {
				t.Fatalf("migration omitted analysis behavior: %+v", check)
			}
		})
	}
}

func TestTranslatePortableRiskCondition(t *testing.T) {
	const portable = `environment == "prod" || recentFailures > 0`
	for _, tc := range []struct {
		name     string
		expr     string
		rules    map[string]string
		wantRule string
	}{
		{"registered", portable, map[string]string{"production-risk": portable}, "production-risk"},
		{"unregistered", portable, nil, ""},
		{"ambiguous", portable, map[string]string{"one": portable, "two": portable}, ""},
		{"changed input", `changeType == "config"`, map[string]string{"one": `changeType == "config"`}, ""},
		{"computed score", `score < 0.3`, map[string]string{"one": `score < 0.3`}, ""},
		{"dependency count", `blastRadius == 0`, map[string]string{"one": `blastRadius == 0`}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := minimal()
			cfg.Spec.Risk.Sensitive = tc.expr
			opts := options()
			opts.RiskConditions = tc.rules
			bundle, err := migrate.TranslateRolloutConfig(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantRule == "" {
				if bundle.Environments[0].CanDeploy() || !slices.ContainsFunc(bundle.Losses, func(loss migrate.Loss) bool {
					return loss.Field == "spec.risk" && !strings.Contains(loss.Reason, tc.expr)
				}) {
					t.Fatalf("unsafe migration bundle: %+v", bundle)
				}
				return
			}
			if len(bundle.Losses) != 0 || !bundle.Environments[0].CanDeploy() ||
				bundle.Environments[0].Targets[0].ApprovalRiskCondition != tc.wantRule {
				t.Fatalf("missing registered approval rule: %+v", bundle)
			}
		})
	}
}

func TestTranslateCatalogImageWriteback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mode, oldTag, pattern, wantTag string
		wantLoss                             bool
	}{
		{name: "digest defaults to latest", mode: "digest", wantTag: "latest"},
		{name: "digest preserves tracking tag", mode: "digest", oldTag: "candidate", wantTag: "candidate"},
		{name: "semver preserves mode and pattern", mode: "patch", oldTag: "v1.2.0", pattern: `v1\.2\.[0-9]+`},
		{name: "semver anchor requires review", mode: "minor", oldTag: "1.1.0", wantLoss: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := minimal()
			cfg.Spec.Verification = "full"
			cfg.Spec.ImagePolicy = &config.ImagePolicy{Mode: tc.mode, Pattern: tc.pattern, AllowedRegistries: []string{"registry.example.com"}, Writeback: "pull-request"}
			if tc.oldTag != "" {
				cfg.Spec.Target.Spec["image"] = strings.Replace(image, "@", ":"+tc.oldTag+"@", 1)
			}
			bundle, err := migrate.TranslateRolloutConfig(cfg, options())
			requireOK(t, err)
			if tc.wantLoss {
				if len(bundle.Losses) != 1 || bundle.Losses[0].Field != "spec.imagePolicy" {
					t.Fatalf("expected review for changed semver anchor: %+v", bundle)
				}
				return
			}
			p := bundle.GitOpsImagePolicy
			if len(bundle.Losses) > 0 || p == nil || p.Mode != tc.mode || p.Tag != tc.wantTag || p.Pattern != tc.pattern ||
				p.Writeback != config.WritebackPullRequest || len(p.AllowedRegistries) != 1 || p.AllowedRegistries[0] != "registry.example.com" {
				t.Fatalf("expected equivalent catalog image policy: %+v, %+v", bundle, p)
			}
		})
	}
}

// A production Deployment carries environment, probes, security contexts,
// pull secrets and volumes. The preview must translate it, not report the
// manifest as a loss, and keep all of it in the binding.
func TestTranslateAProductionShapedDeployment(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "target", "kubernetes", "testdata", "inline-deployment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := minimal()
	cfg.Spec.Target.Ref = "shop/prod/api"
	cfg.Spec.Target.Spec = map[string]any{"namespace": "shop", "resource": "deployment/api", "manifest": string(raw)}
	b, err := migrate.TranslateRolloutConfig(cfg, options())
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Losses) != 0 || b.Artifact == nil {
		t.Fatalf("production-shaped Deployment not translated: %+v", b.Losses)
	}
	kept, _ := b.Environments[0].Targets[0].Config["manifest"].Resolve(nil)
	for _, field := range []string{"secretKeyRef", "readinessProbe", "imagePullSecrets", "readOnlyRootFilesystem", "sizeLimit", "podAntiAffinity"} {
		if !strings.Contains(kept, field) {
			t.Errorf("translated manifest dropped %s", field)
		}
	}

	cfg.Spec.Target.Spec["manifest"] = strings.Replace(string(raw), "            - {name: GOMEMLIMIT",
		"            - {name: SHOP_PASSWORD, value: hunter2}\n            - {name: GOMEMLIMIT", 1)
	b, err = migrate.TranslateRolloutConfig(cfg, options())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(b.Losses, func(l migrate.Loss) bool { return l.Field == "spec.target.spec.manifest" }) {
		t.Fatalf("literal credential translated into the catalog: %+v", b.Losses)
	}
}
