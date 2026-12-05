package cli

import (
	"context"

	"google.golang.org/protobuf/proto"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
)

func (ops *TypedOperations) catalog(ctx context.Context, group string, a commandArgs) (proto.Message, error) {
	if len(a.position) == 0 {
		return nil, invalid("usage: rollops " + group + " <create|register|get|list>")
	}
	verb := a.position[0]
	a.position = a.position[1:]
	switch verb {
	case "get":
		if err := a.check(1, group+" get <id>"); err != nil {
			return nil, err
		}
		return ops.catalogGet(ctx, group, a.position[0])
	case "list":
		return ops.catalogList(ctx, group, a)
	case "create", "register":
		return ops.catalogWrite(ctx, group, verb, a)
	default:
		return nil, invalid("unknown " + group + " operation")
	}
}

func (ops *TypedOperations) catalogGet(ctx context.Context, group, id string) (proto.Message, error) {
	switch group {
	case "project":
		return invoke(ctx, ops, &pb.GetProjectRequest{Id: id}, pb.RollOpsServer.GetProject, pb.RollOpsClient.GetProject)
	case "environment":
		return invoke(ctx, ops, &pb.GetEnvironmentRequest{Id: id}, pb.RollOpsServer.GetEnvironment, pb.RollOpsClient.GetEnvironment)
	case "artifact":
		return invoke(ctx, ops, &pb.GetArtifactRequest{Id: id}, pb.RollOpsServer.GetArtifact, pb.RollOpsClient.GetArtifact)
	default:
		return invoke(ctx, ops, &pb.GetReleaseRequest{Id: id}, pb.RollOpsServer.GetRelease, pb.RollOpsClient.GetRelease)
	}
}

func (ops *TypedOperations) catalogList(ctx context.Context, group string, a commandArgs) (proto.Message, error) {
	count, usage := 1, group+" list <project-id>"
	if group == "project" {
		count, usage = 0, "project list"
	}
	if err := a.check(count, usage, "--page-size", "--page-token"); err != nil {
		return nil, err
	}
	page, err := a.page()
	if err != nil {
		return nil, err
	}
	if group == "project" {
		return invoke(ctx, ops, &pb.ListProjectsRequest{Page: page}, pb.RollOpsServer.ListProjects, pb.RollOpsClient.ListProjects)
	}
	project := a.position[0]
	switch group {
	case "environment":
		return invoke(ctx, ops, &pb.ListEnvironmentsRequest{ProjectId: project, Page: page}, pb.RollOpsServer.ListEnvironments, pb.RollOpsClient.ListEnvironments)
	case "artifact":
		return invoke(ctx, ops, &pb.ListArtifactsRequest{ProjectId: project, Page: page}, pb.RollOpsServer.ListArtifacts, pb.RollOpsClient.ListArtifacts)
	default:
		return invoke(ctx, ops, &pb.ListReleasesRequest{ProjectId: project, Page: page}, pb.RollOpsServer.ListReleases, pb.RollOpsClient.ListReleases)
	}
}

func (ops *TypedOperations) catalogWrite(ctx context.Context, group, verb string, a commandArgs) (proto.Message, error) {
	if group == "artifact" && verb != "register" || group != "artifact" && verb != "create" {
		return nil, invalid("unknown " + group + " operation")
	}
	if group == "project" {
		if err := a.check(1, "project create <name>", "--idempotency-key"); err != nil {
			return nil, err
		}
		return invoke(ctx, ops, &pb.CreateProjectRequest{Name: a.position[0], IdempotencyKey: a.key()}, pb.RollOpsServer.CreateProject, pb.RollOpsClient.CreateProject)
	}
	if err := a.check(1, group+" "+verb+" <request.json>"); err != nil {
		return nil, err
	}
	path := a.position[0]
	switch group {
	case "environment":
		req := new(pb.CreateEnvironmentRequest)
		if err := readRequest(path, req); err != nil {
			return nil, err
		}
		return invoke(ctx, ops, req, pb.RollOpsServer.CreateEnvironment, pb.RollOpsClient.CreateEnvironment)
	case "artifact":
		req := new(pb.RegisterArtifactRequest)
		if err := readRequest(path, req); err != nil {
			return nil, err
		}
		return invoke(ctx, ops, req, pb.RollOpsServer.RegisterArtifact, pb.RollOpsClient.RegisterArtifact)
	default:
		req := new(pb.CreateReleaseRequest)
		if err := readRequest(path, req); err != nil {
			return nil, err
		}
		return invoke(ctx, ops, req, pb.RollOpsServer.CreateRelease, pb.RollOpsClient.CreateRelease)
	}
}
