// Package migrate previews the translation of legacy RolloutConfigs into the
// release catalog. It runs offline and reports behavior it cannot preserve.
package migrate

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/name"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/provenance"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/engine"
)

// Options supplies release facts the legacy config may lack. A revision must
// identify the source that built the image, which can differ from config Git.
type Options struct {
	Version          string
	SourceRepository string
	SourceRevision   string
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
	Project      project.Project
	Environments []environment.Environment
	Artifact     *artifact.Artifact
	Release      *release.Release
	Losses       []Loss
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
	if len(cfg.Spec.Environments) > 0 {
		add("spec.environments", "promotion stages become environment names; promotion order, overrides and automation require explicit configuration")
	} else if t.Env != deploy.EnvironmentStage(out.Environments[0]) {
		add("spec.target.env", "set a valid target environment that retains the same RBAC scope in the typed planner")
	}

	binding, image, targetLosses := targetBinding(t)
	out.Losses = append(out.Losses, targetLosses...)
	if cfg.Spec.Strategy.Type != "rolling" {
		reason := "the typed compatibility planner supports the rolling strategy"
		if honest := cfg.HonestStrategy(); honest != "" {
			reason += "; legacy behavior is " + honest
		}
		add("spec.strategy.type", reason)
	}
	if len(cfg.Spec.Strategy.Steps) > 0 {
		add("spec.strategy.steps", "progressive steps require a compatible typed deployment strategy")
	}
	out.Losses = append(out.Losses, specLosses(cfg.Spec)...)

	source := provenance.SourceRevision{
		Provider: provenance.ProviderGit, Repository: opts.SourceRepository, Revision: opts.SourceRevision,
	}
	if !credentialFreeRepository(source.Repository) || source.Validate() != nil {
		add("release.source", "supply the credential-free HTTPS source repository and full Git commit that built the image")
	}
	if !versionPattern.MatchString(version) {
		add("release.version", "supply a release version using --version or metadata.labels.rollops.version")
	}
	if len(out.Losses) == 0 {
		binding.Name = cfg.Metadata.Name
		out.Environments[0].Targets = []environment.TargetBinding{binding}
		out.Artifact = &image
		out.Release = &release.Release{
			Version: version, Source: source, Artifacts: []release.Artifact{{Role: "app"}},
		}
	}
	return out, nil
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
