// Package grpcapi is the daemon's typed gRPC surface over the engine — the
// transport the CLI (daemon mode) and agents use, peer to the REST surface in
// internal/api. RPCs map 1:1 to engine operations; every call is authenticated
// (bearer token in "authorization" metadata by default) via a unary interceptor
// and authorized through the same RBAC policy as every other interface. TLS or
// mTLS can be supplied with grpc.ServerOption at construction/deployment time.
package grpcapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"go.klarlabs.de/rollops/internal/api"
	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	rollopscatalogv1 "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/grpcapi/rollopsv1"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/version"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// Server implements the generated RolloutServiceServer.
type Server struct {
	catalog     *catalogapi.Service
	catalogAuth api.Authenticator
	storedPlans bool
	deploy      deploy.DeploymentService
	rollopsv1.UnimplementedRolloutServiceServer
	eng    *engine.Engine
	auth   api.Authenticator
	policy *security.Policy
}

// New builds the gRPC server.
func New(eng *engine.Engine, auth api.Authenticator, policy *security.Policy) *Server {
	return &Server{deploy: deploy.DeploymentService{Engine: eng}, eng: eng, auth: auth, policy: policy}
}

// WithDeployments attaches the persisted-plan entry point to this server.
func (s *Server) WithDeployments(svc deploy.DeploymentService) *Server {
	s.deploy = svc
	s.storedPlans = true
	return s
}

// WithCatalog attaches the typed service and keeps the legacy service’s authentication.
func (s *Server) WithCatalog(service *catalogapi.Service, auth ...api.Authenticator) *Server {
	s.catalog, s.catalogAuth = service, s.auth
	if len(auth) > 0 {
		s.catalogAuth = auth[0]
	}
	return s
}

// Register attaches the service and the auth interceptor is added at server
// construction (see NewGRPCServer).
func (s *Server) Register(gs grpc.ServiceRegistrar) {
	rollopsv1.RegisterRolloutServiceServer(gs, s)
	if s.catalog != nil {
		rollopscatalogv1.RegisterRollOpsServer(gs, s.catalog)
	}
}

// NewGRPCServer builds a *grpc.Server with the auth interceptor installed and
// the service registered.
func NewGRPCServer(s *Server, opts ...grpc.ServerOption) *grpc.Server {
	opts = append(opts, grpc.ChainUnaryInterceptor(s.versionInterceptor, s.authInterceptor))
	gs := grpc.NewServer(opts...)
	s.Register(gs)
	return gs
}

type ctxKey int

const idKey ctxKey = 0

// VersionHeader carries the daemon's build version on every response, so a
// client can tell whether it is talking to a daemon of its own version.
//
// Metadata rather than a new RPC: it needs no proto change, it costs no extra
// round trip, and a daemon that predates it simply sends no header — which the
// client reads as "unknown" rather than as skew.
const VersionHeader = "rollops-version"

// versionInterceptor attaches VersionHeader to every response, including the
// error ones: an Unauthenticated reply is exactly when an operator most wants
// to know which daemon answered.
func (s *Server) versionInterceptor(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	_ = grpc.SetHeader(ctx, metadata.Pairs(VersionHeader, version.Version))
	return handler(ctx, req)
}

// authInterceptor resolves the bearer token from metadata to an identity, or
// rejects with Unauthenticated. No anonymous calls.
func (s *Server) authInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if strings.HasPrefix(info.FullMethod, "/"+rollopscatalogv1.RollOps_ServiceDesc.ServiceName+"/") {
		raw := metadata.ValueFromIncomingContext(ctx, "authorization")
		if len(raw) != 1 {
			return nil, catalogapi.GRPCUnauthorized()
		}
		token, bearer := strings.CutPrefix(raw[0], "Bearer ")
		if !bearer || token == "" {
			return nil, catalogapi.GRPCUnauthorized()
		}
		id, ok := s.catalogAuth.Identify(token)
		if !ok {
			return nil, catalogapi.GRPCUnauthorized()
		}
		out, err := handler(catalogapi.WithCaller(ctx, id), req)
		return out, catalogapi.GRPCError(err)
	}
	token := bearerFromMD(ctx)
	id, ok := s.auth.Identify(token)
	if token == "" || !ok {
		return nil, status.Error(codes.Unauthenticated, "unauthorized")
	}
	return handler(context.WithValue(ctx, idKey, id), req)
}

func identityFrom(ctx context.Context) rollout.Identity {
	if id, ok := ctx.Value(idKey).(rollout.Identity); ok {
		return id
	}
	return rollout.Identity{}
}

func bearerFromMD(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get("authorization")
	if len(vals) == 0 {
		return ""
	}
	return strings.TrimPrefix(vals[0], "Bearer ")
}

// Plan implements the Plan RPC. A RolloutSet expands to N plans; Summary lists
// every generated target.
func (s *Server) Plan(ctx context.Context, req *rollopsv1.PlanRequest) (*rollopsv1.PlanResponse, error) {
	id := identityFrom(ctx)
	if err := config.LoadClusterRegistryEnv(nil); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	docs, err := config.LoadDocuments([]byte(req.GetConfig()), "grpc")
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	var summaries []string
	changed := false
	action := ""
	var riskScore float64
	needsApproval := false
	sensitive := false
	recentFailures := 0
	reason := ""
	for _, d := range docs {
		if err := s.policy.Authorize(id, security.PermPlan, scopeOf(d.Config)); err != nil {
			return nil, status.Error(codes.PermissionDenied, err.Error())
		}
		p, err := s.deploy.Plan(ctx, d.Config)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		summaries = append(summaries, p.Summary)
		if p.Changed {
			changed = true
		}
		if action == "" {
			action = string(p.Action)
		} else if action != string(p.Action) {
			action = "mixed"
		}
		if p.RiskScore > riskScore {
			riskScore = p.RiskScore
		}
		needsApproval = needsApproval || p.NeedsApproval
		sensitive = sensitive || p.Sensitive
		if p.RecentFailures > recentFailures {
			recentFailures = p.RecentFailures
		}
		if p.RiskReason != "" {
			reason = p.RiskReason
		}
	}
	summary := strings.Join(summaries, "\n")
	if len(docs) > 1 {
		summary = fmt.Sprintf("RolloutSet → %d targets\n%s", len(docs), summary)
	}
	return &rollopsv1.PlanResponse{
		Action: action, Changed: changed, Summary: summary,
		RiskScore: riskScore, NeedsApproval: needsApproval, Sensitive: sensitive,
		RecentFailures: int32(recentFailures), Reason: reason,
	}, nil
}

// Apply implements the Apply RPC. RolloutSet apply is refused — the daemon
// watcher owns fan-out.
func (s *Server) Apply(ctx context.Context, req *rollopsv1.ApplyRequest) (*rollopsv1.ApplyResponse, error) {
	id := identityFrom(ctx)
	if ref := req.GetPlanId(); ref != "" {
		if req.GetConfig() != "" {
			return nil, status.Error(codes.InvalidArgument, "provide either a stored plan ID or a config")
		}
		return s.applyStoredPlan(ctx, ref, id)
	}
	data := []byte(req.GetConfig())
	if err := config.RefuseApplyRolloutSet(data); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	c, err := config.Load(data)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := s.policy.Authorize(id, security.PermApply, scopeOf(c)); err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	rl, err := s.deploy.ApplyConfig(ctx, engine.ApplyRequest{Config: c, Initiator: id})
	if err != nil {
		if errors.Is(err, engine.ErrTargetBusy) || errors.Is(err, engine.ErrPlanChanged) {
			return nil, status.Error(codes.Aborted, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &rollopsv1.ApplyResponse{Id: rl.ID, Phase: string(rl.Phase), Target: rl.TargetRef, RiskScore: rl.RiskScore}, nil
}

func (s *Server) applyStoredPlan(ctx context.Context, ref string, actor rollout.Identity) (*rollopsv1.ApplyResponse, error) {
	if !s.storedPlans {
		return nil, status.Error(codes.Unimplemented, "stored plans are unavailable")
	}
	id, err := identity.ParsePlanID(ref)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid plan ID")
	}
	rl, err := s.deploy.ApplyStoredPlan(ctx, id, actor, func(target config.Target) error {
		if err := s.policy.Authorize(actor, security.PermApply, security.Scope{Env: target.Env, TargetRef: target.Ref}); err != nil {
			return status.Error(codes.PermissionDenied, "applying this plan is forbidden")
		}
		return nil
	})
	switch {
	case err == nil:
		return &rollopsv1.ApplyResponse{Id: rl.ID, Phase: string(rl.Phase), Target: rl.TargetRef, RiskScore: rl.RiskScore}, nil
	case status.Code(err) == codes.PermissionDenied, errors.Is(err, deploy.ErrPolicyRefused):
		return nil, status.Error(codes.PermissionDenied, "applying this plan is forbidden")
	case errors.Is(err, port.ErrNotFound):
		return nil, status.Error(codes.NotFound, "plan or plan input not found")
	case errors.Is(err, engine.ErrTargetBusy):
		return nil, status.Error(codes.Aborted, err.Error())
	case errors.Is(err, security.ErrRateLimited):
		return nil, status.Error(codes.ResourceExhausted, err.Error())
	case errors.Is(err, engine.ErrUnsupported), targetv1.IsUnsupported(err):
		return nil, status.Error(codes.FailedPrecondition, "the requested combination is unsupported")
	case errors.Is(err, plan.ErrPlanStale), errors.Is(err, plan.ErrPlanExpired),
		errors.Is(err, plan.ErrPlanTampered), errors.Is(err, engine.ErrPlanChanged),
		errors.Is(err, engine.ErrStoredPlanApproval), errors.Is(err, security.ErrFrozen),
		errors.Is(err, deploy.ErrUnsupportedPlan), errors.Is(err, deploy.ErrCrossProject):
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	default:
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Error(codes.Internal, "applying the stored plan failed")
	}
}

// Status implements the Status RPC.
func (s *Server) Status(ctx context.Context, req *rollopsv1.StatusRequest) (*rollopsv1.StatusResponse, error) {
	id := identityFrom(ctx)
	if err := s.policy.Authorize(id, security.PermStatus, security.Scope{}); err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	rl, err := s.eng.Status(ctx, req.GetId())
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	return &rollopsv1.StatusResponse{
		Id: rl.ID, Phase: string(rl.Phase), Target: rl.TargetRef, Strategy: string(rl.Strategy),
		StepIndex: int32(rl.StepIndex), StepTotal: int32(rl.StepTotal), StepWeight: int32(rl.StepWeight),
		Note: rl.Note, RiskScore: rl.RiskScore,
		ActorKind: rl.Initiator.Kind, ActorName: rl.Initiator.Name,
	}, nil
}

// Rollback implements the Rollback RPC.
func (s *Server) Rollback(ctx context.Context, req *rollopsv1.RollbackRequest) (*rollopsv1.RollbackResponse, error) {
	id := identityFrom(ctx)
	target := req.GetTarget()
	if target == "" {
		return nil, status.Error(codes.InvalidArgument, "target required")
	}
	if err := s.policy.Authorize(id, security.PermRollback, security.Scope{TargetRef: target}); err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	rl, err := s.eng.RollbackLastBy(ctx, target, req.GetForce(), id)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	return &rollopsv1.RollbackResponse{Id: rl.ID, Phase: string(rl.Phase), Target: rl.TargetRef}, nil
}

// Approve implements the Approve RPC.
func (s *Server) Approve(ctx context.Context, req *rollopsv1.RolloutActionRequest) (*rollopsv1.RolloutActionResponse, error) {
	if req.GetPlanHash() != "" {
		return s.reviewPlan(ctx, req, policy.ApprovalGranted)
	}
	return s.rolloutAction(ctx, req.GetId(), security.PermApprove, func(id rollout.Identity) (rollout.Rollout, error) {
		return s.eng.Approve(ctx, req.GetId(), id)
	})
}

// Reject implements the Reject RPC.
func (s *Server) Reject(ctx context.Context, req *rollopsv1.RolloutActionRequest) (*rollopsv1.RolloutActionResponse, error) {
	if req.GetPlanHash() != "" {
		return s.reviewPlan(ctx, req, policy.ApprovalDenied)
	}
	return s.rolloutAction(ctx, req.GetId(), security.PermApprove, func(id rollout.Identity) (rollout.Rollout, error) {
		return s.eng.Reject(ctx, req.GetId(), id)
	})
}

func (s *Server) reviewPlan(ctx context.Context, req *rollopsv1.RolloutActionRequest, decision policy.ApprovalDecision) (*rollopsv1.RolloutActionResponse, error) {
	if !s.storedPlans {
		return nil, status.Error(codes.Unimplemented, "stored plans are unavailable")
	}
	id, err := identity.ParsePlanID(req.GetId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid plan ID")
	}
	hash, err := digest.Parse(req.GetPlanHash())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid plan hash")
	}
	caller := identityFrom(ctx)
	actor := identity.Principal{ID: caller.Name, Type: identity.PrincipalType(caller.Kind), Claims: map[string]string{}}
	reason := ""
	if decision == policy.ApprovalDenied {
		reason = policy.OperatorRejected
	}
	a, err := s.deploy.RecordApproval(ctx, deploy.ApprovalCommand{
		PlanID: id, Hash: hash, Actor: actor, Decision: decision, Reason: reason,
	}, func(target config.Target) error {
		roles := s.policy.AuthorizingRoles(caller, security.PermApprove, security.Scope{Env: target.Env, TargetRef: target.Ref})
		if len(roles) == 0 {
			return deploy.ErrPolicyRefused
		}
		raw, err := json.Marshal(roles)
		if err == nil {
			actor.Claims["approval_roles"] = string(raw)
		}
		return err
	})
	switch {
	case err == nil:
		return &rollopsv1.RolloutActionResponse{Id: string(a.ID), Phase: string(a.Decision)}, nil
	case errors.Is(err, deploy.ErrPolicyRefused):
		return nil, status.Error(codes.PermissionDenied, "reviewing this plan is forbidden")
	case errors.Is(err, port.ErrNotFound):
		return nil, status.Error(codes.NotFound, "plan or plan input not found")
	case errors.Is(err, engine.ErrTargetBusy):
		return nil, status.Error(codes.Aborted, err.Error())
	case errors.Is(err, deploy.ErrApprovalConflict):
		return nil, status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, deploy.ErrApprovalClosed), errors.Is(err, plan.ErrPlanStale),
		errors.Is(err, plan.ErrPlanExpired), errors.Is(err, plan.ErrPlanTampered):
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	default:
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Error(codes.Internal, "recording the plan review failed")
	}
}

// Promote implements the Promote RPC, gated on the post-deploy checks.
// req.Force overrides a failing gate; the bypass is audited.
func (s *Server) Promote(ctx context.Context, req *rollopsv1.RolloutActionRequest) (*rollopsv1.RolloutActionResponse, error) {
	return s.rolloutAction(ctx, req.GetId(), security.PermPromote, func(by rollout.Identity) (rollout.Rollout, error) {
		return s.eng.Promote(ctx, req.GetId(), by, req.GetForce())
	})
}

// Pause holds an in-flight canary. Authorized as apply, scoped to the target.
func (s *Server) Pause(ctx context.Context, req *rollopsv1.RolloutActionRequest) (*rollopsv1.RolloutActionResponse, error) {
	return s.rolloutAction(ctx, req.GetId(), security.PermApply, func(by rollout.Identity) (rollout.Rollout, error) {
		return s.eng.Pause(ctx, req.GetId(), by)
	})
}

// Resume continues an operator-paused canary. Authorized as apply.
func (s *Server) Resume(ctx context.Context, req *rollopsv1.RolloutActionRequest) (*rollopsv1.RolloutActionResponse, error) {
	return s.rolloutAction(ctx, req.GetId(), security.PermApply, func(by rollout.Identity) (rollout.Rollout, error) {
		return s.eng.Resume(ctx, req.GetId(), by)
	})
}

// Abort stops an in-flight canary and rolls it back. Authorized as apply.
func (s *Server) Abort(ctx context.Context, req *rollopsv1.RolloutActionRequest) (*rollopsv1.RolloutActionResponse, error) {
	return s.rolloutAction(ctx, req.GetId(), security.PermApply, func(by rollout.Identity) (rollout.Rollout, error) {
		return s.eng.Abort(ctx, req.GetId(), by)
	})
}

// Verify implements the Verify RPC: a dry run of the post-deploy gate that
// changes nothing. Authorized as PermPromote, not a read permission — the gates
// really run, and a configured smoke test executes a command on the daemon
// host, so this is not something a view-only caller may trigger.
func (s *Server) Verify(ctx context.Context, req *rollopsv1.RolloutActionRequest) (*rollopsv1.VerifyResponse, error) {
	actor := identityFrom(ctx)
	if req.GetId() == "" {
		return nil, status.Error(codes.InvalidArgument, "id required")
	}
	cur, err := s.eng.Status(ctx, req.GetId())
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	if err := s.policy.Authorize(actor, security.PermPromote, security.Scope{TargetRef: cur.TargetRef}); err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	rep, err := s.eng.Verify(ctx, req.GetId())
	if err != nil {
		// Operational failure (e.g. an unreadable captured descriptor). A failing
		// GATE is not an error — it comes back in the report with ok=false.
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	gates := make([]*rollopsv1.GateResult, 0, len(rep.Gates))
	for _, g := range rep.Gates {
		gates = append(gates, &rollopsv1.GateResult{Gate: g.Gate, Status: g.Status, Detail: g.Detail})
	}
	return &rollopsv1.VerifyResponse{
		Id: rep.RolloutID, Phase: rep.Phase, Target: rep.TargetRef,
		Ok: rep.OK, Reason: rep.Reason, Gates: gates,
	}, nil
}

// rolloutAction is the shared approve/reject/promote flow: validate id, scope
// authorization to the rollout's target, run the engine op, return its outcome.
func (s *Server) rolloutAction(ctx context.Context, id string, perm security.Permission, op func(rollout.Identity) (rollout.Rollout, error)) (*rollopsv1.RolloutActionResponse, error) {
	actor := identityFrom(ctx)
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "id required")
	}
	cur, err := s.eng.Status(ctx, id)
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	if err := s.policy.Authorize(actor, perm, security.Scope{TargetRef: cur.TargetRef}); err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	rl, err := op(actor)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	return &rollopsv1.RolloutActionResponse{Id: rl.ID, Phase: string(rl.Phase), Target: rl.TargetRef, Note: rl.Note}, nil
}

// Freeze implements the Freeze RPC (emergency kill-switch).
func (s *Server) Freeze(ctx context.Context, req *rollopsv1.FreezeRequest) (*rollopsv1.FreezeResponse, error) {
	actor := identityFrom(ctx)
	if s.catalog != nil {
		active := req.GetActive()
		state, err := s.catalog.SetFreeze(catalogapi.WithCaller(ctx, actor),
			&rollopscatalogv1.SetFreezeRequest{Active: &active, Reason: req.GetReason()})
		if err != nil {
			return nil, catalogapi.GRPCError(err)
		}
		return &rollopsv1.FreezeResponse{Active: state.GetActive(), Reason: state.GetReason()}, nil
	}
	if err := s.policy.Authorize(actor, security.PermFreeze, security.Scope{}); err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	active, reason, err := s.eng.Freeze(ctx, req.GetActive(), actor, req.GetReason())
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	return &rollopsv1.FreezeResponse{Active: active, Reason: reason}, nil
}

// FleetStatus implements the FleetStatus RPC (RolloutSet-style prefix rollup).
func (s *Server) FleetStatus(ctx context.Context, req *rollopsv1.FleetStatusRequest) (*rollopsv1.FleetStatusResponse, error) {
	actor := identityFrom(ctx)
	if err := s.policy.Authorize(actor, security.PermStatus, security.Scope{}); err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	rep, err := s.eng.FleetStatus(ctx, req.GetFilter())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	members := make([]*rollopsv1.FleetMember, 0, len(rep.Members))
	for _, m := range rep.Members {
		members = append(members, &rollopsv1.FleetMember{Id: m.ID, Target: m.Target, Phase: string(m.Phase)})
	}
	return &rollopsv1.FleetStatusResponse{
		Name: rep.Name, Total: int32(rep.Total), Promoted: int32(rep.Promoted),
		Active: int32(rep.Active), Degraded: int32(rep.Degraded), Awaiting: int32(rep.Awaiting),
		Members: members,
	}, nil
}

func scopeOf(c *config.Config) security.Scope {
	return security.Scope{Env: c.Spec.Target.Env, TargetRef: c.Spec.Target.Ref}
}
