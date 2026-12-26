package deploy

import (
	"context"
	"fmt"
	"path"
	"strings"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/pluginhost"
	"go.klarlabs.de/rollops/internal/rollout"
)

func (s DeploymentService) releaseConfig(ctx context.Context, env environment.Environment, rel release.Release, strategy deployment.Strategy) (*config.Config, artifact.Artifact, error) {
	if env.ProjectID != rel.ProjectID {
		return nil, artifact.Artifact{}, ErrCrossProject
	}
	if len(env.Targets) != 1 || len(rel.Artifacts) != 1 {
		return nil, artifact.Artifact{}, ErrUnsupportedPlan
	}
	binding := env.Targets[0]
	ref, ok := bindingRef(binding)
	if !ok {
		return nil, artifact.Artifact{}, ErrUnsupportedPlan
	}
	criticality := "medium"
	if setting, ok := binding.Config["criticality"]; ok {
		v, err := setting.Resolve(nil)
		if err != nil {
			return nil, artifact.Artifact{}, ErrUnsupportedPlan
		}
		switch v {
		case "":
		case "low", "medium", "high", "critical":
			criticality = v
		default:
			return nil, artifact.Artifact{}, ErrUnsupportedPlan
		}
	}
	appID, ok := rel.ArtifactFor("app")
	if !ok {
		return nil, artifact.Artifact{}, ErrUnsupportedPlan
	}
	a, err := s.repos.Artifacts().Get(ctx, appID)
	if err != nil {
		return nil, artifact.Artifact{}, err
	}
	if a.ProjectID != env.ProjectID || a.Validate() != nil {
		return nil, artifact.Artifact{}, ErrUnsupportedPlan
	}
	cfg := &config.Config{
		APIVersion: config.SchemaVersion, Kind: config.Kind,
		Metadata: config.Metadata{Name: binding.Name, Labels: map[string]string{engine.LabelVersion: rel.Version}},
		Spec: config.Spec{
			Target:   config.Target{Kind: binding.Driver, Ref: ref, Env: EnvironmentStage(env), Criticality: criticality},
			Strategy: config.Strategy{Type: string(strategy)},
			Risk:     config.Risk{Threshold: binding.ApprovalRiskThreshold, History: binding.ApprovalRiskHistory},
		},
	}
	gatewayTraffic := binding.GatewayTraffic != (deployment.GatewayTraffic{})
	switch strategy {
	case deployment.StrategyRolling, deployment.StrategyDirect:
	case deployment.StrategyBlueGreen:
		if !gatewayTraffic {
			return nil, artifact.Artifact{}, fmt.Errorf("%w: blue-green requires a reviewed Gateway route", ErrUnsupportedPlan)
		}
		cfg.Spec.Strategy.Type = string(rollout.StrategyBlueGreen)
	case deployment.StrategyCanary:
		if err := deployment.ValidateCanarySteps(binding.CanarySteps); err != nil {
			return nil, artifact.Artifact{}, fmt.Errorf("%w: %w", ErrUnsupportedPlan, err)
		}
		for _, step := range binding.CanarySteps {
			cfg.Spec.Strategy.Steps = append(cfg.Spec.Strategy.Steps, config.StrategyStep{Weight: step.Weight, Pause: step.Pause.String()})
		}
		cfg.Spec.Strategy.InconclusiveTimeout = binding.CanaryInconclusiveTimeout
	default:
		return nil, artifact.Artifact{}, ErrUnsupportedPlan
	}
	if flag := binding.FeatureFlag; flag != (deployment.FeatureFlag{}) &&
		flag.At != deployment.FlagAtPromote && strategy != deployment.StrategyCanary {
		return nil, artifact.Artifact{}, fmt.Errorf("%w: step-based feature flags require a canary", ErrUnsupportedPlan)
	}
	if gatewayTraffic && (a.Kind != artifact.KindOCIImage || strategy != deployment.StrategyCanary && strategy != deployment.StrategyBlueGreen) {
		return nil, artifact.Artifact{}, fmt.Errorf("%w: Gateway traffic requires an inline Kubernetes image canary or blue-green deployment", ErrUnsupportedPlan)
	}
	switch binding.Driver {
	case "kubernetes":
		if a.Kind == artifact.KindManifestBundle || a.Kind == artifact.KindHelmChart {
			err = manifestConfig(cfg, binding, a.Kind)
		} else {
			err = imageConfig(cfg, binding, a)
		}
		if err == nil {
			_, err = kubernetesPruneSetting(binding)
		}
		if err == nil {
			err = bindKubernetesCluster(cfg, binding)
		}
	case "ssh", "ftp":
		err = fileConfig(cfg, binding, a)
	case "plugin":
		err = pluginConfig(cfg, binding, a)
	default:
		err = ErrUnsupportedPlan
	}
	if err != nil {
		return nil, artifact.Artifact{}, err
	}
	return cfg, a, nil
}

func bindKubernetesCluster(cfg *config.Config, binding environment.TargetBinding) error {
	ref, specified := binding.Config["cluster"]
	if !specified {
		return nil
	}
	alias, err := ref.Resolve(nil)
	if err != nil || alias == "" {
		return ErrUnsupportedPlan
	}
	spec := cfg.Spec.Target.Spec
	namespace, _ := spec["namespace"].(string)
	_, uid, err := config.ResolveCluster(alias, namespace)
	if err != nil {
		return fmt.Errorf("%w: configure %s: %w", ErrUnsupportedPlan, config.ClusterRegistryEnv, err)
	}
	spec["cluster"], spec["clusterNamespaceUID"] = alias, uid
	return nil
}

func fileConfig(cfg *config.Config, binding environment.TargetBinding, a artifact.Artifact) error {
	if a.Kind != artifact.KindFile {
		return ErrUnsupportedPlan
	}
	spec, err := FileTargetSpec(binding)
	if err != nil {
		return err
	}
	cfg.Spec.Target.Spec = spec
	return nil
}

// FileTargetSpec validates a v1 SSH or FTP binding and materializes its driver
// options. Credentials remain references until the engine binds the target.
func FileTargetSpec(binding environment.TargetBinding) (map[string]any, error) {
	authKey := "password"
	if binding.Driver == "ssh" {
		authKey = "privateKeyPath"
	}
	spec := make(map[string]any, len(binding.Config))
	for key, ref := range binding.Config {
		switch {
		case key == "ref" || key == "criticality":
			continue
		case key == authKey:
			if !ref.IsSecret() || ref.Validate() != nil {
				return nil, fmt.Errorf("%w: %s requires a secret reference", ErrUnsupportedPlan, key)
			}
			spec[key] = "secret:" + ref.SecretName()
			continue
		case key == "host", key == "port", key == "user", key == "deployPath", key == "stampPath":
		case binding.Driver == "ssh" && (key == "hostKey" || key == "healthCmd"):
		default:
			return nil, ErrUnsupportedPlan
		}
		v, err := ref.Resolve(nil)
		if err != nil || strings.HasPrefix(v, "secret:") {
			return nil, ErrUnsupportedPlan
		}
		spec[key] = v
	}
	if host, _ := spec["host"].(string); strings.TrimSpace(host) == "" {
		return nil, fmt.Errorf("%w: file target requires a host", ErrUnsupportedPlan)
	}
	if _, ok := spec[authKey]; !ok {
		return nil, fmt.Errorf("%w: file target requires a %s secret reference", ErrUnsupportedPlan, authKey)
	}
	payloadPath, _ := spec["deployPath"].(string)
	if binding.Driver == "ssh" {
		if key, _ := spec["hostKey"].(string); strings.TrimSpace(key) == "" {
			return nil, fmt.Errorf("%w: SSH file target requires a pinned host key", ErrUnsupportedPlan)
		}
		if payloadPath == "" {
			payloadPath = "/srv/rollops/payload"
		}
	} else if payloadPath == "" {
		payloadPath = "payload"
	}
	stampPath, _ := spec["stampPath"].(string)
	if stampPath != "" && path.Clean(stampPath) == path.Clean(payloadPath) {
		return nil, fmt.Errorf("%w: deployPath and stampPath must differ", ErrUnsupportedPlan)
	}
	return spec, nil
}

func pluginConfig(cfg *config.Config, binding environment.TargetBinding, a artifact.Artifact) error {
	if a.Kind != artifact.KindFile {
		return ErrUnsupportedPlan
	}
	spec, err := PluginTargetSpec(binding)
	if err != nil {
		return err
	}
	cfg.Spec.Target.Spec = spec
	return nil
}

// PluginTargetSpec validates a pinned, operator-installed file target.
func PluginTargetSpec(binding environment.TargetBinding) (map[string]any, error) {
	for key := range binding.Config {
		switch key {
		case "ref", "criticality", "binary", "sha256":
		default:
			return nil, ErrUnsupportedPlan
		}
	}
	binary, err := binding.Config["binary"].Resolve(nil)
	if err != nil || !pluginhost.ValidInstalledName(binary) {
		return nil, fmt.Errorf("%w: plugin binary must be an installed plugin name", ErrUnsupportedPlan)
	}
	pin, err := binding.Config["sha256"].Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("%w: plugin requires a SHA-256 pin", ErrUnsupportedPlan)
	}
	if _, err := digest.Parse("sha256:" + pin); err != nil {
		return nil, fmt.Errorf("%w: plugin requires a SHA-256 pin", ErrUnsupportedPlan)
	}
	return map[string]any{"installedBinary": binary, "sha256": pin}, nil
}

// bindingRef resolves a binding's literal target reference. A secret or empty
// reference cannot name a target for authorization.
func bindingRef(binding environment.TargetBinding) (string, bool) {
	ref, err := binding.Config["ref"].Resolve(nil)
	if err != nil || strings.TrimSpace(ref) == "" || strings.HasPrefix(ref, "secret:") {
		return "", false
	}
	return ref, true
}
