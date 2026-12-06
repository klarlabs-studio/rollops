package catalog

import (
	"context"
	"slices"
	"strconv"

	"google.golang.org/protobuf/proto"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/security"
)

func (s *Service) CreateProject(ctx context.Context, req *pb.CreateProjectRequest) (*pb.Project, error) {
	if err := s.permit(ctx, security.PermManageCatalog, security.Scope{}); err != nil {
		return nil, err
	}
	return replay(ctx, s, "CreateProject", req.GetIdempotencyKey(), fingerprint(req.GetName()), true,
		func(ctx context.Context) (keyedResult[*pb.Project], error) {
			p, err := s.catalog.CreateProject(ctx, principal(caller(ctx)), project.Project{
				Name: req.GetName(), Description: req.GetDescription(), Labels: identity.RedactSecrets(req.GetLabels()),
			})
			return keyedResult[*pb.Project]{string(p.ID), projectView(p)}, err
		}, func(ctx context.Context, id string) (*pb.Project, error) {
			p, err := s.repos.Projects().Get(ctx, identity.ProjectID(id))
			return projectView(p), err
		})
}

func (s *Service) CreateEnvironment(ctx context.Context, req *pb.CreateEnvironmentRequest) (*pb.Environment, error) {
	if err := s.permit(ctx, security.PermManageCatalog, security.Scope{}); err != nil {
		return nil, err
	}
	p, err := parseID(req.GetProjectId(), identity.ParseProjectID)
	if err != nil {
		return nil, err
	}
	parts := []string{string(p), req.GetName()}
	for _, target := range req.GetTargets() {
		if threshold := target.GetApprovalRiskThreshold(); threshold != 0 {
			parts = append(parts, target.GetName(), "approvalRiskThreshold", strconv.FormatFloat(threshold, 'g', -1, 64))
		}
		if history := target.GetApprovalRiskHistory(); history.GetLookback() != 0 || history.GetWeight() != 0 || history.GetMaxFailures() != 0 {
			parts = append(parts, target.GetName(), "approvalRiskHistory", strconv.Itoa(int(history.GetLookback())),
				strconv.FormatFloat(history.GetWeight(), 'g', -1, 64), strconv.Itoa(int(history.GetMaxFailures())))
		}
		if condition := target.GetApprovalRiskCondition(); condition != "" {
			parts = append(parts, target.GetName(), "approvalRiskCondition", condition)
		}
		if flag := target.GetFeatureFlag(); flag != nil {
			encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(flag)
			if err != nil {
				return nil, errInvalid
			}
			parts = append(parts, target.GetName(), "featureFlag", string(encoded))
		}
		if route := target.GetGatewayTraffic(); route != nil {
			parts = append(parts, target.GetName(), "gatewayTraffic", route.GetRoute(), route.GetStableService(), route.GetCanaryService())
		}
		if check := target.GetPrometheus(); check != nil {
			encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(check)
			if err != nil {
				return nil, errInvalid
			}
			parts = append(parts, target.GetName(), string(encoded))
		}
		if check := target.GetMetricPlugin(); check != nil {
			encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(check)
			if err != nil {
				return nil, errInvalid
			}
			parts = append(parts, target.GetName(), "metricPlugin", string(encoded))
		}
		if probe := target.GetHttpProbe(); probe != nil {
			encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(probe)
			if err != nil {
				return nil, errInvalid
			}
			parts = append(parts, target.GetName(), "httpProbe", string(encoded))
		}
		if probe := target.GetTcpProbe(); probe != nil {
			encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(probe)
			if err != nil {
				return nil, errInvalid
			}
			parts = append(parts, target.GetName(), "tcpProbe", string(encoded))
		}
		if check := target.GetCommandCheck(); check != nil {
			encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(check)
			if err != nil {
				return nil, errInvalid
			}
			parts = append(parts, target.GetName(), "commandCheck", string(encoded))
		}
	}
	return replay(ctx, s, "CreateEnvironment", req.GetIdempotencyKey(), fingerprint(parts...), true,
		func(ctx context.Context) (keyedResult[*pb.Environment], error) {
			input, err := environmentInput(p, req)
			if err != nil {
				return keyedResult[*pb.Environment]{}, err
			}
			e, err := s.catalog.CreateEnvironment(ctx, principal(caller(ctx)), input)
			return keyedResult[*pb.Environment]{string(e.ID), environmentView(e)}, err
		}, func(ctx context.Context, id string) (*pb.Environment, error) {
			e, err := s.repos.Environments().Get(ctx, identity.EnvironmentID(id))
			return environmentView(e), err
		})
}

func (s *Service) RegisterArtifact(ctx context.Context, req *pb.RegisterArtifactRequest) (*pb.Artifact, error) {
	if err := s.permit(ctx, security.PermManageCatalog, security.Scope{}); err != nil {
		return nil, err
	}
	p, err := parseID(req.GetProjectId(), identity.ParseProjectID)
	if err != nil {
		return nil, err
	}
	d, err := parseDigest(req.GetDigest())
	if err != nil {
		return nil, err
	}
	refs, err := parseDocuments(req.GetProvenance(), req.GetSboms(), req.GetSignatures())
	if err != nil || !safeLocation(req.GetLocator()) {
		return nil, errInvalid
	}
	a, err := s.catalog.RegisterArtifact(ctx, principal(caller(ctx)), artifact.Artifact{
		ProjectID: p, Kind: artifact.Kind(artifactKinds[req.GetKind()]), Digest: d, Locator: req.GetLocator(),
		Size: req.GetSize(), MediaType: req.GetMediaType(), Metadata: identity.RedactSecrets(req.GetMetadata()),
		Provenance: refs.provenance, SBOMs: refs.sboms, Signatures: refs.signatures,
	})
	return artifactView(a), err
}

func (s *Service) CreateRelease(ctx context.Context, req *pb.CreateReleaseRequest) (*pb.Release, error) {
	if err := s.permit(ctx, security.PermManageCatalog, security.Scope{}); err != nil {
		return nil, err
	}
	p, err := parseID(req.GetProjectId(), identity.ParseProjectID)
	if err != nil {
		return nil, err
	}
	bindings := make([]release.Artifact, 0, len(req.GetArtifacts()))
	parts := make([]string, 0, len(req.GetArtifacts()))
	for _, binding := range req.GetArtifacts() {
		id, err := parseID(binding.GetArtifactId(), identity.ParseArtifactID)
		if err != nil {
			return nil, err
		}
		bindings = append(bindings, release.Artifact{ArtifactID: id, Role: binding.GetRole()})
		parts = append(parts, fingerprint(binding.GetRole(), string(id)))
	}
	slices.Sort(parts)
	source := sourceInput(req.GetSource())
	database, err := databaseHooksInput(req.GetDatabase())
	if err != nil {
		return nil, err
	}
	if database != (release.DatabaseHooks{}) {
		parts = append(parts, "database-hooks/1", database.Forward.Command, database.Forward.Timeout.String(),
			database.Reverse.Command, database.Reverse.Timeout.String(), string(database.When), strconv.FormatBool(database.BackwardCompatible))
	}
	fp := fingerprint(append([]string{string(p), req.GetVersion(), source.Provider, source.Repository, source.Revision, source.Ref, source.TreeDigest, source.URL}, parts...)...)
	return replay(ctx, s, "CreateRelease", req.GetIdempotencyKey(), fp, true,
		func(ctx context.Context) (keyedResult[*pb.Release], error) {
			doc, err := documentInput(req.GetProvenance())
			if err != nil || !safeLocation(source.URL) || !safeLocation(source.Repository) {
				return keyedResult[*pb.Release]{}, errInvalid
			}
			r, err := s.catalog.CreateRelease(ctx, principal(caller(ctx)), release.Release{
				ProjectID: p, Version: req.GetVersion(), Artifacts: bindings, Source: source, Provenance: doc, Database: database,
				Labels: identity.RedactSecrets(req.GetLabels()), Annotations: identity.RedactSecrets(req.GetAnnotations()),
			})
			return keyedResult[*pb.Release]{string(r.ID), releaseView(r)}, err
		}, func(ctx context.Context, id string) (*pb.Release, error) {
			r, err := s.repos.Releases().Get(ctx, identity.ReleaseID(id))
			return releaseView(r), err
		})
}

func parseDigest(raw string) (digest.Digest, error) {
	d, err := digest.Parse(raw)
	if err != nil {
		return d, errInvalid
	}
	return d, nil
}

func (s *Service) GetProject(ctx context.Context, req *pb.GetProjectRequest) (*pb.Project, error) {
	if err := s.permit(ctx, security.PermStatus, security.Scope{}); err != nil {
		return nil, err
	}
	id, err := parseID(req.GetId(), identity.ParseProjectID)
	if err != nil {
		return nil, err
	}
	record, err := s.repos.Projects().Get(ctx, id)
	return projectView(record), err
}

func (s *Service) ListProjects(ctx context.Context, req *pb.ListProjectsRequest) (*pb.ListProjectsResponse, error) {
	if err := s.permit(ctx, security.PermStatus, security.Scope{}); err != nil {
		return nil, err
	}

	records, err := s.repos.Projects().List(ctx)
	if err != nil {
		return nil, err
	}
	items, next, err := listPage(records, req.GetPage(), func(v project.Project) string { return string(v.ID) }, projectView)
	return &pb.ListProjectsResponse{Projects: items, NextPageToken: next}, err
}

func (s *Service) GetEnvironment(ctx context.Context, req *pb.GetEnvironmentRequest) (*pb.Environment, error) {
	if err := s.permit(ctx, security.PermStatus, security.Scope{}); err != nil {
		return nil, err
	}
	id, err := parseID(req.GetId(), identity.ParseEnvironmentID)
	if err != nil {
		return nil, err
	}
	record, err := s.repos.Environments().Get(ctx, id)
	return environmentView(record), err
}

func (s *Service) ListEnvironments(ctx context.Context, req *pb.ListEnvironmentsRequest) (*pb.ListEnvironmentsResponse, error) {
	if err := s.permit(ctx, security.PermStatus, security.Scope{}); err != nil {
		return nil, err
	}
	parent, err := parseID(req.GetProjectId(), identity.ParseProjectID)
	if err != nil {
		return nil, err
	}
	if _, err := s.repos.Projects().Get(ctx, parent); err != nil {
		return nil, err
	}
	records, err := s.repos.Environments().List(ctx, parent)
	if err != nil {
		return nil, err
	}
	items, next, err := listPage(records, req.GetPage(), func(v environment.Environment) string { return string(v.ID) }, environmentView)
	return &pb.ListEnvironmentsResponse{Environments: items, NextPageToken: next}, err
}

func (s *Service) GetArtifact(ctx context.Context, req *pb.GetArtifactRequest) (*pb.Artifact, error) {
	if err := s.permit(ctx, security.PermStatus, security.Scope{}); err != nil {
		return nil, err
	}
	id, err := parseID(req.GetId(), identity.ParseArtifactID)
	if err != nil {
		return nil, err
	}
	record, err := s.repos.Artifacts().Get(ctx, id)
	return artifactView(record), err
}

func (s *Service) ListArtifacts(ctx context.Context, req *pb.ListArtifactsRequest) (*pb.ListArtifactsResponse, error) {
	if err := s.permit(ctx, security.PermStatus, security.Scope{}); err != nil {
		return nil, err
	}
	parent, err := parseID(req.GetProjectId(), identity.ParseProjectID)
	if err != nil {
		return nil, err
	}
	if _, err := s.repos.Projects().Get(ctx, parent); err != nil {
		return nil, err
	}
	records, err := s.repos.Artifacts().List(ctx, parent)
	if err != nil {
		return nil, err
	}
	items, next, err := listPage(records, req.GetPage(), func(v artifact.Artifact) string { return string(v.ID) }, artifactView)
	return &pb.ListArtifactsResponse{Artifacts: items, NextPageToken: next}, err
}

func (s *Service) GetRelease(ctx context.Context, req *pb.GetReleaseRequest) (*pb.Release, error) {
	if err := s.permit(ctx, security.PermStatus, security.Scope{}); err != nil {
		return nil, err
	}
	id, err := parseID(req.GetId(), identity.ParseReleaseID)
	if err != nil {
		return nil, err
	}
	record, err := s.repos.Releases().Get(ctx, id)
	return releaseView(record), err
}

func (s *Service) ListReleases(ctx context.Context, req *pb.ListReleasesRequest) (*pb.ListReleasesResponse, error) {
	if err := s.permit(ctx, security.PermStatus, security.Scope{}); err != nil {
		return nil, err
	}
	parent, err := parseID(req.GetProjectId(), identity.ParseProjectID)
	if err != nil {
		return nil, err
	}
	if _, err := s.repos.Projects().Get(ctx, parent); err != nil {
		return nil, err
	}
	records, err := s.repos.Releases().List(ctx, parent)
	if err != nil {
		return nil, err
	}
	items, next, err := listPage(records, req.GetPage(), func(v release.Release) string { return string(v.ID) }, releaseView)
	return &pb.ListReleasesResponse{Releases: items, NextPageToken: next}, err
}
