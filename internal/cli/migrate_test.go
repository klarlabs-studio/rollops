package cli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/cli"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store/sqlite"
)

func TestMigrationPreview(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollops.yaml")
	input, err := os.ReadFile("../../examples/kubernetes-rollout.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(input), "type: rolling", "type: canary\n    steps: [{weight: 25, pause: 2m}]", 1)
	cfg = strings.ReplaceAll(cfg, "      context: minikube\n", "")
	cfg = strings.Replace(cfg, "    criticality: medium", "    criticality: medium\n    env: prod", 1)
	cfg = strings.Replace(cfg, "registry.k8s.io/pause:3.9", "registry.k8s.io/pause@sha256:"+strings.Repeat("a", 64), 1)
	cfg = strings.Replace(cfg, "        kind: Deployment", "        kind: Deployment # private-comment", 1)
	const metricsEndpoint = "https://metrics.example.com/prometheus"
	t.Setenv(config.PrometheusEndpointEnv, metricsEndpoint)
	const probeURL = "https://checkout.example.com/ready"
	t.Setenv(config.HTTPProbeEnv, `{"checkout-ready":"`+probeURL+`"}`)
	t.Setenv(config.SmokeCommandsEnv, `{"checkout-smoke":["/usr/bin/true","private-argument"]}`)
	const sensitivity = `environment == "private-migration-signal" || recentFailures > 0`
	registry, err := json.Marshal(map[string]string{"checkout-sensitive": sensitivity})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROLLOPS_RISK_CONDITIONS", string(registry))
	cfg += `
  risk:
    threshold: 0.4
    sensitive: '` + sensitivity + `'
    history: {lookback: 5, weight: 0.3, maxFailures: 2}
  rollback:
    auto: true
    smokeTest:
      command: [/usr/bin/true, private-argument]
      expectExit: 3
    healthCheck:
      http: ` + probeURL + `
      timeout: 2s
  analysis:
    provider: prometheus
    address: ` + metricsEndpoint + `
    metrics: [{name: errors, query: pause_error_ratio}]
    condition: errors < 0.02
    count: 2
    interval: 5s
`
	at := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	cfg += "  schedule: " + at.Format(time.RFC3339) + "\n"
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	app := &cli.App{Out: &out}
	args := []string{"migrate", "config", path, "--version", "1.0", "--source-repository",
		"https://github.com/example/pause", "--source-revision", strings.Repeat("b", 40)}
	if err := app.Run(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"field": "spec.rollback.auto"`) || strings.Contains(out.String(), `"plan":`) {
		t.Fatalf("preview silently changed automatic rollback: %s", &out)
	}
	out.Reset()
	if err := app.Run(t.Context(), append(args, "--automatic-rollback", "true")); err != nil {
		t.Fatal(err)
	}
	raw := out.String()
	if strings.Contains(raw, "private-migration-signal") || strings.Contains(raw, "private-comment") || strings.Contains(raw, metricsEndpoint) || strings.Contains(raw, probeURL) || strings.Contains(raw, "private-argument") {
		t.Fatal("the output contained manifest comments or the operator endpoint")
	}
	var document struct {
		APIVersion string
		Kind       string
		Items      []struct {
			Project      json.RawMessage
			Environments []json.RawMessage
			Artifact     json.RawMessage
			Release      json.RawMessage
			Plan         json.RawMessage
			Losses       []json.RawMessage
		}
	}
	if err := json.Unmarshal(out.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if document.APIVersion != "rollops.klarlabs.de/v1" || document.Kind != "MigrationBundle" || len(document.Items) != 1 {
		t.Fatalf("unexpected document: %s", raw)
	}
	if _, err := config.Load(out.Bytes()); err == nil {
		t.Fatal("the legacy loader accepted a MigrationBundle as a RolloutConfig")
	}
	item := document.Items[0]
	if len(item.Environments) != 1 || len(item.Losses) > 0 {
		t.Fatalf("unexpected translation: %s", raw)
	}
	project := new(pb.CreateProjectRequest)
	env := new(pb.CreateEnvironmentRequest)
	artifact := new(pb.RegisterArtifactRequest)
	release := new(pb.CreateReleaseRequest)
	plan := new(pb.CreatePlanRequest)
	for _, err := range []error{
		protojson.Unmarshal(item.Project, project), protojson.Unmarshal(item.Environments[0], env),
		protojson.Unmarshal(item.Artifact, artifact), protojson.Unmarshal(item.Release, release),
		protojson.Unmarshal(item.Plan, plan),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if project.GetName() == "" || env.GetKind() != pb.EnvironmentKind_ENVIRONMENT_KIND_PRODUCTION ||
		len(env.GetTargets()) != 1 || artifact.GetKind() != pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE ||
		release.GetVersion() != "1.0" || release.GetSource().GetRevision() != strings.Repeat("b", 40) ||
		len(release.GetArtifacts()) != 1 || release.GetArtifacts()[0].GetRole() != "app" {
		t.Fatalf("unexpected templates: %s", raw)
	}
	if !plan.GetScheduledFor().AsTime().Equal(at) || !plan.GetAutomaticRollback() {
		t.Fatalf("schedule and automatic rollback did not arrive in the v1 create-plan request: %v", plan)
	}
	if !strings.Contains(string(item.Environments[0]), "checkout-sensitive") {
		t.Fatalf("sensitivity did not arrive in the v1 create-environment request: %s", item.Environments[0])
	}
	if env.GetTargets()[0].GetApprovalRiskThreshold() != 0.4 {
		t.Fatalf("risk threshold did not arrive in the v1 create-environment request: %s", item.Environments[0])
	}
	history := env.GetTargets()[0].GetApprovalRiskHistory()
	if history.GetLookback() != 5 || history.GetWeight() != 0.3 || history.GetMaxFailures() != 2 {
		t.Fatalf("risk history did not arrive in the v1 create-environment request: %v", history)
	}
	checkoutSmoke := env.GetTargets()[0].GetCommandCheck()
	if checkoutSmoke.GetCommand() != "checkout-smoke" || checkoutSmoke.GetExpectExit() != 3 {
		t.Fatalf("unexpected smoke command migration request: %v", checkoutSmoke)
	}
	steps := env.GetTargets()[0].GetCanarySteps()
	if plan.GetStrategy() != pb.Strategy_STRATEGY_CANARY || len(steps) != 2 ||
		steps[0].GetWeight() != 25 || steps[0].GetPause().AsDuration() != 2*time.Minute || steps[1].GetWeight() != 100 {
		t.Fatalf("unexpected canary templates: %s", raw)
	}
	check := env.GetTargets()[0].GetPrometheus()
	if check.GetCount() != 2 || check.GetInterval().AsDuration() != 5*time.Second || check.GetCondition() != "errors < 0.02" ||
		len(check.GetMetrics()) != 1 || check.GetMetrics()[0].GetQuery() != "pause_error_ratio" {
		t.Fatalf("unexpected Prometheus migration request: %v", check)
	}
	probe := env.GetTargets()[0].GetHttpProbe()
	if probe.GetEndpoint() != "checkout-ready" || probe.GetExpectStatus() != 200 || probe.GetTimeout().AsDuration() != 2*time.Second {
		t.Fatalf("unexpected HTTP probe migration request: %v", probe)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != cfg {
		t.Fatalf("input changed: %v", err)
	}

	out.Reset()
	if err := os.WriteFile(path, []byte(cfg+"---\n"+cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := app.Run(t.Context(), args); err == nil || out.Len() != 0 {
		t.Fatal("migration accepted a file containing two documents")
	}
}

func TestMigrationPreviewReportsLossWithoutCopyingValues(t *testing.T) {
	var out bytes.Buffer
	app := &cli.App{Out: &out}
	err := app.Run(t.Context(), []string{"migrate", "config", "../../examples/rolloutset-list.example.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	text := out.String()
	if strings.Count(text, "spec.target.kind") != 2 || strings.Contains(text, "us-west") || strings.Contains(text, "\"targets\"") {
		t.Fatalf("unexpected RolloutSet preview: %s", text)
	}
}

func TestMigrationPreviewPinsReviewedFlagProvider(t *testing.T) {
	oldPin, reviewedPin := strings.Repeat("c", 64), strings.Repeat("d", 64)
	input, err := os.ReadFile("../../examples/kubernetes-rollout.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.ReplaceAll(string(input), "      context: minikube\n", "")
	cfg = strings.Replace(cfg, "    criticality: medium", "    criticality: medium\n    env: prod", 1)
	cfg = strings.Replace(cfg, "registry.k8s.io/pause:3.9", "registry.k8s.io/pause@sha256:"+strings.Repeat("a", 64), 1)
	cfg += "\n  featureFlags: {plugin: /private/old-provider, sha256: " + oldPin + ", flag: checkout, environment: prod, when: promote}\n"
	path := filepath.Join(t.TempDir(), "rollops.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	base := []string{"migrate", "config", path, "--version", "1.0", "--source-repository",
		"https://github.com/example/pause", "--source-revision", strings.Repeat("b", 40)}
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{name: "missing pin", args: []string{"--feature-flag-provider", "checkout-prod"}, want: "must be used together"},
		{name: "missing provider", args: []string{"--feature-flag-sha256", reviewedPin}, want: "must be used together"},
		{name: "invalid pin", args: []string{"--feature-flag-provider", "checkout-prod", "--feature-flag-sha256", "private-invalid-pin"}, want: "64 lowercase hex characters"},
		{name: "replacement pin", args: []string{"--feature-flag-provider", "checkout-prod", "--feature-flag-sha256", reviewedPin}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			app := &cli.App{Out: &out}
			err := app.Run(t.Context(), append(base, tt.args...))
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "private-invalid-pin") || out.Len() != 0 {
					t.Fatalf("migration output = %q, error = %v", &out, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := out.String(); !strings.Contains(got, `"flagProviderRegistration":`) ||
				!strings.Contains(got, `"sha256": "`+reviewedPin+`"`) || !strings.Contains(got, `"plan":`) ||
				strings.Contains(got, oldPin) || strings.Contains(got, "/private/old-provider") {
				t.Fatalf("unexpected migrated registration: %s", got)
			}
		})
	}
}

func TestMigrationPreviewRegistersReferencedManifest(t *testing.T) {
	for _, tc := range []struct {
		name, source, artifact, strategy string
		markerOnly                       bool
	}{
		{name: "local", source: "manifestFrom: {path: deployment.yaml}", strategy: "canary", markerOnly: true},
		{name: "referenced Kustomize", source: "manifestFrom: {kustomize: https://unreachable.invalid/overlay}", artifact: "./deployment.yaml", strategy: "rolling"},
		{name: "flat Kustomize", source: "kustomize: {path: private/overlay}", artifact: "deployment.yaml", strategy: "rolling"},
		{name: "OCI bundle", source: "oci: {ref: registry.invalid/private/manifests:old, render: manifest, file: app.yaml}", artifact: "deployment.yaml", strategy: "rolling"},
		{name: "bucket bundle", source: "bucket: {url: s3://private-source/desired-state, path: overlays/prod}", artifact: "deployment.yaml", strategy: "rolling"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testMigrationPreviewManifest(t, tc.source, tc.artifact, tc.strategy, tc.markerOnly)
		})
	}
}

func TestMigrationPreviewSealsExactInlineManifest(t *testing.T) {
	manifest := `apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: payments}
spec:
  template:
    spec:
      containers:
        - name: app
          image: registry.example.com/app@sha256:` + strings.Repeat("a", 64) + `
        - name: sidecar
          image: registry.example.com/sidecar@sha256:` + strings.Repeat("b", 64) + "\n"
	for _, tc := range []struct {
		name, staged, extraOption string
		wantArtifact              bool
	}{
		{name: "exact", staged: manifest, wantArtifact: true},
		{name: "different sidecar", staged: strings.Replace(manifest, strings.Repeat("b", 64), strings.Repeat("c", 64), 1)},
		{name: "image override", staged: manifest, extraOption: "      image: registry.example.com/app:mutable\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "rollops.yaml")
			cfg := `apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata: {name: payments}
spec:
  target:
    kind: kubernetes
    ref: payments/prod/web
    criticality: medium
    env: prod
    spec:
      namespace: payments
      resource: deployment/web
` + tc.extraOption + "      manifest: |\n        " + strings.ReplaceAll(strings.TrimSuffix(manifest, "\n"), "\n", "\n        ") + "\n  strategy: {type: rolling}\n"
			if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "deployment.yaml"), []byte(tc.staged), 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			app := &cli.App{Out: &out}
			if err := app.Run(t.Context(), []string{"migrate", "config", path, "--manifest-artifact", "deployment.yaml", "--version", "1.0",
				"--source-repository", "https://github.com/example/payments", "--source-revision", strings.Repeat("b", 40)}); err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(out.Bytes(), []byte(`"artifact":`)) != tc.wantArtifact ||
				bytes.Contains(out.Bytes(), []byte(`"plan":`)) != tc.wantArtifact || strings.Contains(out.String(), "registry.example.com/sidecar") {
				t.Fatalf("unexpected inline migration preview: %s", &out)
			}
			if tc.wantArtifact && !strings.Contains(out.String(), digest.Of([]byte(manifest)).String()) {
				t.Fatalf("preview did not seal the original manifest: %s", &out)
			}
		})
	}
}

func testMigrationPreviewManifest(t *testing.T, source, artifact, strategy string, markerOnly bool) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "rollops.yaml")
	verification := "full"
	if markerOnly {
		verification = "shallow"
	}
	strategySpec := "{type: rolling}"
	if strategy == "canary" {
		strategySpec = "{type: canary, steps: [{weight: 25, pause: 1m}]}"
	}
	cfg := []byte(`apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata: {name: payments}
spec:
  target:
    kind: kubernetes
    ref: payments/prod/web
    criticality: medium
    env: prod
    spec:
      namespace: payments
      resource: deployment/web
      ` + source + `
  strategy: ` + strategySpec + `
  verification: ` + verification + "\n")
	manifest := []byte(`# internal-manifest-comment
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: payments}
spec:
  template:
    spec:
      containers:
        - name: pause
          image: registry.k8s.io/pause@sha256:` + strings.Repeat("a", 64) + "\n")
	if err := os.WriteFile(path, cfg, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "deployment.yaml"), manifest, 0600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	app := &cli.App{Out: &out}
	args := []string{"migrate", "config", path, "--version", "1.0", "--source-repository",
		"https://github.com/example/payments", "--source-revision", strings.Repeat("b", 40)}
	if artifact != "" {
		args = append(args, "--manifest-artifact", artifact)
	}
	if err := app.Run(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	var document struct {
		Items []struct {
			Artifact json.RawMessage
			Plan     json.RawMessage
			Losses   []json.RawMessage
			GitOps   struct {
				CatalogMode       string
				CatalogMarkerOnly bool
				DesiredRelease    struct {
					APIVersion string
					Kind       string
					ReleaseID  string
					Strategy   string
				}
			}
		}
	}
	if err := json.Unmarshal(out.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if len(document.Items) != 1 || len(document.Items[0].Losses) != 0 ||
		len(document.Items[0].Plan) == 0 || strings.Contains(out.String(), "internal-manifest-comment") || strings.Contains(out.String(), source) {
		t.Fatalf("unexpected migration preview: %s", &out)
	}
	gitops := document.Items[0].GitOps
	if gitops.CatalogMode != "reconcile" || gitops.CatalogMarkerOnly != markerOnly || gitops.DesiredRelease.APIVersion != config.SchemaVersion ||
		gitops.DesiredRelease.Kind != "DesiredRelease" || gitops.DesiredRelease.ReleaseID != "" || gitops.DesiredRelease.Strategy != strategy {
		t.Fatalf("unexpected GitOps config templates: %+v", gitops)
	}
	reg := new(pb.RegisterArtifactRequest)
	if err := protojson.Unmarshal(document.Items[0].Artifact, reg); err != nil {
		t.Fatal(err)
	}
	if reg.GetKind() != pb.ArtifactKind_ARTIFACT_KIND_MANIFEST_BUNDLE ||
		reg.GetLocator() != "file:deployment.yaml" || reg.GetSize() != int64(len(manifest)) ||
		reg.GetDigest() != digest.Of(manifest).String() {
		t.Fatalf("unexpected artifact request: %v", reg)
	}

	if artifact != "" {
		for _, badArtifact := range []string{"", "../deployment.yaml", "missing.yaml"} {
			out.Reset()
			previewArgs := args[:len(args)-2]
			document.Items = nil
			if badArtifact != "" {
				previewArgs = append(previewArgs, "--manifest-artifact", badArtifact)
			}
			if err := app.Run(t.Context(), previewArgs); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(out.Bytes(), &document); err != nil {
				t.Fatal(err)
			}
			if len(document.Items) != 1 || len(document.Items[0].Losses) != 1 ||
				bytes.Contains(out.Bytes(), []byte(`"artifact":`)) || bytes.Contains(out.Bytes(), []byte(`"plan":`)) {
				t.Fatalf("unexpected migration preview with artifact %q: %s", badArtifact, &out)
			}
		}
	}

}

func TestMigrationPreviewScheduledRepair(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollops.yaml")
	start := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	config := `apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata: {name: payments}
spec:
  target:
    kind: ftp
    ref: payments/prod/files
    criticality: medium
    env: prod
    spec:
      host: files.example.test
      user: deploy
      password: secret:ftp-password
  strategy: {type: rolling}
  verification: shallow
  rollback: {auto: true}
  continueOnFailure: true
  schedule: "` + start.Format(time.RFC3339) + `"
`
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "payload"), []byte("reviewed payload"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	app := &cli.App{Out: &out}
	err := app.Run(t.Context(), []string{"migrate", "config", path, "--version", "1.0", "--source-repository",
		"https://github.com/example/payments", "--source-revision", strings.Repeat("b", 40), "--file-artifact", "payload", "--automatic-rollback", "true"})
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Items []struct {
			Plan   json.RawMessage
			Losses []json.RawMessage
			GitOps struct {
				CatalogMode                 string
				CatalogMarkerOnly           bool
				RequiresScheduledDeployment bool
				DesiredRelease              struct {
					ContinueOnFailure bool
					AutomaticRollback bool
				}
			}
		}
	}
	if err := json.Unmarshal(out.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if len(document.Items) != 1 || len(document.Items[0].Losses) != 0 {
		t.Fatalf("unexpected migration preview: %s", &out)
	}
	item := document.Items[0]
	req := new(pb.CreatePlanRequest)
	if err := protojson.Unmarshal(item.Plan, req); err != nil {
		t.Fatal(err)
	}
	if !req.GetScheduledFor().AsTime().Equal(start) || !req.GetAutomaticRollback() || item.GitOps.CatalogMode != "reconcile" ||
		!item.GitOps.DesiredRelease.AutomaticRollback || !item.GitOps.DesiredRelease.ContinueOnFailure || !item.GitOps.CatalogMarkerOnly || !item.GitOps.RequiresScheduledDeployment {
		t.Fatalf("schedule or watch handoff missing from preview: %s", &out)
	}
}

func TestMigrationStateInventory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollops.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	now := time.Now().UTC()
	if err := db.SaveRollout(t.Context(), rollout.Rollout{ID: "ro-awaiting", TargetRef: "acme/prod/api",
		Phase: rollout.PhaseAwaitingApproval, Strategy: rollout.StrategyRolling, CreatedAt: now, UpdatedAt: now,
		Note: "private-failure-note"}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	app := &cli.App{Out: &out}
	if err := app.Run(t.Context(), []string{"migrate", "state", path, "--output", "json"}); err != nil {
		t.Fatal(err)
	}
	var report sqlite.V1CutoverInventory
	if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.ExecutionReady || len(report.ActiveRollouts) != 1 ||
		report.ActiveRollouts[0].ID != "ro-awaiting" || strings.Contains(out.String(), "private-failure-note") {
		t.Fatalf("state inventory = %s, error = %v", out.String(), err)
	}
}
