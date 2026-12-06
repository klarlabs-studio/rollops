// Package migrate previews the translation of legacy RolloutConfigs into the
// release catalog. It runs offline and reports behavior it cannot preserve.
package migrate

import (
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/condition"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/name"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/provenance"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/progressive"
)

// Options supplies release facts the legacy config may lack. A revision must
// identify the source that built the image, which can differ from config Git.
type Options struct {
	MetricPluginProvider string        // explicitly selected metrics registry alias
	FeatureFlagProvider  string        // explicitly selected reviewed provider registration
	FeatureFlagSHA256    digest.Digest // checksum of the reviewed provider executable
	AutomaticRollback    bool
	Version              string
	SourceRepository     string
	SourceRevision       string
	ConfigRoot           string              // resolves local artifact paths beside the configuration file
	FileArtifactPath     string              // explicitly supplied release payload for a file target
	HelmArtifactPath     string              // explicitly supplied package with the effective chart values
	ManifestArtifactPath string              // explicitly supplied render of an external manifest source
	PrometheusEndpoint   string              // operator-configured endpoint for catalog verification
	HTTPProbeEndpoints   map[string]string   // operator-configured, validated HTTP probe URLs
	TCPProbeEndpoints    map[string]string   // operator-configured TCP service addresses
	SmokeCommands        map[string][]string // operator-configured, validated smoke commands
	DatabaseCommands     config.DatabaseCommands
	RiskConditions       map[string]string // operator-configured, validated CEL approval rules
	Clusters             []config.Cluster
}

// Loss identifies an unrepresented field or a missing prerequisite. Reasons
// describe how to resolve the gap without printing values from legacy inputs.
type Loss struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

// Bundle is a set of catalog definitions. A release refers to the bundled
// artifact by role until catalog registration assigns it an ID.
type Bundle struct {
	Project                 project.Project
	Environments            []environment.Environment
	Artifact                *artifact.Artifact
	Release                 *release.Release
	Strategy                deployment.Strategy
	AutomaticRollback       bool
	ScheduledFor            time.Time
	GitOpsMode              config.CatalogMode
	GitOpsMarkerOnly        bool
	FlagProvider            *FlagProviderRequirement
	MetricProvider          *MetricProviderRequirement
	GitOpsDependsOn         []string
	GitOpsContinueOnFailure bool
	GitOpsImagePolicy       *config.DesiredReleaseImagePolicy
	Losses                  []Loss
}

var versionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

// TranslateRolloutConfig projects the legacy config onto the catalog. It
// withholds the binding, artifact and release if any behavior needs review.
func TranslateRolloutConfig(cfg config.Config, opts Options) (Bundle, error) {
	if cfg.APIVersion != config.SchemaVersion || cfg.Kind != config.Kind {
		return Bundle{}, fmt.Errorf("migrate: expected a v1 RolloutConfig")
	}
	if name.Validate("project", cfg.Metadata.Name) != nil {
		return Bundle{}, fmt.Errorf("migrate: metadata.name must be a valid project name")
	}

	out := Bundle{Project: project.Project{Name: cfg.Metadata.Name}, Losses: []Loss{}}
	add := func(field, reason string) {
		out.Losses = append(out.Losses, Loss{Field: field, Reason: reason})
	}
	version := cfg.Metadata.Labels[engine.LabelVersion]
	if opts.Version != "" {
		if version != "" && opts.Version != version {
			add("metadata.labels.rollops.version", "the supplied version differs from the version used by legacy policy")
		}
		version = opts.Version
	}
	labelCount := len(cfg.Metadata.Labels)
	if _, hasVersion := cfg.Metadata.Labels[engine.LabelVersion]; hasVersion {
		labelCount--
	}
	if labelCount > 0 {
		add("metadata.labels", "review legacy labels and re-express any policy inputs as typed catalog metadata")
	}

	var err error
	out.Environments, err = environments(cfg.Spec)
	if err != nil {
		return Bundle{}, err
	}
	t := cfg.Spec.Target
	cluster := registeredCluster(t, opts.Clusters)
	if cluster != "" {
		t.Spec = maps.Clone(t.Spec)
		delete(t.Spec, "context")
		delete(t.Spec, "kubeconfig")
	}
	stages := cfg.Spec.Environments
	if len(stages) > 1 || (len(stages) == 1 && (stages[0].Name != t.Env || stages[0].Promote || stages[0].Strategy != nil)) {
		add("spec.environments", "review explicit v1 environment bindings and configure the intended promotion order and strategy overrides")
	} else if t.Env != deploy.EnvironmentStage(out.Environments[0]) {
		add("spec.target.env", "set a valid target environment that retains the same RBAC scope in the typed planner")
	}

	var binding environment.TargetBinding
	var releaseArtifact artifact.Artifact
	var targetLosses []Loss
	_, referenced := t.Spec["manifestFrom"]
	kustomize := kustomizeSource(t)
	remoteBundle := remoteBundleSource(t)
	chart, chartSource := helmSource(t)
	inline := inlineManifest(t)
	switch {
	case t.Kind == "plugin":
		binding, releaseArtifact, targetLosses = pluginBinding(t, opts)
	case t.Kind == "ssh" || t.Kind == "ftp":
		binding, releaseArtifact, targetLosses = fileBinding(t, opts)
	case remoteBundle != "" && opts.ConfigRoot != "":
		binding, releaseArtifact, targetLosses = remoteBundleBinding(t, opts, remoteBundle)
	case kustomize != "" && opts.ConfigRoot != "":
		binding, releaseArtifact, targetLosses = kustomizeBinding(t, opts, kustomize)
	case chartSource != "" && opts.ConfigRoot != "":
		binding, releaseArtifact, targetLosses = helmArchiveBinding(t, opts, chart, chartSource)
	case t.Kind == "kubernetes" && referenced && opts.ConfigRoot != "":
		binding, releaseArtifact, targetLosses = manifestBinding(t, opts.ConfigRoot)
	case inline != "" && opts.ConfigRoot != "" && opts.ManifestArtifactPath != "":
		binding, releaseArtifact, targetLosses = inlineManifestBinding(t, opts, inline)
	default:
		binding, releaseArtifact, targetLosses = targetBinding(t)
	}
	out.Losses = append(out.Losses, targetLosses...)
	if cluster != "" && binding.Config != nil {
		binding.Config["cluster"] = value.Literal(cluster)
	}
	strategy, steps, strategyLosses := targetStrategy(cfg)
	if FileArtifactTarget(t.Kind) && strategy == deployment.StrategyCanary {
		add("spec.strategy.type", "review a rolling strategy for this file deployment")
	}
	binding.CanarySteps = steps
	out.Losses = append(out.Losses, strategyLosses...)
	binding.Prometheus = translatePrometheusCheck(cfg.Spec.Analysis, opts.PrometheusEndpoint)
	metricCheck, metricProvider := translateMetricPluginCheck(cfg.Spec.Analysis, opts.MetricPluginProvider, t.Ref)
	binding.MetricPlugin = metricCheck
	binding.HTTPProbe = translateHTTPProbe(cfg.Spec.Rollback.HealthCheck, opts.HTTPProbeEndpoints)
	binding.TCPProbe = translateTCPProbe(cfg.Spec.Rollback.HealthCheck, opts.TCPProbeEndpoints)
	binding.CommandCheck = translateSmokeCommand(cfg.Spec.Rollback.SmokeTest, opts.SmokeCommands)
	remaining := cfg.Spec
	database, databaseTranslated := translateDatabase(cfg.Spec, opts.DatabaseCommands)
	if databaseTranslated {
		remaining.Database = nil
		remaining.Rollback.Database = nil
	}
	if route := remaining.TrafficRouting; route != nil && binding.Driver == "kubernetes" &&
		releaseArtifact.Kind == artifact.KindOCIImage && (strategy == deployment.StrategyCanary || strategy == deployment.StrategyBlueGreen) {
		namespace, _ := binding.Config["namespace"].Resolve(nil)
		if traffic := translateGateway(route, namespace, cfg.Spec.Target, cluster); traffic != (deployment.GatewayTraffic{}) {
			binding.GatewayTraffic = traffic
			remaining.TrafficRouting = nil
		}
	}
	flag, flagProvider := translateFeatureFlag(remaining.FeatureFlags, opts.FeatureFlagProvider, opts.FeatureFlagSHA256, t.Ref, strategy)
	if flagProvider != nil {
		binding.FeatureFlag = flag
		remaining.FeatureFlags = nil
	}
	rule := translateRiskCondition(remaining.Risk.Sensitive, opts.RiskConditions)
	if risk := remaining.Risk; risk.Threshold >= 0 && risk.Threshold <= 1 &&
		(risk.Sensitive == "" || rule != "") && risk.History.Validate() == nil {
		binding.ApprovalRiskThreshold = risk.Threshold
		binding.ApprovalRiskHistory = risk.History
		binding.ApprovalRiskCondition = rule
		remaining.Risk = config.Risk{}
	}
	if binding.HTTPProbe != nil || binding.TCPProbe != nil {
		remaining.Rollback.HealthCheck = nil
	}
	if binding.CommandCheck != nil {
		remaining.Rollback.SmokeTest = nil
	}
	if cfg.Spec.Rollback.SmokeTest == nil {
		if cmd := translateHealthCommand(cfg.Spec.Rollback.HealthCheck, opts.SmokeCommands); cmd != nil {
			binding.CommandCheck = cmd
			remaining.Rollback.HealthCheck = nil
		}
	}
	// The catalog watch can begin repairing after a reviewed schedule is promoted.
	markerOnly := remaining.Verification == "shallow"
	watchRepairs := remaining.Verification == "full" || markerOnly
	driftRepair := watchRepairs && strategy != ""
	if driftRepair {
		remaining.Verification = ""
	}
	automaticRollback := opts.AutomaticRollback && remaining.Rollback.Auto
	if automaticRollback {
		remaining.Rollback.Auto = false
	}
	if err := config.ValidateDependencies(t.Ref, remaining.DependsOn); err != nil {
		add("spec.dependsOn", "provide valid dependency target references different from the watch target")
	} else {
		out.GitOpsDependsOn = slices.Clone(remaining.DependsOn)
	}
	if driftRepair && strategy != "" && strings.TrimSpace(cfg.Spec.Schedule) == "" {
		out.GitOpsImagePolicy = translateImagePolicy(remaining.ImagePolicy, releaseArtifact, version)
		if out.GitOpsImagePolicy != nil {
			remaining.ImagePolicy = nil
		}
	}
	out.Losses = append(out.Losses, specLosses(remaining, binding.Prometheus != nil || binding.MetricPlugin != nil, watchRepairs)...)

	if raw := strings.TrimSpace(cfg.Spec.Schedule); raw != "" {
		at, err := time.Parse(time.RFC3339, raw)
		if err != nil || !at.After(time.Now()) {
			add("spec.schedule", "choose a future RFC3339 start time before requesting a reviewed schedule")
		} else {
			out.ScheduledFor = at.UTC()
		}
	}

	source := provenance.SourceRevision{
		Provider: provenance.ProviderGit, Repository: opts.SourceRepository, Revision: opts.SourceRevision,
	}
	if !credentialFreeRepository(source.Repository) || source.Validate() != nil {
		add("release.source", "supply the credential-free HTTPS source repository and full Git commit that produced the artifact")
	}
	if !versionPattern.MatchString(version) {
		add("release.version", "supply a release version using --version or metadata.labels.rollops.version")
	}
	if len(out.Losses) == 0 {
		binding.Name = cfg.Metadata.Name
		out.Environments[0].Targets = []environment.TargetBinding{binding}
		out.Artifact = &releaseArtifact
		out.FlagProvider = flagProvider
		out.MetricProvider = metricProvider
		out.Strategy = strategy
		out.AutomaticRollback = automaticRollback
		out.GitOpsContinueOnFailure = cfg.Spec.ContinueOnFailure
		if driftRepair {
			out.GitOpsMode = config.CatalogReconcile
			out.GitOpsMarkerOnly = markerOnly
		} else if !watchRepairs {
			// The v0 default and explicit detect mode both alerted without repairing.
			out.GitOpsMode = config.CatalogAlert
		}
		out.Release = &release.Release{
			Version: version, Source: source, Artifacts: []release.Artifact{{Role: "app"}}, Database: database,
		}
	}
	return out, nil
}

func targetStrategy(cfg config.Config) (deployment.Strategy, []deployment.CanaryStep, []Loss) {
	s := cfg.Spec.Strategy
	switch s.Type {
	case "canary":
		for _, step := range s.Steps {
			if _, err := time.ParseDuration(step.Pause); err != nil && step.Pause != "" {
				return "", nil, []Loss{{Field: "spec.strategy.steps", Reason: "use valid pause durations for the typed canary bake"}}
			}
		}
		resolved := progressive.PlanFor(s)
		steps := make([]deployment.CanaryStep, 0, len(resolved.Steps))
		for _, step := range resolved.Steps {
			steps = append(steps, deployment.CanaryStep{Weight: step.Weight, Pause: step.Pause})
		}
		if err := deployment.ValidateCanarySteps(steps); err != nil {
			return "", nil, []Loss{{Field: "spec.strategy.steps", Reason: "use strictly increasing weights up to 100 and non-negative pauses"}}
		}
		return deployment.StrategyCanary, steps, nil
	case "rolling":
		if len(s.Steps) == 0 {
			return deployment.StrategyRolling, nil, nil
		}
		return "", nil, []Loss{{Field: "spec.strategy.steps", Reason: "remove or explicitly translate steps from a rolling strategy"}}
	case "blue-green":
		if len(s.Steps) != 0 {
			return "", nil, []Loss{{Field: "spec.strategy.steps", Reason: "remove or explicitly translate steps from a single cutover"}}
		}
		if cfg.Spec.TrafficRouting != nil {
			return deployment.StrategyBlueGreen, nil, nil
		}
		return deployment.StrategyDirect, nil, nil
	default:
		reason := "the typed planner supports direct cutovers, rolling, health-gated canaries and reviewed Gateway blue-green cutovers"
		if honest := cfg.HonestStrategy(); honest != "" {
			reason += "; existing behavior is " + honest
		}
		return "", nil, []Loss{{Field: "spec.strategy.type", Reason: reason}}
	}
}

func environments(spec config.Spec) ([]environment.Environment, error) {
	stages := spec.Environments
	if len(stages) == 0 {
		stage := spec.Target.Env
		if name.Validate("environment", stage) != nil {
			stage = "default"
		}
		stages = []config.Environment{{Name: stage}}
	}
	out := make([]environment.Environment, 0, len(stages))
	seen := make(map[string]bool, len(stages))
	for i, s := range stages {
		if name.Validate("environment", s.Name) != nil || seen[s.Name] {
			return nil, fmt.Errorf("migrate: spec.environments[%d].name must be a unique environment name", i)
		}
		seen[s.Name] = true
		out = append(out, environment.Environment{Name: s.Name, Kind: kindOf(s.Name)})
	}
	return out, nil
}

func kindOf(stage string) environment.Kind {
	switch stage {
	case "dev", "development":
		return environment.KindDevelopment
	case "preview":
		return environment.KindPreview
	case "staging":
		return environment.KindStaging
	case "prod", "production":
		return environment.KindProduction
	default:
		return environment.KindCustom
	}
}

func credentialFreeRepository(repo string) bool {
	u, err := url.Parse(repo)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.Path != "" && u.Path != "/" && u.Opaque == "" && u.RawQuery == "" && !u.ForceQuery &&
		u.Fragment == "" && !strings.ContainsAny(repo, "?#")
}

// Matching the exact expression prevents a similar-looking rule from changing
// the approval condition. Signals computed differently in v1 need review.
func translateRiskCondition(expr string, rules map[string]string) string {
	if len(rules) == 0 || !condition.PortableRiskExpression(expr) {
		return ""
	}
	var match string
	for key, candidate := range rules {
		if candidate != expr || name.Validate("risk condition", key) != nil {
			continue
		}
		if match != "" {
			return ""
		}
		match = key
	}
	return match
}
