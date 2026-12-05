// Package mcp exposes the typed rollops.* and legacy rollouts.* tools through
// the daemon. Both tool sets authorize against the shared RBAC policy using the
// authenticated caller. The typed tools use the same service as HTTP and gRPC.
package mcp

import (
	"context"
	"fmt"
	"strings"

	mcpserver "go.klarlabs.de/mcp"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/version"
)

// Tools holds the engine surface and the RBAC policy. The caller identity is not
// a field: it is resolved per request from the context the transport auth hook
// populates (see auth.go), so RBAC authorizes each MCP caller as itself rather
// than as one fixed identity shared by every connection. Tool handlers are
// methods on it.
type Tools struct {
	catalog *catalogapi.Service
	deploy  deploy.DeploymentService
	eng     *engine.Engine
	policy  *security.Policy
}

// NewTools binds the engine and policy. Every handler derives its caller from
// the request context and is fail-closed when none is present.
func NewTools(eng *engine.Engine, policy *security.Policy) *Tools {
	return &Tools{deploy: deploy.DeploymentService{Engine: eng}, eng: eng, policy: policy}
}

// WithCatalog adds typed rollout tools that share the daemon's catalog services.
func (t *Tools) WithCatalog(service *catalogapi.Service) *Tools {
	t.catalog = service
	return t
}

// --- tool I/O ---

// PlanInput is the input to rollouts.plan.
type PlanInput struct {
	Config string `json:"config" jsonschema:"the rollout config YAML"`
}

// PlanOutput is the result of rollouts.plan.
type PlanOutput struct {
	Action         string  `json:"action"`
	Changed        bool    `json:"changed"`
	Summary        string  `json:"summary"`
	RiskScore      float64 `json:"risk_score,omitempty"`
	NeedsApproval  bool    `json:"needs_approval,omitempty"`
	Sensitive      bool    `json:"sensitive,omitempty"`
	RecentFailures int     `json:"recent_failures,omitempty"`
	Reason         string  `json:"reason,omitempty"`
}

// ApplyInput is the input to rollouts.apply.
type ApplyInput struct {
	Config string `json:"config" jsonschema:"the rollout config YAML"`
}

// ApplyOutput is the result of rollouts.apply.
type ApplyOutput struct {
	RolloutID string  `json:"rollout_id"`
	Phase     string  `json:"phase"`
	Target    string  `json:"target"`
	RiskScore float64 `json:"risk_score,omitempty"`
}

// StatusInput is the input to rollouts.status.
type StatusInput struct {
	RolloutID string `json:"rollout_id" jsonschema:"the rollout id to look up"`
}

// StatusOutput is the result of rollouts.status.
type StatusOutput struct {
	RolloutID string  `json:"rollout_id"`
	Phase     string  `json:"phase"`
	Target    string  `json:"target"`
	Note      string  `json:"note,omitempty"`
	RiskScore float64 `json:"risk_score,omitempty"`
	ActorKind string  `json:"actor_kind,omitempty"`
	ActorName string  `json:"actor_name,omitempty"`
}

// RollbackInput is the input to rollouts.rollback.
type RollbackInput struct {
	TargetRef string `json:"target_ref" jsonschema:"the target to roll back to its previous desired state"`
	Force     bool   `json:"force,omitempty" jsonschema:"override the backward-compatibility gate for a non-backwardCompatible migration with no reverse command"`
}

// RollbackOutput is the result of rollouts.rollback.
type RollbackOutput struct {
	RolloutID string `json:"rollout_id"`
	Phase     string `json:"phase"`
	Target    string `json:"target"`
}

// --- handlers ---

// Plan implements rollouts.plan. A RolloutSet expands to N plans; the summary
// lists every generated target.
func (t *Tools) Plan(ctx context.Context, in PlanInput) (PlanOutput, error) {
	id, err := t.caller(ctx)
	if err != nil {
		return PlanOutput{}, err
	}
	if err := config.LoadClusterRegistryEnv(nil); err != nil {
		return PlanOutput{}, err
	}
	docs, err := config.LoadDocuments([]byte(in.Config), "mcp")
	if err != nil {
		return PlanOutput{}, err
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
		if err := t.authz(id, security.PermPlan, d.Config); err != nil {
			return PlanOutput{}, err
		}
		p, err := t.deploy.Plan(ctx, d.Config)
		if err != nil {
			return PlanOutput{}, err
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
	return PlanOutput{
		Action: action, Changed: changed, Summary: summary,
		RiskScore: riskScore, NeedsApproval: needsApproval, Sensitive: sensitive,
		RecentFailures: recentFailures, Reason: reason,
	}, nil
}

// Apply implements rollouts.apply. The agent must have planned first; the engine
// produces a plan here so the plan-before-apply guard holds. RolloutSet apply is
// refused — the daemon watcher owns fan-out.
func (t *Tools) Apply(ctx context.Context, in ApplyInput) (ApplyOutput, error) {
	id, err := t.caller(ctx)
	if err != nil {
		return ApplyOutput{}, err
	}
	data := []byte(in.Config)
	if err := config.RefuseApplyRolloutSet(data); err != nil {
		return ApplyOutput{}, err
	}
	c, err := config.Load(data)
	if err != nil {
		return ApplyOutput{}, err
	}
	if err := t.authz(id, security.PermApply, c); err != nil {
		return ApplyOutput{}, err
	}
	r, err := t.deploy.ApplyConfig(ctx, engine.ApplyRequest{Config: c, Initiator: id})
	if err != nil {
		return ApplyOutput{}, err
	}
	return ApplyOutput{RolloutID: r.ID, Phase: string(r.Phase), Target: r.TargetRef, RiskScore: r.RiskScore}, nil
}

// Status implements rollouts.status.
func (t *Tools) Status(ctx context.Context, in StatusInput) (StatusOutput, error) {
	id, err := t.caller(ctx)
	if err != nil {
		return StatusOutput{}, err
	}
	if err := t.policy.Authorize(id, security.PermStatus, security.Scope{}); err != nil {
		return StatusOutput{}, err
	}
	r, err := t.eng.Status(ctx, in.RolloutID)
	if err != nil {
		return StatusOutput{}, err
	}
	return StatusOutput{
		RolloutID: r.ID, Phase: string(r.Phase), Target: r.TargetRef, Note: r.Note,
		RiskScore: r.RiskScore, ActorKind: r.Initiator.Kind, ActorName: r.Initiator.Name,
	}, nil
}

// ListInput is the input to rollouts.list.
type ListInput struct {
	Limit int `json:"limit,omitempty" jsonschema:"max rollouts to return, newest first; 0 means all"`
}

// ListOutput is the result of rollouts.list.
type ListOutput struct {
	Rollouts []StatusOutput `json:"rollouts"`
}

// List implements rollouts.list. Authorized as status.
func (t *Tools) List(ctx context.Context, in ListInput) (ListOutput, error) {
	id, err := t.caller(ctx)
	if err != nil {
		return ListOutput{}, err
	}
	if err := t.policy.Authorize(id, security.PermStatus, security.Scope{}); err != nil {
		return ListOutput{}, err
	}
	rs, err := t.eng.List(ctx, in.Limit)
	if err != nil {
		return ListOutput{}, err
	}
	out := make([]StatusOutput, 0, len(rs))
	for _, r := range rs {
		out = append(out, StatusOutput{
			RolloutID: r.ID, Phase: string(r.Phase), Target: r.TargetRef, Note: r.Note,
			RiskScore: r.RiskScore, ActorKind: r.Initiator.Kind, ActorName: r.Initiator.Name,
		})
	}
	return ListOutput{Rollouts: out}, nil
}

// HistoryInput is the input to rollouts.history.
type HistoryInput struct {
	TargetRef string `json:"target_ref" jsonschema:"the target whose rollout history to read"`
}

// HistoryRecord is one history row.
type HistoryRecord struct {
	RolloutID string `json:"rollout_id"`
	Target    string `json:"target"`
	Phase     string `json:"phase"`
	Note      string `json:"note,omitempty"`
	ActorKind string `json:"actor_kind,omitempty"`
	ActorName string `json:"actor_name,omitempty"`
	At        string `json:"at,omitempty"`
}

// HistoryOutput is the result of rollouts.history.
type HistoryOutput struct {
	Records []HistoryRecord `json:"records"`
}

// History implements rollouts.history. Authorized as status, scoped to the target.
func (t *Tools) History(ctx context.Context, in HistoryInput) (HistoryOutput, error) {
	id, err := t.caller(ctx)
	if err != nil {
		return HistoryOutput{}, err
	}
	if err := t.policy.Authorize(id, security.PermStatus, security.Scope{TargetRef: in.TargetRef}); err != nil {
		return HistoryOutput{}, err
	}
	recs, err := t.eng.History(ctx, in.TargetRef)
	if err != nil {
		return HistoryOutput{}, err
	}
	out := make([]HistoryRecord, 0, len(recs))
	for _, rec := range recs {
		out = append(out, HistoryRecord{
			RolloutID: rec.RolloutID,
			Target:    rec.TargetRef,
			Phase:     string(rec.Phase),
			Note:      rec.Note,
			ActorKind: rec.Initiator.Kind,
			ActorName: rec.Initiator.Name,
			At:        rec.At.UTC().Format("2006-01-02T15:04:05Z"),
		})
	}
	return HistoryOutput{Records: out}, nil
}

// DriftInput is the input to rollouts.drift (no fields; fleet-wide read).
type DriftInput struct{}

// DriftItemOut is one target's desired-vs-observed row.
type DriftItemOut struct {
	Target   string `json:"target"`
	Phase    string `json:"phase"`
	Desired  string `json:"desired,omitempty"`
	Observed string `json:"observed,omitempty"`
	Drifted  bool   `json:"drifted"`
}

// DriftOutput is the result of rollouts.drift.
type DriftOutput struct {
	Items []DriftItemOut `json:"items"`
}

// Drift implements rollouts.drift. Authorized as status.
func (t *Tools) Drift(ctx context.Context, _ DriftInput) (DriftOutput, error) {
	id, err := t.caller(ctx)
	if err != nil {
		return DriftOutput{}, err
	}
	if err := t.policy.Authorize(id, security.PermStatus, security.Scope{}); err != nil {
		return DriftOutput{}, err
	}
	items, err := t.eng.DriftReport(ctx)
	if err != nil {
		return DriftOutput{}, err
	}
	out := make([]DriftItemOut, 0, len(items))
	for _, it := range items {
		out = append(out, DriftItemOut{
			Target:   it.TargetRef,
			Phase:    string(it.Phase),
			Desired:  it.Desired,
			Observed: it.Observed,
			Drifted:  it.Drifted,
		})
	}
	return DriftOutput{Items: out}, nil
}

// FleetInput is the input to rollouts.fleet.
type FleetInput struct {
	Filter string `json:"filter" jsonschema:"RolloutSet-style set name (web) or prefix (web@)"`
}

// FleetMemberOut is one target's latest phase in a fleet rollup.
type FleetMemberOut struct {
	ID     string `json:"id"`
	Target string `json:"target"`
	Phase  string `json:"phase"`
}

// FleetOutput is the result of rollouts.fleet.
type FleetOutput struct {
	Name     string           `json:"name"`
	Total    int              `json:"total"`
	Promoted int              `json:"promoted"`
	Active   int              `json:"active"`
	Degraded int              `json:"degraded"`
	Awaiting int              `json:"awaiting"`
	Members  []FleetMemberOut `json:"members"`
}

// Fleet implements rollouts.fleet. Authorized as status.
func (t *Tools) Fleet(ctx context.Context, in FleetInput) (FleetOutput, error) {
	id, err := t.caller(ctx)
	if err != nil {
		return FleetOutput{}, err
	}
	if err := t.policy.Authorize(id, security.PermStatus, security.Scope{}); err != nil {
		return FleetOutput{}, err
	}
	rep, err := t.eng.FleetStatus(ctx, in.Filter)
	if err != nil {
		return FleetOutput{}, err
	}
	members := make([]FleetMemberOut, 0, len(rep.Members))
	for _, m := range rep.Members {
		members = append(members, FleetMemberOut{ID: m.ID, Target: m.Target, Phase: string(m.Phase)})
	}
	return FleetOutput{
		Name: rep.Name, Total: rep.Total, Promoted: rep.Promoted,
		Active: rep.Active, Degraded: rep.Degraded, Awaiting: rep.Awaiting,
		Members: members,
	}, nil
}

// Rollback implements rollouts.rollback.
func (t *Tools) Rollback(ctx context.Context, in RollbackInput) (RollbackOutput, error) {
	id, err := t.caller(ctx)
	if err != nil {
		return RollbackOutput{}, err
	}
	if err := t.policy.Authorize(id, security.PermRollback, security.Scope{TargetRef: in.TargetRef}); err != nil {
		return RollbackOutput{}, err
	}
	r, err := t.eng.RollbackLastBy(ctx, in.TargetRef, in.Force, id)
	if err != nil {
		return RollbackOutput{}, err
	}
	return RollbackOutput{RolloutID: r.ID, Phase: string(r.Phase), Target: r.TargetRef}, nil
}

func (t *Tools) authz(id rollout.Identity, perm security.Permission, c *config.Config) error {
	return t.policy.Authorize(id, perm, security.Scope{Env: c.Spec.Target.Env, TargetRef: c.Spec.Target.Ref})
}

// ActionInput identifies a rollout by id for approve/reject/promote.
type ActionInput struct {
	RolloutID string `json:"rollout_id" jsonschema:"the rollout id to act on"`
}

// ActionOutput is the result of approve/reject/promote.
type ActionOutput struct {
	RolloutID string `json:"rollout_id"`
	Phase     string `json:"phase"`
	Target    string `json:"target"`
	Note      string `json:"note,omitempty"`
}

// Approve implements rollouts.approve.
func (t *Tools) Approve(ctx context.Context, in ActionInput) (ActionOutput, error) {
	return t.action(ctx, in.RolloutID, security.PermApprove, func(rid string, by rollout.Identity) (rollout.Rollout, error) {
		return t.eng.Approve(ctx, rid, by)
	})
}

// Reject implements rollouts.reject.
func (t *Tools) Reject(ctx context.Context, in ActionInput) (ActionOutput, error) {
	return t.action(ctx, in.RolloutID, security.PermApprove, func(rid string, by rollout.Identity) (rollout.Rollout, error) {
		return t.eng.Reject(ctx, rid, by)
	})
}

// PromoteInput identifies a rollout to promote, with the gate override.
type PromoteInput struct {
	RolloutID string `json:"rollout_id" jsonschema:"the rollout id to promote"`
	Force     bool   `json:"force,omitempty" jsonschema:"override the post-deploy gates (health, smoke, metric analysis) and promote anyway; the bypass is audited"`
}

// Promote implements rollouts.promote, gated on the post-deploy checks. Prefer
// rollouts.verify first to see which gate would fail; force only when the gate
// itself is known to be wrong.
func (t *Tools) Promote(ctx context.Context, in PromoteInput) (ActionOutput, error) {
	return t.action(ctx, in.RolloutID, security.PermPromote, func(rid string, by rollout.Identity) (rollout.Rollout, error) {
		return t.eng.Promote(ctx, rid, by, in.Force)
	})
}

// Pause implements rollouts.pause. Authorized as apply: holding a canary is
// a deploy-control action, not a distinct permission.
func (t *Tools) Pause(ctx context.Context, in ActionInput) (ActionOutput, error) {
	return t.action(ctx, in.RolloutID, security.PermApply, func(rid string, by rollout.Identity) (rollout.Rollout, error) {
		return t.eng.Pause(ctx, rid, by)
	})
}

// Resume implements rollouts.resume. Authorized as apply.
func (t *Tools) Resume(ctx context.Context, in ActionInput) (ActionOutput, error) {
	return t.action(ctx, in.RolloutID, security.PermApply, func(rid string, by rollout.Identity) (rollout.Rollout, error) {
		return t.eng.Resume(ctx, rid, by)
	})
}

// Abort implements rollouts.abort. Authorized as apply; abort rolls the canary back.
func (t *Tools) Abort(ctx context.Context, in ActionInput) (ActionOutput, error) {
	return t.action(ctx, in.RolloutID, security.PermApply, func(rid string, by rollout.Identity) (rollout.Rollout, error) {
		return t.eng.Abort(ctx, rid, by)
	})
}

// GateOutput is one post-deploy gate's outcome in a dry-run verification.
type GateOutput struct {
	Gate   string `json:"gate"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// VerifyOutput is the result of rollouts.verify: every gate, and whether the
// rollout would pass. Nothing was changed to produce it.
type VerifyOutput struct {
	RolloutID string       `json:"rollout_id"`
	Phase     string       `json:"phase"`
	Target    string       `json:"target"`
	OK        bool         `json:"ok"`
	Reason    string       `json:"reason,omitempty"`
	Gates     []GateOutput `json:"gates"`
}

// Verify implements rollouts.verify: a dry run of the post-deploy gate. It
// changes nothing, so an agent can check "would this promote?" before calling
// rollouts.promote. Authorized as PermPromote rather than a read permission
// because the gates really run — a configured smoke test executes a command on
// the daemon host. A failing gate returns ok=false, not an error.
func (t *Tools) Verify(ctx context.Context, in ActionInput) (VerifyOutput, error) {
	id, err := t.caller(ctx)
	if err != nil {
		return VerifyOutput{}, err
	}
	cur, err := t.eng.Status(ctx, in.RolloutID)
	if err != nil {
		return VerifyOutput{}, err
	}
	if err := t.policy.Authorize(id, security.PermPromote, security.Scope{TargetRef: cur.TargetRef}); err != nil {
		return VerifyOutput{}, err
	}
	rep, err := t.eng.Verify(ctx, in.RolloutID)
	if err != nil {
		return VerifyOutput{}, err
	}
	gates := make([]GateOutput, 0, len(rep.Gates))
	for _, g := range rep.Gates {
		gates = append(gates, GateOutput{Gate: g.Gate, Status: g.Status, Detail: g.Detail})
	}
	return VerifyOutput{
		RolloutID: rep.RolloutID, Phase: rep.Phase, Target: rep.TargetRef,
		OK: rep.OK, Reason: rep.Reason, Gates: gates,
	}, nil
}

// FreezeInput toggles the emergency kill-switch.
type FreezeInput struct {
	Active bool   `json:"active" jsonschema:"true engages the freeze (blocks all applies), false lifts it"`
	Reason string `json:"reason,omitempty" jsonschema:"recorded when engaging"`
}

// FreezeOutput is the resulting freeze state.
type FreezeOutput struct {
	Active bool   `json:"active"`
	Reason string `json:"reason,omitempty"`
}

// Freeze implements rollouts.freeze.
func (t *Tools) Freeze(ctx context.Context, in FreezeInput) (FreezeOutput, error) {
	id, err := t.caller(ctx)
	if err != nil {
		return FreezeOutput{}, err
	}
	if t.catalog != nil {
		state, err := t.catalog.SetFreeze(catalogapi.WithCaller(ctx, id),
			&pb.SetFreezeRequest{Active: &in.Active, Reason: in.Reason})
		if err != nil {
			return FreezeOutput{}, err
		}
		return FreezeOutput{Active: state.GetActive(), Reason: state.GetReason()}, nil
	}
	if err := t.policy.Authorize(id, security.PermFreeze, security.Scope{}); err != nil {
		return FreezeOutput{}, err
	}
	active, reason, err := t.eng.Freeze(ctx, in.Active, id, in.Reason)
	if err != nil {
		return FreezeOutput{}, err
	}
	return FreezeOutput{Active: active, Reason: reason}, nil
}

// action is the shared approve/reject/promote flow: resolve the caller
// (fail-closed), scope authorization to the rollout's target, run the engine op
// as that caller, return its outcome.
func (t *Tools) action(ctx context.Context, rolloutID string, perm security.Permission, op func(string, rollout.Identity) (rollout.Rollout, error)) (ActionOutput, error) {
	id, err := t.caller(ctx)
	if err != nil {
		return ActionOutput{}, err
	}
	cur, err := t.eng.Status(ctx, rolloutID)
	if err != nil {
		return ActionOutput{}, err
	}
	if err := t.policy.Authorize(id, perm, security.Scope{TargetRef: cur.TargetRef}); err != nil {
		return ActionOutput{}, err
	}
	r, err := op(rolloutID, id)
	if err != nil {
		return ActionOutput{}, err
	}
	return ActionOutput{RolloutID: r.ID, Phase: string(r.Phase), Target: r.TargetRef, Note: r.Note}, nil
}

// NewServer builds an MCP server with the rollout tools registered. The daemon
// serves it over the MCP listener (embedded); there is no standalone binary.
func NewServer(t *Tools) *mcpserver.Server {
	srv := mcpserver.NewServer(mcpserver.ServerInfo{
		Name:         "rollops",
		Version:      version.Version,
		Capabilities: mcpserver.Capabilities{Tools: true},
	})
	Register(srv, t)
	return srv
}

// Register wires the rollout tools onto an existing server (1:1 with engine ops).
func Register(srv *mcpserver.Server, t *Tools) {
	srv.Tool("rollouts.plan").Description("Show what an apply would change for a rollout config").Handler(t.Plan)
	srv.Tool("rollouts.apply").Description("Deploy desired state from a rollout config").Handler(t.Apply)
	srv.Tool("rollouts.rollback").Description("Roll back a target to its previous desired state").Handler(t.Rollback)
	srv.Tool("rollouts.approve").Description("Approve a rollout awaiting approval (deploys it)").Handler(t.Approve)
	srv.Tool("rollouts.reject").Description("Reject a rollout awaiting approval").Handler(t.Reject)
	srv.Tool("rollouts.promote").Description("Promote a rollout past its post-deploy gate (health, smoke, metric analysis). Set force to override a failing gate").Handler(t.Promote)
	srv.Tool("rollouts.pause").Description("Hold an in-flight canary at its current step. Authorized as rollouts.apply").Handler(t.Pause)
	srv.Tool("rollouts.resume").Description("Continue an operator-paused canary. Authorized as rollouts.apply").Handler(t.Resume)
	srv.Tool("rollouts.abort").Description("Stop an in-flight canary and roll it back. Authorized as rollouts.apply").Handler(t.Abort)
	srv.Tool("rollouts.verify").Description("Dry-run a rollout's post-deploy gate (health, smoke, metric analysis) and report each one. Changes nothing — use before rollouts.promote").Handler(t.Verify)
	srv.Tool("rollouts.freeze").Description("Engage or lift the emergency freeze that blocks all applies").Handler(t.Freeze)
	srv.Tool("rollouts.status").Description("Get the current state of a rollout by id").Handler(t.Status)
	srv.Tool("rollouts.list").Description("List recent rollouts, newest first").Handler(t.List)
	srv.Tool("rollouts.history").Description("Read rollout history for a target").Handler(t.History)
	srv.Tool("rollouts.drift").Description("Report desired-vs-observed drift for every target").Handler(t.Drift)
	srv.Tool("rollouts.fleet").Description("Aggregate latest phases for a RolloutSet-style prefix (e.g. web or web@)").Handler(t.Fleet)
	if t.catalog != nil {
		registerCatalog(srv, t.catalog)
	}
}
