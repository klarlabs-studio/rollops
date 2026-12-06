package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gopkg.in/yaml.v3"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/migrate"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/store/sqlite"
)

const migrationUsage = "migrate config <file> [--version <version>] [--source-repository <https-url>] [--source-revision <commit>] [--file-artifact <relative-path>] [--manifest-artifact <relative-path>] [--helm-artifact <relative-path>] [--automatic-rollback true|false] [--feature-flag-provider <name> --feature-flag-sha256 <hex>] [--metric-plugin-provider <name>]"

const migrationStateUsage = "migrate state <database>"

func (a *App) migrate(ctx context.Context, raw []string) error {
	if len(raw) > 0 && (raw[len(raw)-1] == "--help" || raw[len(raw)-1] == "-h") {
		if raw[0] == "state" {
			_, err := fmt.Fprintln(a.Out, "rollops "+migrationStateUsage)
			return err
		}
		_, err := fmt.Fprintln(a.Out, "rollops "+migrationUsage+"\nrollops "+migrationStateUsage)
		return err
	}
	var err error
	if len(raw) > 0 && raw[0] == "state" {
		err = a.migrationState(ctx, raw)
	} else {
		err = a.migrationPreview(raw)
	}
	if err != nil {
		problem := publicError(err)
		problem.machine = requestsJSON(raw)
		return problem
	}
	return nil
}

func (a *App) migrationState(ctx context.Context, raw []string) error {
	args, err := parseCommandArgs(raw)
	if err != nil {
		return err
	}
	if err := args.check(2, migrationStateUsage); err != nil {
		return err
	}
	report, err := sqlite.InspectV1Cutover(ctx, args.position[1])
	if err != nil {
		return &commandError{Code: "STATE_INSPECTION_FAILED", Message: "could not read original rollout state from the supplied SQLite database"}
	}
	enc := json.NewEncoder(a.Out)
	enc.SetIndent("", "  ")
	return enc.Encode(report)
}

func (a *App) migrationPreview(raw []string) error {
	args, err := parseCommandArgs(raw)
	if err != nil {
		return err
	}
	if err := args.check(2, migrationUsage, "--version", "--source-repository", "--source-revision", "--file-artifact", "--manifest-artifact", "--helm-artifact", "--automatic-rollback", "--feature-flag-provider", "--feature-flag-sha256", "--metric-plugin-provider"); err != nil {
		return err
	}
	if args.position[0] != "config" {
		return invalid("usage: rollops " + migrationUsage)
	}
	automatic := args.flags["--automatic-rollback"]
	if automatic != "" && automatic != "true" && automatic != "false" {
		return invalid("--automatic-rollback must be true or false")
	}
	docs, err := migrationInput(args.position[1])
	if err != nil {
		return err
	}
	file := args.flags["--file-artifact"]
	if file != "" && (len(docs) != 1 || !migrate.FileArtifactTarget(docs[0].Config.Spec.Target.Kind)) {
		return invalid("--file-artifact requires one SSH, FTP or file-artifact plugin rollout")
	}
	manifest := args.flags["--manifest-artifact"]
	if manifest != "" && (len(docs) != 1 || !migrate.UsesManifestSnapshot(docs[0].Config.Spec.Target)) {
		return invalid("--manifest-artifact requires one Kubernetes rollout with an inline, Kustomize, OCI bundle or bucket manifest source")
	}
	helm := args.flags["--helm-artifact"]
	if helm != "" && (len(docs) != 1 || !migrate.UsesHelm(docs[0].Config.Spec.Target)) {
		return invalid("--helm-artifact requires one Kubernetes rollout with a Helm source")
	}
	flagProvider, hasFlagProvider := args.flags["--feature-flag-provider"]
	flagSHA256, hasFlagSHA256 := args.flags["--feature-flag-sha256"]
	if hasFlagProvider != hasFlagSHA256 {
		return invalid("--feature-flag-provider and --feature-flag-sha256 must be used together")
	}
	var flagPin digest.Digest
	if hasFlagProvider {
		if len(docs) != 1 || docs[0].Config.Spec.FeatureFlags == nil {
			return invalid("--feature-flag-provider requires one rollout with a feature flag")
		}
		flagPin, err = digest.Parse("sha256:" + flagSHA256)
		if err != nil {
			return invalid("--feature-flag-sha256 must have 64 lowercase hex characters")
		}
	}
	metricProvider := args.flags["--metric-plugin-provider"]
	if _, selected := args.flags["--metric-plugin-provider"]; selected {
		if len(docs) != 1 || docs[0].Config.Spec.Analysis == nil || docs[0].Config.Spec.Analysis.Plugin == "" {
			return invalid("--metric-plugin-provider requires one rollout with a metrics plugin")
		}
	}
	probeEndpoints, _ := config.HTTPProbeEndpoints(os.Getenv(config.HTTPProbeEnv))
	tcpEndpoints, _ := config.TCPProbeEndpoints(os.Getenv(config.TCPProbeEnv))
	smokeCommands, _ := config.SmokeCommands(os.Getenv(config.SmokeCommandsEnv))
	riskConditions, _ := config.RiskConditions(os.Getenv(config.RiskConditionsEnv))
	databaseCommands, _ := config.ParseDatabaseCommands(os.Getenv(config.DatabaseCommandsEnv))
	clusters, _ := config.LoadClustersFile(os.Getenv(config.ClusterRegistryEnv))
	opts := migrate.Options{
		Clusters: clusters, AutomaticRollback: automatic == "true",
		MetricPluginProvider: metricProvider, FeatureFlagProvider: flagProvider, FeatureFlagSHA256: flagPin,
		Version: args.flags["--version"], SourceRepository: args.flags["--source-repository"],
		SourceRevision: args.flags["--source-revision"], ConfigRoot: filepath.Dir(args.position[1]),
		FileArtifactPath: file, ManifestArtifactPath: manifest, HelmArtifactPath: helm,
		PrometheusEndpoint: os.Getenv(config.PrometheusEndpointEnv), HTTPProbeEndpoints: probeEndpoints, TCPProbeEndpoints: tcpEndpoints, SmokeCommands: smokeCommands,
		RiskConditions: riskConditions, DatabaseCommands: databaseCommands,
	}
	document := struct {
		APIVersion string          `json:"apiVersion"`
		Kind       string          `json:"kind"`
		Items      []migrationItem `json:"items"`
	}{APIVersion: "rollops.klarlabs.de/v1", Kind: "MigrationBundle"}
	document.Items = make([]migrationItem, 0, len(docs))
	projectNames := make(map[string]bool, len(docs))
	for i, doc := range docs {
		bundle, err := migrate.TranslateRolloutConfig(*doc.Config, opts)
		if err != nil {
			return invalid(fmt.Sprintf("member %d: %s", i+1, err))
		}
		if projectNames[bundle.Project.Name] {
			return invalid(fmt.Sprintf("member %d: metadata.name must be unique within the input", i+1))
		}
		projectNames[bundle.Project.Name] = true
		item, err := migrationRequests(bundle)
		if err != nil {
			return err
		}
		document.Items = append(document.Items, item)
	}
	enc := json.NewEncoder(a.Out)
	enc.SetIndent("", "  ")
	return enc.Encode(document)
}

func migrationInput(path string) ([]config.NamedConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, invalid("could not read the v1 configuration file")
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var node yaml.Node
	if err := dec.Decode(&node); err != nil {
		return nil, invalid("expected one valid v1 YAML document")
	}
	if err := dec.Decode(&node); !errors.Is(err, io.EOF) {
		return nil, invalid("expected one v1 YAML document per file")
	}
	kind, err := config.KindOf(data)
	if err != nil {
		return nil, invalid("expected a v1 RolloutConfig or RolloutSet")
	}
	if kind == config.KindRolloutSet {
		if err := config.LoadClusterRegistryEnv(os.Getenv); err != nil {
			return nil, invalid("could not load the cluster registry from ROLLOPS_CLUSTERS")
		}
	}
	docs, err := config.LoadDocuments(data, path)
	if err != nil {
		return nil, invalid("could not load the v1 config; check its schema and the local registry for cluster-generated sets")
	}
	return docs, nil
}

type catalogRequest struct{ proto.Message }

func (r catalogRequest) MarshalJSON() ([]byte, error) { return protojson.Marshal(r.Message) }

type migrationGitOps struct {
	CatalogMode                 config.CatalogMode    `json:"catalogMode"`
	CatalogMarkerOnly           bool                  `json:"catalogMarkerOnly,omitempty"`
	RequiresScheduledDeployment bool                  `json:"requiresScheduledDeployment,omitempty"`
	DesiredRelease              config.DesiredRelease `json:"desiredRelease"`
}

type migrationItem struct {
	Project        catalogRequest                     `json:"project"`
	Environments   []catalogRequest                   `json:"environments"`
	Artifact       *catalogRequest                    `json:"artifact,omitempty"`
	Release        *catalogRequest                    `json:"release,omitempty"`
	Plan           *catalogRequest                    `json:"plan,omitempty"`
	GitOps         *migrationGitOps                   `json:"gitops,omitempty"`
	FlagProvider   *migrate.FlagProviderRequirement   `json:"flagProviderRegistration,omitempty"`
	MetricProvider *migrate.MetricProviderRequirement `json:"metricProviderRegistration,omitempty"`
	Losses         []migrate.Loss                     `json:"losses"`
}

func migrationRequests(bundle migrate.Bundle) (migrationItem, error) {
	item := migrationItem{
		Project:      catalogRequest{&pb.CreateProjectRequest{Name: bundle.Project.Name}},
		Environments: make([]catalogRequest, 0, len(bundle.Environments)),
		Losses:       bundle.Losses,
		FlagProvider: bundle.FlagProvider, MetricProvider: bundle.MetricProvider,
	}
	for _, env := range bundle.Environments {
		kind := pb.EnvironmentKind_value["ENVIRONMENT_KIND_"+strings.ToUpper(string(env.Kind))]
		req := &pb.CreateEnvironmentRequest{Name: env.Name, Kind: pb.EnvironmentKind(kind)}
		for _, t := range env.Targets {
			options := make(map[string]*pb.Value, len(t.Config))
			for k, ref := range t.Config {
				if ref.IsSecret() {
					options[k] = &pb.Value{Value: &pb.Value_Secret{Secret: ref.SecretName()}}
					continue
				}
				literal, err := ref.Resolve(nil)
				if err != nil {
					return migrationItem{}, errors.New("migration binding requires a literal value")
				}
				options[k] = &pb.Value{Value: &pb.Value_Literal{Literal: literal}}
			}
			target := &pb.TargetSpec{Name: t.Name, Driver: t.Driver, Config: options, ApprovalRiskThreshold: t.ApprovalRiskThreshold, ApprovalRiskCondition: t.ApprovalRiskCondition}
			if flag := t.FeatureFlag; flag != (deployment.FeatureFlag{}) {
				target.FeatureFlag = &pb.FeatureFlagControl{
					Provider: flag.Provider, Key: flag.Key, Environment: flag.Environment, At: string(flag.At),
				}
			}
			if route := t.GatewayTraffic; route != (deployment.GatewayTraffic{}) {
				target.GatewayTraffic = &pb.GatewayTraffic{Route: route.Route, StableService: route.StableService, CanaryService: route.CanaryService}
			}
			if history := t.ApprovalRiskHistory; history != (config.RiskHistory{}) {
				target.ApprovalRiskHistory = &pb.RiskHistory{Lookback: int32(history.Lookback), Weight: history.Weight, MaxFailures: int32(history.MaxFailures)}
			}
			for _, step := range t.CanarySteps {
				target.CanarySteps = append(target.CanarySteps, &pb.CanaryStep{
					Weight: int32(step.Weight), Pause: durationpb.New(step.Pause),
				})
			}
			if check := t.Prometheus; check != nil {
				target.Prometheus = &pb.PrometheusCheck{
					Condition: check.Condition, Interval: durationpb.New(check.Interval),
					Count: int32(check.Count), FailureLimit: int32(check.FailureLimit),
				}
				for _, m := range check.Metrics {
					target.Prometheus.Metrics = append(target.Prometheus.Metrics, &pb.PrometheusMetric{
						Name: m.Name, Query: m.Query, Aggregation: m.Aggregation,
					})
				}
			}
			if check := t.MetricPlugin; check != nil {
				target.MetricPlugin = &pb.MetricPluginCheck{
					Provider: check.Provider, Condition: check.Condition, Interval: durationpb.New(check.Interval),
					Count: int32(check.Count), FailureLimit: int32(check.FailureLimit),
				}
				for _, m := range check.Metrics {
					target.MetricPlugin.Metrics = append(target.MetricPlugin.Metrics, &pb.PluginMetric{Name: m.Name, Query: m.Query})
				}
			}
			if probe := t.TCPProbe; probe != nil {
				target.TcpProbe = &pb.TCPProbe{Endpoint: probe.Endpoint, Timeout: durationpb.New(probe.Timeout)}
			}
			if probe := t.HTTPProbe; probe != nil {
				target.HttpProbe = &pb.HTTPProbe{Endpoint: probe.Endpoint, ExpectStatus: int32(probe.ExpectStatus),
					Timeout: durationpb.New(probe.Timeout)}
			}
			if check := t.CommandCheck; check != nil {
				target.CommandCheck = &pb.CommandCheck{Command: check.Command, ExpectExit: int32(check.ExpectExit),
					Timeout: durationpb.New(check.Timeout)}
			}
			req.Targets = append(req.Targets, target)
		}
		item.Environments = append(item.Environments, catalogRequest{req})
	}
	if art, rel := bundle.Artifact, bundle.Release; art != nil && rel != nil {
		kind := pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE
		switch art.Kind {
		case artifact.KindFile:
			kind = pb.ArtifactKind_ARTIFACT_KIND_FILE
		case artifact.KindManifestBundle:
			kind = pb.ArtifactKind_ARTIFACT_KIND_MANIFEST_BUNDLE
		case artifact.KindHelmChart:
			kind = pb.ArtifactKind_ARTIFACT_KIND_HELM_CHART
		}
		item.Artifact = &catalogRequest{&pb.RegisterArtifactRequest{
			Kind: kind, Digest: art.Digest.String(), Locator: art.Locator, Size: art.Size,
		}}
		req := &pb.CreateReleaseRequest{
			Version:  rel.Version,
			Source:   &pb.Source{Provider: rel.Source.Provider, Repository: rel.Source.Repository, Revision: rel.Source.Revision},
			Database: catalogapi.DatabaseHooksView(rel.Database),
		}
		for _, a := range rel.Artifacts {
			req.Artifacts = append(req.Artifacts, &pb.ReleaseArtifact{Role: a.Role})
		}
		item.Release = &catalogRequest{req}
		proposal := &pb.CreatePlanRequest{Strategy: catalogStrategy(string(bundle.Strategy)), AutomaticRollback: bundle.AutomaticRollback}
		if !bundle.ScheduledFor.IsZero() {
			proposal.ScheduledFor = timestamppb.New(bundle.ScheduledFor)
		}
		item.Plan = &catalogRequest{proposal}
		if bundle.GitOpsMode != "" {
			item.GitOps = &migrationGitOps{
				CatalogMode: bundle.GitOpsMode, CatalogMarkerOnly: bundle.GitOpsMarkerOnly,
				RequiresScheduledDeployment: bundle.GitOpsMode == config.CatalogReconcile && !bundle.ScheduledFor.IsZero(),
				DesiredRelease: config.DesiredRelease{
					APIVersion: config.SchemaVersion, Kind: config.KindDesiredRelease, Strategy: bundle.Strategy,
					DependsOn: bundle.GitOpsDependsOn, ImagePolicy: bundle.GitOpsImagePolicy,
					ContinueOnFailure: bundle.GitOpsContinueOnFailure,
					AutomaticRollback: bundle.AutomaticRollback && bundle.GitOpsMode == config.CatalogReconcile,
				},
			}
		}
	}
	return item, nil
}
