package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/rollout"
)

// TypedOperations runs the same command requests through the local service or
// the authenticated daemon client.
type TypedOperations struct {
	local  pb.RollOpsServer
	remote pb.RollOpsClient
	actor  rollout.Identity
}

// InProcess invokes the shared service under the operating-system identity.
func InProcess(service pb.RollOpsServer, actor rollout.Identity) *TypedOperations {
	return &TypedOperations{local: service, actor: actor}
}

// Remote uses the daemon's gRPC client, which owns transport authentication.
func Remote(client pb.RollOpsClient) *TypedOperations {
	return &TypedOperations{remote: client}
}

func invoke[Q, R proto.Message](ctx context.Context, ops *TypedOperations, request Q,
	local func(pb.RollOpsServer, context.Context, Q) (R, error),
	remote func(pb.RollOpsClient, context.Context, Q, ...grpc.CallOption) (R, error),
) (R, error) {
	if ops.local != nil {
		return local(ops.local, catalogapi.WithCaller(ctx, ops.actor), request)
	}
	return remote(ops.remote, ctx, request)
}

// IsTypedCommand reports whether the top-level command uses the release model.
func IsTypedCommand(name string) bool {
	switch name {
	case "project", "environment", "artifact", "release", "plan", "diff", "deploy", "status",
		"verify", "promote", "rollback", "cancel", "pause", "resume", "history", "target-history", "target-drift", "recent-target-activity", "fleet", "timeline", "review", "retire", "relinquish", "freeze", "unfreeze":
		return true
	default:
		return false
	}
}

type commandArgs struct {
	position []string
	flags    map[string]string
	json     bool
}

func parseCommandArgs(args []string) (commandArgs, error) {
	result := commandArgs{flags: make(map[string]string)}
	for i := 0; i < len(args); i++ {
		name, value, assigned := strings.Cut(args[i], "=")
		if !strings.HasPrefix(name, "--") {
			result.position = append(result.position, args[i])
			continue
		}
		if _, exists := result.flags[name]; exists {
			return result, invalid("duplicate option " + name)
		}
		if !assigned {
			if i+1 == len(args) || strings.HasPrefix(args[i+1], "--") {
				return result, invalid("missing value for " + name)
			}
			i++
			value = args[i]
		}
		if name == "--output" {
			result.json = value == "json"
			if !result.json && value != "text" {
				return result, invalid("--output must be json or text")
			}
		}
		result.flags[name] = value
	}
	delete(result.flags, "--output")
	return result, nil
}

func (a commandArgs) check(count int, usage string, flags ...string) error {
	if len(a.position) != count {
		return invalid("usage: rollops " + usage)
	}
	for name := range a.flags {
		if !slices.Contains(flags, name) {
			return invalid("unknown option " + name + " (rollops " + usage + ")")
		}
	}
	return nil
}

func (a commandArgs) page() (*pb.PageRequest, error) {
	page := &pb.PageRequest{PageToken: a.flags["--page-token"]}
	if value, ok := a.flags["--page-size"]; ok {
		size, err := strconv.ParseInt(value, 10, 32)
		if err != nil || size < 0 {
			return nil, invalid("--page-size must be a non-negative integer")
		}
		page.PageSize = int32(size)
	}
	return page, nil
}

func (a commandArgs) key() string { return a.flags["--idempotency-key"] }

func readRequest(path string, msg proto.Message) error {
	body, err := os.ReadFile(path)
	if err != nil {
		return invalid("could not read the request file")
	}
	if err := protojson.Unmarshal(body, msg); err != nil {
		return invalid("request file does not match the catalog JSON schema")
	}
	return nil
}

func (a *App) runTyped(ctx context.Context, command string, raw []string) error {
	if len(raw) > 0 && (raw[len(raw)-1] == "--help" || raw[len(raw)-1] == "-h") {
		return a.usage()
	}
	args, err := parseCommandArgs(raw)
	var result proto.Message
	if err == nil {
		if a.Typed == nil {
			err = &commandError{Code: "INTERNAL", Message: "typed Rollops operations are unavailable"}
		} else {
			result, err = a.Typed.run(ctx, command, args)
		}
	}
	if err != nil {
		problem := publicError(err)
		problem.machine = args.json || requestsJSON(raw)
		return problem
	}
	if args.json {
		wire, err := (protojson.MarshalOptions{UseProtoNames: true, EmitDefaultValues: true}).Marshal(result)
		if err != nil {
			return &commandError{Code: "INTERNAL", Message: "could not encode the command result", machine: true}
		}
		_, err = fmt.Fprintln(a.Out, string(wire))
		return err
	}
	return printResult(a.Out, result)
}

func requestsJSON(raw []string) bool {
	for i, arg := range raw {
		if arg == "--output=json" || arg == "--output" && i+1 < len(raw) && raw[i+1] == "json" {
			return true
		}
	}
	return false
}

func (ops *TypedOperations) run(ctx context.Context, command string, a commandArgs) (proto.Message, error) {
	switch command {
	case "project", "environment", "artifact", "release":
		return ops.catalog(ctx, command, a)
	case "plan", "diff":
		return ops.plan(ctx, command, a)
	case "deploy":
		return ops.deploy(ctx, a)
	case "review":
		return ops.review(ctx, a)
	case "retire":
		return ops.retirement(ctx, a)
	case "relinquish":
		return ops.relinquishment(ctx, a)
	case "freeze", "unfreeze":
		if len(a.flags) != 0 {
			return nil, invalid("usage: rollops " + command + " [reason...] [--output json|text]")
		}
		active := command == "freeze"
		return invoke(ctx, ops, &pb.SetFreezeRequest{Active: &active, Reason: strings.Join(a.position, " ")},
			pb.RollOpsServer.SetFreeze, pb.RollOpsClient.SetFreeze)
	case "history", "target-history", "target-drift", "recent-target-activity", "timeline", "fleet":
		return ops.history(ctx, command, a)
	default:
		return ops.deployment(ctx, command, a)
	}
}
