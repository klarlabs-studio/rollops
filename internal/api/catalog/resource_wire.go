package catalog

import (
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/provenance"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/domain/verification"
)

var environmentKinds = map[pb.EnvironmentKind]environment.Kind{
	pb.EnvironmentKind_ENVIRONMENT_KIND_DEVELOPMENT: environment.KindDevelopment,
	pb.EnvironmentKind_ENVIRONMENT_KIND_PREVIEW:     environment.KindPreview,
	pb.EnvironmentKind_ENVIRONMENT_KIND_STAGING:     environment.KindStaging,
	pb.EnvironmentKind_ENVIRONMENT_KIND_PRODUCTION:  environment.KindProduction,
	pb.EnvironmentKind_ENVIRONMENT_KIND_CUSTOM:      environment.KindCustom,
}

var artifactKinds = map[pb.ArtifactKind]string{
	pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE:       "oci-image",
	pb.ArtifactKind_ARTIFACT_KIND_OCI_ARTIFACT:    "oci-artifact",
	pb.ArtifactKind_ARTIFACT_KIND_BINARY:          "binary",
	pb.ArtifactKind_ARTIFACT_KIND_ARCHIVE:         "archive",
	pb.ArtifactKind_ARTIFACT_KIND_HELM_CHART:      "helm-chart",
	pb.ArtifactKind_ARTIFACT_KIND_MANIFEST_BUNDLE: "manifest-bundle",
	pb.ArtifactKind_ARTIFACT_KIND_WASM:            "wasm",
	pb.ArtifactKind_ARTIFACT_KIND_FILE:            "file",
}

var principalKinds = map[pb.PrincipalType]identity.PrincipalType{
	pb.PrincipalType_PRINCIPAL_TYPE_HUMAN:     identity.PrincipalHuman,
	pb.PrincipalType_PRINCIPAL_TYPE_SERVICE:   identity.PrincipalService,
	pb.PrincipalType_PRINCIPAL_TYPE_AGENT:     identity.PrincipalAgent,
	pb.PrincipalType_PRINCIPAL_TYPE_GIT:       "git",
	pb.PrincipalType_PRINCIPAL_TYPE_SCHEDULER: "scheduler",
	pb.PrincipalType_PRINCIPAL_TYPE_SYSTEM:    "system",
}

var policyModes = map[pb.PolicyMode]environment.PolicyMode{
	pb.PolicyMode_POLICY_MODE_ENFORCE: environment.PolicyEnforce,
	pb.PolicyMode_POLICY_MODE_WARN:    environment.PolicyWarn,
}

func enumOf[E comparable, T comparable](values map[E]T, input T) E {
	for key, value := range values {
		if value == input {
			return key
		}
	}
	var zero E
	return zero
}

func stamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func principalView(p identity.Principal) *pb.Principal {
	return &pb.Principal{Id: p.ID, Type: enumOf(principalKinds, p.Type), DisplayName: p.DisplayName}
}

func projectView(p project.Project) *pb.Project {
	return &pb.Project{Id: string(p.ID), Name: p.Name, Description: p.Description,
		Labels: identity.RedactSecrets(p.Labels), Revision: uint64(p.Revision),
		CreatedAt: stamp(p.CreatedAt), UpdatedAt: stamp(p.UpdatedAt)}
}

func riskHistoryView(h policy.RiskHistory) *pb.RiskHistory {
	if h == (policy.RiskHistory{}) {
		return nil
	}
	return &pb.RiskHistory{Lookback: int32(h.Lookback), Weight: h.Weight, MaxFailures: int32(h.MaxFailures)}
}

func environmentView(e environment.Environment) *pb.Environment {
	return &pb.Environment{Id: string(e.ID), ProjectId: string(e.ProjectID), Name: e.Name, Kind: enumOf(environmentKinds, e.Kind),
		Revision: uint64(e.Revision), Labels: identity.RedactSecrets(e.Labels), VariableNames: slices.Sorted(maps.Keys(e.Variables)),
		Targets: convert(e.Targets, func(t environment.TargetBinding) *pb.TargetBinding {
			return &pb.TargetBinding{Name: t.Name, Driver: t.Driver, ConfigKeys: slices.Sorted(maps.Keys(t.Config)),
				Labels: identity.RedactSecrets(t.Labels), PrometheusConfigured: t.Prometheus != nil, MetricPluginConfigured: t.MetricPlugin != nil, HttpProbeConfigured: t.HTTPProbe != nil, TcpProbeConfigured: t.TCPProbe != nil,
				CommandCheckConfigured: t.CommandCheck != nil, ApprovalRiskThreshold: t.ApprovalRiskThreshold,
				ApprovalRiskHistory: riskHistoryView(t.ApprovalRiskHistory), ApprovalRiskCondition: t.ApprovalRiskCondition,
				FeatureFlagConfigured:    t.FeatureFlag != (deployment.FeatureFlag{}),
				GatewayTrafficConfigured: t.GatewayTraffic != (deployment.GatewayTraffic{}),
				CanarySteps: convert(t.CanarySteps, func(step deployment.CanaryStep) *pb.CanaryStep {
					return &pb.CanaryStep{Weight: int32(step.Weight), Pause: durationpb.New(step.Pause)}
				}),
				CanaryInconclusiveTimeout: canaryLimitView(t),
			}
		}),
		Policies: convert(e.Policies, func(p environment.PolicyBinding) *pb.PolicyBinding {
			return &pb.PolicyBinding{Name: p.Name, Ref: safeView(p.Ref), Mode: enumOf(policyModes, p.Mode)}
		}),
		Lifecycle: &pb.Lifecycle{Ttl: durationpb.New(e.Lifecycle.TTL), DeleteOnClose: e.Lifecycle.DeleteOnClose},
	}
}

func environmentInput(p identity.ProjectID, req *pb.CreateEnvironmentRequest) (environment.Environment, error) {
	input := environment.Environment{ProjectID: p, Name: req.GetName(), Kind: environmentKinds[req.GetKind()],
		Labels: identity.RedactSecrets(req.GetLabels())}
	if life := req.GetLifecycle(); life != nil {
		d := life.GetTtl()
		if d != nil && (d.CheckValid() != nil || durationpb.New(d.AsDuration()).GetSeconds() != d.GetSeconds()) {
			return environment.Environment{}, errInvalid
		}
		input.Lifecycle = environment.Lifecycle{TTL: d.AsDuration(), DeleteOnClose: life.GetDeleteOnClose()}
	}
	for _, policy := range req.GetPolicies() {
		if !safeLocation(policy.GetRef()) {
			return environment.Environment{}, errInvalid
		}
		input.Policies = append(input.Policies, environment.PolicyBinding{
			Name: policy.GetName(), Ref: policy.GetRef(), Mode: policyModes[policy.GetMode()],
		})
	}
	for _, target := range req.GetTargets() {
		config, err := valueInputs(target.GetConfig())
		if err != nil {
			return environment.Environment{}, err
		}
		history := target.GetApprovalRiskHistory()
		binding := environment.TargetBinding{
			Name: target.GetName(), Driver: target.GetDriver(), Config: config,
			Labels: identity.RedactSecrets(target.GetLabels()), ApprovalRiskThreshold: target.GetApprovalRiskThreshold(),
			ApprovalRiskHistory:   policy.RiskHistory{Lookback: int(history.GetLookback()), Weight: history.GetWeight(), MaxFailures: int(history.GetMaxFailures())},
			ApprovalRiskCondition: target.GetApprovalRiskCondition(),
		}
		if flag := target.GetFeatureFlag(); flag != nil {
			binding.FeatureFlag = deployment.FeatureFlag{
				Provider: flag.GetProvider(), Key: flag.GetKey(), Environment: flag.GetEnvironment(), At: deployment.FlagTiming(flag.GetAt()),
			}
			if err := binding.FeatureFlag.Validate(); err != nil {
				return environment.Environment{}, err
			}
		}
		if route := target.GetGatewayTraffic(); route != nil {
			binding.GatewayTraffic = deployment.GatewayTraffic{
				Route: route.GetRoute(), StableService: route.GetStableService(), CanaryService: route.GetCanaryService(),
			}
			if err := binding.GatewayTraffic.Validate(); err != nil {
				return environment.Environment{}, err
			}
		}
		for _, step := range target.GetCanarySteps() {
			pause := step.GetPause()
			if pause != nil && (pause.CheckValid() != nil || !proto.Equal(pause, durationpb.New(pause.AsDuration()))) {
				return environment.Environment{}, errInvalid
			}
			binding.CanarySteps = append(binding.CanarySteps, deployment.CanaryStep{Weight: int(step.GetWeight()), Pause: pause.AsDuration()})
		}
		if limit := target.GetCanaryInconclusiveTimeout(); limit != nil {
			if limit.CheckValid() != nil || limit.AsDuration() <= 0 || !proto.Equal(limit, durationpb.New(limit.AsDuration())) {
				return environment.Environment{}, fmt.Errorf("%w: canary_inconclusive_timeout must be between %s and %s; it cannot be switched off",
					errInvalid, deployment.MinCanaryInconclusiveTimeout, deployment.MaxCanaryInconclusiveTimeout)
			}
			binding.CanaryInconclusiveTimeout = limit.AsDuration()
		}
		if check := target.GetPrometheus(); check != nil {
			interval := check.GetInterval()
			if interval != nil && (interval.CheckValid() != nil || !proto.Equal(interval, durationpb.New(interval.AsDuration()))) {
				return environment.Environment{}, errInvalid
			}
			binding.Prometheus = &verification.PrometheusCheck{
				Condition: check.GetCondition(), Interval: interval.AsDuration(),
				Count: int(check.GetCount()), FailureLimit: int(check.GetFailureLimit()),
				Metrics: convert(check.GetMetrics(), func(m *pb.PrometheusMetric) verification.PrometheusMetric {
					return verification.PrometheusMetric{Name: m.GetName(), Query: m.GetQuery(), Aggregation: m.GetAggregation()}
				}),
			}
		}
		if check := target.GetMetricPlugin(); check != nil {
			interval := check.GetInterval()
			if interval != nil && (interval.CheckValid() != nil || !proto.Equal(interval, durationpb.New(interval.AsDuration()))) {
				return environment.Environment{}, errInvalid
			}
			binding.MetricPlugin = &verification.MetricPluginCheck{
				Provider: check.GetProvider(),
				MetricWindow: verification.MetricWindow{
					Condition: check.GetCondition(), Interval: interval.AsDuration(),
					Count: int(check.GetCount()), FailureLimit: int(check.GetFailureLimit()),
					Metrics: convert(check.GetMetrics(), func(m *pb.PluginMetric) verification.Metric {
						return verification.Metric{Name: m.GetName(), Query: m.GetQuery()}
					}),
				},
			}
		}
		if probe := target.GetHttpProbe(); probe != nil {
			timeout := probe.GetTimeout()
			if timeout != nil && (timeout.CheckValid() != nil || !proto.Equal(timeout, durationpb.New(timeout.AsDuration()))) {
				return environment.Environment{}, errInvalid
			}
			binding.HTTPProbe = &verification.HTTPProbe{Endpoint: probe.GetEndpoint(),
				ExpectStatus: int(probe.GetExpectStatus()), Timeout: timeout.AsDuration()}
		}
		if probe := target.GetTcpProbe(); probe != nil {
			timeout := probe.GetTimeout()
			if timeout != nil && (timeout.CheckValid() != nil || !proto.Equal(timeout, durationpb.New(timeout.AsDuration()))) {
				return environment.Environment{}, errInvalid
			}
			binding.TCPProbe = &verification.TCPProbe{Endpoint: probe.GetEndpoint(), Timeout: timeout.AsDuration()}
		}
		if check := target.GetCommandCheck(); check != nil {
			timeout := check.GetTimeout()
			if timeout != nil && (timeout.CheckValid() != nil || !proto.Equal(timeout, durationpb.New(timeout.AsDuration()))) {
				return environment.Environment{}, errInvalid
			}
			binding.CommandCheck = &verification.CommandCheck{Command: check.GetCommand(),
				ExpectExit: int(check.GetExpectExit()), Timeout: timeout.AsDuration()}
		}
		input.Targets = append(input.Targets, binding)
	}
	var err error
	input.Variables, err = valueInputs(req.GetVariables())
	return input, err
}

func valueInputs(values map[string]*pb.Value) (map[string]value.Ref, error) {
	out := make(map[string]value.Ref, len(values))
	for k, v := range values {
		switch v := v.GetValue().(type) {
		case *pb.Value_Literal:
			out[k] = value.Literal(v.Literal)
		case *pb.Value_Secret:
			out[k] = value.Secret(v.Secret)
		default:
			return nil, errInvalid
		}
	}
	return out, nil
}

func sourceInput(s *pb.Source) provenance.SourceRevision {
	return provenance.SourceRevision{Provider: s.GetProvider(), Repository: s.GetRepository(), Revision: s.GetRevision(),
		Ref: s.GetRef(), TreeDigest: s.GetTreeDigest(), URL: s.GetUrl()}
}

func safeLocation(s string) bool {
	// References may be opaque paths or OCI names. For URLs reject userinfo,
	// query strings and fragments, where embedded credentials commonly live.
	if !strings.Contains(s, "://") {
		return true
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	// In OCI URLs a digest delimiter can appear in the authority when there
	// is no slash. Registries are required to use a repository path here.
	return u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

func safeView(s string) string {
	if !safeLocation(s) {
		return ""
	}
	return s
}

func documentInput(ref *pb.DocumentRef) (provenance.DocumentRef, error) {
	if ref == nil {
		return provenance.DocumentRef{}, nil
	}
	d, err := parseDigest(ref.GetDigest())
	if err != nil || !safeLocation(ref.GetLocator()) {
		return provenance.DocumentRef{}, errInvalid
	}
	return provenance.DocumentRef{Kind: provenance.DocumentKind(ref.GetKind()), Format: ref.GetFormat(), Locator: ref.GetLocator(), Digest: d}, nil
}

type documents struct {
	provenance        provenance.DocumentRef
	sboms, signatures []provenance.DocumentRef
}

func parseDocuments(p *pb.DocumentRef, b, s []*pb.DocumentRef) (documents, error) {
	var docs documents
	var err error
	if docs.provenance, err = documentInput(p); err != nil {
		return documents{}, err
	}
	for _, set := range []struct {
		in  []*pb.DocumentRef
		out *[]provenance.DocumentRef
	}{{b, &docs.sboms}, {s, &docs.signatures}} {
		for _, ref := range set.in {
			doc, err := documentInput(ref)
			if err != nil {
				return documents{}, err
			}
			*set.out = append(*set.out, doc)
		}
	}
	return docs, nil
}

func documentView(d provenance.DocumentRef) *pb.DocumentRef {
	if d.Digest.IsZero() {
		return nil
	}
	return &pb.DocumentRef{Kind: string(d.Kind), Format: d.Format, Locator: safeView(d.Locator), Digest: d.Digest.String()}
}

func artifactView(a artifact.Artifact) *pb.Artifact {
	return &pb.Artifact{Id: string(a.ID), ProjectId: string(a.ProjectID), Kind: enumOf(artifactKinds, string(a.Kind)),
		Digest: a.Digest.String(), Locator: safeView(a.Locator), Size: a.Size, MediaType: a.MediaType,
		Metadata: identity.RedactSecrets(a.Metadata), Provenance: documentView(a.Provenance),
		Sboms: convert(a.SBOMs, documentView), Signatures: convert(a.Signatures, documentView), CreatedAt: stamp(a.CreatedAt)}
}

func releaseView(r release.Release) *pb.Release {
	return &pb.Release{Id: string(r.ID), ProjectId: string(r.ProjectID), Version: r.Version,
		Artifacts: convert(r.Artifacts, func(a release.Artifact) *pb.ReleaseArtifact {
			return &pb.ReleaseArtifact{ArtifactId: string(a.ArtifactID), Role: a.Role}
		}),
		Source: &pb.Source{Provider: r.Source.Provider, Repository: safeView(r.Source.Repository), Revision: r.Source.Revision,
			Ref: r.Source.Ref, TreeDigest: r.Source.TreeDigest, Url: safeView(r.Source.URL)},
		Provenance: documentView(r.Provenance), CreatedBy: principalView(r.CreatedBy), CreatedAt: stamp(r.CreatedAt),
		Labels: identity.RedactSecrets(r.Labels), Annotations: identity.RedactSecrets(r.Annotations), Database: DatabaseHooksView(r.Database)}
}

// DatabaseHooksView encodes the immutable database behavior for a v1 release.
func DatabaseHooksView(h release.DatabaseHooks) *pb.DatabaseHooks {
	if h == (release.DatabaseHooks{}) {
		return nil
	}
	view := func(c release.DatabaseCommand) *pb.DatabaseCommand {
		if c.Command == "" {
			return nil
		}
		return &pb.DatabaseCommand{Command: c.Command, Timeout: durationpb.New(c.Timeout)}
	}
	return &pb.DatabaseHooks{Forward: view(h.Forward), Reverse: view(h.Reverse), When: string(h.When), BackwardCompatible: h.BackwardCompatible}
}

func databaseHooksInput(h *pb.DatabaseHooks) (release.DatabaseHooks, error) {
	input := func(c *pb.DatabaseCommand) (release.DatabaseCommand, error) {
		if c == nil {
			return release.DatabaseCommand{}, nil
		}
		timeout := c.GetTimeout()
		if c.GetCommand() == "" || timeout != nil && (timeout.CheckValid() != nil || !proto.Equal(timeout, durationpb.New(timeout.AsDuration()))) {
			return release.DatabaseCommand{}, errInvalid
		}
		return release.DatabaseCommand{Command: c.GetCommand(), Timeout: timeout.AsDuration()}, nil
	}
	forward, err := input(h.GetForward())
	if err != nil {
		return release.DatabaseHooks{}, err
	}
	reverse, err := input(h.GetReverse())
	if err != nil {
		return release.DatabaseHooks{}, err
	}
	hooks := release.DatabaseHooks{Forward: forward, Reverse: reverse, When: release.DatabaseTiming(h.GetWhen()), BackwardCompatible: h.GetBackwardCompatible()}
	if hooks.Validate() != nil {
		return release.DatabaseHooks{}, errInvalid
	}
	return hooks, nil
}

// canaryLimitView shows the effective limit for an inconclusive canary, the
// default included, so a reader never has to know it.
func canaryLimitView(t environment.TargetBinding) *durationpb.Duration {
	if len(t.CanarySteps) == 0 {
		return nil
	}
	return durationpb.New(t.InconclusiveLimit())
}
