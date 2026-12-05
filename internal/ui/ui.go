// Package ui is the Rollops web console: a Vue 3 single-page app (embedded,
// self-contained — no Node build, no CDN) over a small JSON API. It shows live
// rollout state, per-target drift, an expandable resource tree, the desired→live
// diff, and history, and lets an operator approve/reject/pause/resume/abort/
// rollback/sync — all interactive, no page reloads.
package ui

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// maxBodyBytes bounds a UI request body, mirroring the REST API, so a malicious
// or buggy client can't force unbounded memory growth on a mutating call.
const maxBodyBytes = 1 << 20

//go:embed assets/*
var assetsFS embed.FS

// Backend is the engine surface the console needs. *engine.Engine satisfies it.
type Backend interface {
	List(ctx context.Context, limit int) ([]rollout.Rollout, error)
	DriftReport(ctx context.Context) ([]engine.DriftItem, error)
	Diff(ctx context.Context, rolloutID string) (string, error)
	Resources(ctx context.Context, rolloutID string) ([]targetv1.Resource, error)
	Approve(ctx context.Context, id string, by rollout.Identity) (rollout.Rollout, error)
	Reject(ctx context.Context, id string, by rollout.Identity) (rollout.Rollout, error)
	Promote(ctx context.Context, id string, by rollout.Identity, force bool) (rollout.Rollout, error)
	Pause(ctx context.Context, id string, by rollout.Identity) (rollout.Rollout, error)
	Resume(ctx context.Context, id string, by rollout.Identity) (rollout.Rollout, error)
	Abort(ctx context.Context, id string, by rollout.Identity) (rollout.Rollout, error)
	RollbackLastBy(ctx context.Context, targetRef string, force bool, actor rollout.Identity) (rollout.Rollout, error)
	FreezeStatus(context.Context) (active bool, reason string, err error)
}

type deploymentCommands interface {
	GetPlan(context.Context, *pb.GetPlanRequest) (*pb.Plan, error)
	ReviewPlan(context.Context, *pb.ReviewPlanRequest) (*pb.Approval, error)
	GetDeployment(context.Context, *pb.GetDeploymentRequest) (*pb.Deployment, error)
	VerifyDeployment(context.Context, *pb.VerifyDeploymentRequest) (*pb.VerifyDeploymentResponse, error)
	TargetActivity(context.Context, string) ([]*pb.TargetHistoryRecord, error)
	ListPendingSchedules(context.Context) ([]catalog.PendingSchedule, error)
	SetFreeze(context.Context, *pb.SetFreezeRequest) (*pb.FreezeState, error)
	RollbackDeployment(context.Context, *pb.RollbackDeploymentRequest) (*pb.Deployment, error)
	PromoteDeployment(context.Context, *pb.PromoteDeploymentRequest) (*pb.Deployment, error)
	CancelDeployment(context.Context, *pb.CancelDeploymentRequest) (*pb.Deployment, error)
	PauseDeployment(context.Context, *pb.PauseDeploymentRequest) (*pb.Deployment, error)
	ResumeDeployment(context.Context, *pb.ResumeDeploymentRequest) (*pb.Deployment, error)
}

// Server serves the SPA and the JSON API.
type Server struct {
	be Backend
	// actor is retained only for backward compatibility with New's signature; it
	// is NOT used for authorization or audit attribution. Every mutating handler
	// acts as the per-request authenticated identity (see WithIdentity) so the
	// audit trail records the real principal, not a static "admin".
	actor   rollout.Identity
	policy  *security.Policy
	catalog deploymentCommands
	sync    func(context.Context) error
	static  http.Handler
}

// Option configures the Server.
type Option func(*Server)

// WithSync enables the "Sync now" action: an on-demand reconcile of the watched
// repos (the daemon wires this to the reconcile watcher).
func WithSync(fn func(context.Context) error) Option {
	return func(s *Server) { s.sync = fn }
}

// WithPolicy wires the RBAC policy the console enforces on every state-changing
// action — the same *security.Policy the REST API uses. When no policy is set,
// mutating handlers fail closed (deny) rather than acting as an unchecked admin.
func WithPolicy(p *security.Policy) Option {
	return func(s *Server) { s.policy = p }
}

// WithCatalog uses the catalog for reviewed schedules and typed deployment commands.
func WithCatalog(service deploymentCommands) Option {
	return func(s *Server) { s.catalog = service }
}

// New builds the console server.
func New(be Backend, actor rollout.Identity, opts ...Option) *Server {
	sub, _ := fs.Sub(assetsFS, "assets")
	s := &Server{be: be, actor: actor, static: http.StripPrefix("/ui/", http.FileServerFS(sub))}
	for _, o := range opts {
		o(s)
	}
	return s
}

// identityCtxKey scopes the per-request authenticated identity in the context.
type identityCtxKey struct{}

// WithIdentity returns a context carrying the authenticated identity for a UI
// request. The daemon's auth middleware sets it (with IdP groups for RBAC) after
// verifying the caller; mutating handlers read it back via identityFrom.
func WithIdentity(ctx context.Context, id rollout.Identity) context.Context {
	return context.WithValue(ctx, identityCtxKey{}, id)
}

// identityFrom returns the authenticated identity attached by WithIdentity.
func identityFrom(ctx context.Context) (rollout.Identity, bool) {
	id, ok := ctx.Value(identityCtxKey{}).(rollout.Identity)
	return id, ok
}

// authorize enforces RBAC for a mutating console action. It fails closed: with
// no policy configured, every mutating action is denied rather than run as an
// unchecked admin.
func (s *Server) authorize(id rollout.Identity, perm security.Permission, scope security.Scope) error {
	if s.policy == nil {
		return errors.New("ui: no authorization policy configured")
	}
	return s.policy.Authorize(id, perm, scope)
}

// rolloutByID resolves a rollout's current target from its ID so an action can
// be scoped to that target, mirroring the REST API's per-target authorization.
func (s *Server) rolloutByID(ctx context.Context, id string) (rollout.Rollout, bool) {
	rollouts, err := s.be.List(ctx, 200)
	if err != nil {
		return rollout.Rollout{}, false
	}
	for i := range rollouts {
		if rollouts[i].ID == id {
			return rollouts[i], true
		}
	}
	return rollout.Rollout{}, false
}

// Handler returns the routed console handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ui", s.index)
	mux.HandleFunc("GET /ui/", s.index)
	mux.HandleFunc("GET /ui/app.js", s.asset)
	mux.HandleFunc("GET /ui/api/dashboard", s.apiDashboard)
	mux.HandleFunc("GET /ui/api/target", s.apiTarget)
	mux.HandleFunc("GET /ui/api/plans/{id}", s.apiPlan)
	mux.HandleFunc("POST /ui/api/plans/{id}/review", s.apiPlanReview)
	mux.HandleFunc("POST /ui/api/deployments/{id}/verify", s.apiVerifyDeployment)
	mux.HandleFunc("POST /ui/api/approve", s.apiApprove)
	mux.HandleFunc("POST /ui/api/reject", s.apiReject)
	mux.HandleFunc("POST /ui/api/promote", s.apiPromote)
	mux.HandleFunc("POST /ui/api/pause", s.apiPause)
	mux.HandleFunc("POST /ui/api/resume", s.apiResume)
	mux.HandleFunc("POST /ui/api/abort", s.apiAbort)
	mux.HandleFunc("POST /ui/api/cancel", s.apiCancel)
	mux.HandleFunc("POST /ui/api/freeze", s.apiFreeze)
	mux.HandleFunc("POST /ui/api/rollback", s.apiRollback)
	mux.HandleFunc("POST /ui/api/sync", s.apiSync)
	return securityHeaders(mux)
}

// securityHeaders sets a tight policy for the console. The bundle is self-hosted
// (no CDN, no inline <script>), so script-src can stay 'self'; Vue's :style
// bindings and the <style> block require 'unsafe-inline' for styles only.
func securityHeaders(next http.Handler) http.Handler {
	const csp = "default-src 'self'; style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data:; object-src 'none'; base-uri 'self'; frame-ancestors 'none'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		// The bundle is embedded in the binary and changes with every release;
		// no-cache forces revalidation so an upgraded daemon never serves a UI
		// driven by a stale cached bundle.
		h.Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) index(w http.ResponseWriter, _ *http.Request) {
	b, err := assetsFS.ReadFile("assets/index.html")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(b)
}

func (s *Server) asset(w http.ResponseWriter, r *http.Request) { s.static.ServeHTTP(w, r) }

// --- JSON API ---

type driftJSON struct {
	Target   string `json:"target"`
	Phase    string `json:"phase"`
	Desired  string `json:"desired"`
	Observed string `json:"observed"`
	Drifted  bool   `json:"drifted"`
}

type rolloutJSON struct {
	ID         string  `json:"id"`
	Target     string  `json:"target"`
	Phase      string  `json:"phase"`
	Strategy   string  `json:"strategy"`
	By         string  `json:"by"`
	ByKind     string  `json:"byKind"`     // human | agent | ci
	Risk       float64 `json:"risk"`       // blast-radius score from the risk gate, 0 when ungated
	At         string  `json:"at"`         // last transition, RFC 3339
	StepIndex  int     `json:"stepIndex"`  // progressive step passed (1-based, 0 = not stepping)
	StepTotal  int     `json:"stepTotal"`  // total steps in the strategy plan
	StepWeight int     `json:"stepWeight"` // traffic % of the current step
}

type pendingScheduleJSON struct {
	ID           string `json:"id"`
	Target       string `json:"target"`
	ScheduledFor string `json:"scheduledFor"`
	CanCancel    bool   `json:"canCancel"`
}

type dashboardJSON struct {
	Schedules    []pendingScheduleJSON `json:"schedules"`
	Counts       map[string]int        `json:"counts"`
	Drift        []driftJSON           `json:"drift"`
	Rollouts     []rolloutJSON         `json:"rollouts"`
	CanSync      bool                  `json:"canSync"`
	Frozen       bool                  `json:"frozen"`
	FreezeReason string                `json:"freezeReason,omitempty"`
}

func (s *Server) apiDashboard(w http.ResponseWriter, r *http.Request) {
	actor, ok := identityFrom(r.Context())
	if !ok || actor.Name == "" || actor.Kind == "" {
		writeErr(w, http.StatusUnauthorized, "authentication required")
		return
	}
	ctx := catalog.WithCaller(r.Context(), actor)
	const recentLimit = 100
	rollouts, err := s.be.List(ctx, 0)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load deployments")
		return
	}
	type deploymentKey struct{ id, ref string }
	visibility := make(map[deploymentKey]bool)
	canRead := func(id, ref string) bool {
		key := deploymentKey{id, ref}
		allowed, known := visibility[key]
		if !known {
			allowed = s.authorizeDeploymentStatus(ctx, actor, id, ref) == nil
			visibility[key] = allowed
		}
		return allowed
	}
	counts := map[string]int{}
	rs := make([]rolloutJSON, 0, min(len(rollouts), recentLimit))
	for _, rl := range rollouts {
		if len(rs) == recentLimit {
			break
		}
		if !canRead(rl.ID, rl.TargetRef) {
			continue
		}
		counts[string(rl.Phase)]++
		rs = append(rs, rolloutJSON{
			ID: deploymentDisplayID(rl.ID), Target: rl.TargetRef, Phase: string(rl.Phase), Strategy: string(rl.Strategy),
			By: rl.Initiator.Kind + "/" + rl.Initiator.Name, ByKind: rl.Initiator.Kind,
			Risk: rl.RiskScore, At: rl.UpdatedAt.UTC().Format(time.RFC3339),
			StepIndex: rl.StepIndex, StepTotal: rl.StepTotal, StepWeight: rl.StepWeight,
		})
	}
	drift, _ := s.be.DriftReport(ctx)
	dj := make([]driftJSON, 0, len(drift))
	for _, d := range drift {
		if !canRead(d.RolloutID, d.TargetRef) {
			continue
		}
		dj = append(dj, driftJSON{Target: d.TargetRef, Phase: string(d.Phase), Desired: d.Desired, Observed: d.Observed, Drifted: d.Drifted})
	}
	schedules, err := s.pendingSchedules(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load scheduled deployments")
		return
	}
	frozen, freezeReason, err := s.be.FreezeStatus(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load emergency freeze state")
		return
	}
	writeJSON(w, http.StatusOK, dashboardJSON{Schedules: schedules, Counts: counts, Drift: dj, Rollouts: rs, CanSync: s.sync != nil, Frozen: frozen, FreezeReason: freezeReason})
}

func (s *Server) pendingSchedules(ctx context.Context) ([]pendingScheduleJSON, error) {
	out := []pendingScheduleJSON{}
	actor, ok := identityFrom(ctx)
	if !ok || s.catalog == nil {
		return out, nil
	}
	schedules, err := s.catalog.ListPendingSchedules(catalog.WithCaller(ctx, actor))
	if err != nil {
		return nil, err
	}
	for _, queued := range schedules {
		out = append(out, pendingScheduleJSON{
			ID: string(queued.DeploymentID), Target: queued.TargetRef,
			ScheduledFor: queued.ScheduledFor.UTC().Format(time.RFC3339Nano), CanCancel: queued.CanCancel,
		})
	}
	return out, nil
}

// apiFreeze toggles the emergency kill-switch from the console.
func (s *Server) apiFreeze(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Active *bool  `json:"active"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	if s.catalog == nil {
		writeErr(w, http.StatusNotImplemented, "freeze unavailable")
		return
	}
	if _, err := s.catalog.SetFreeze(catalog.WithCaller(r.Context(), id),
		&pb.SetFreezeRequest{Active: body.Active, Reason: body.Reason}); err != nil {
		code, message := catalog.HTTPErrorDetails(err)
		writeErr(w, code, message)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type resourceJSON struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Status    string `json:"status"`
	Parent    string `json:"parent"`
}

type historyJSON struct {
	At      string `json:"at"` // RFC 3339; the client renders relative time
	Phase   string `json:"phase"`
	Rollout string `json:"rollout"`
	By      string `json:"by"`
	ByKind  string `json:"byKind"`
}

type targetJSON struct {
	Ref     string `json:"ref"`
	Rollout struct {
		ID         string  `json:"id"`
		Phase      string  `json:"phase"`
		Strategy   string  `json:"strategy"`
		Desired    string  `json:"desired"`
		Risk       float64 `json:"risk"`
		At         string  `json:"at"` // last transition, RFC 3339
		StepIndex  int     `json:"stepIndex"`
		StepTotal  int     `json:"stepTotal"`
		StepWeight int     `json:"stepWeight"`
	} `json:"rollout"`
	Diff      string         `json:"diff"`
	DiffNote  string         `json:"diffNote"`
	Resources []resourceJSON `json:"resources"`
	History   []historyJSON  `json:"history"`
	Awaiting  bool           `json:"awaiting"`
	Drifted   bool           `json:"drifted"`
	CanSync   bool           `json:"canSync"`
}

func (s *Server) apiTarget(w http.ResponseWriter, r *http.Request) {
	ref := r.URL.Query().Get("ref")
	if ref == "" {
		writeErr(w, http.StatusBadRequest, "ref required")
		return
	}
	actor, ok := identityFrom(r.Context())
	if !ok || actor.Name == "" || actor.Kind == "" {
		writeErr(w, http.StatusUnauthorized, "authentication required")
		return
	}
	ctx := catalog.WithCaller(r.Context(), actor)
	rollouts, err := s.be.List(r.Context(), 200)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var latest *rollout.Rollout
	for i := range rollouts {
		if rollouts[i].TargetRef == ref {
			latest = &rollouts[i]
			break
		}
	}
	if latest == nil {
		writeErr(w, http.StatusNotFound, "no rollouts for target")
		return
	}
	if err := s.authorizeDeploymentStatus(ctx, actor, latest.ID, latest.TargetRef); err != nil {
		code, message := catalog.HTTPErrorDetails(err)
		writeErr(w, code, message)
		return
	}
	history, err := s.targetActivity(ctx, ref)
	if err != nil {
		code, message := catalog.HTTPErrorDetails(err)
		writeErr(w, code, message)
		return
	}
	out := targetJSON{History: history}
	out.Ref = ref
	out.Rollout.ID = deploymentDisplayID(latest.ID)
	out.Rollout.Phase = string(latest.Phase)
	out.Rollout.Strategy = string(latest.Strategy)
	out.Rollout.Desired = latest.Desired.Checksum
	out.Rollout.Risk = latest.RiskScore
	out.Rollout.At = latest.UpdatedAt.UTC().Format(time.RFC3339)
	out.Rollout.StepIndex = latest.StepIndex
	out.Rollout.StepTotal = latest.StepTotal
	out.Rollout.StepWeight = latest.StepWeight
	out.Awaiting = latest.Phase == rollout.PhaseAwaitingApproval
	out.CanSync = s.sync != nil
	// Sync status is the authoritative drift signal (desired vs observed
	// checksum), the same source the dashboard uses — never inferred from the
	// diff text, which may carry a human "no changes" message.
	if drift, derr := s.be.DriftReport(r.Context()); derr == nil {
		for _, d := range drift {
			if d.TargetRef == ref && d.RolloutID == latest.ID {
				out.Drifted = d.Drifted
				break
			}
		}
	}

	if diff, derr := s.be.Diff(r.Context(), latest.ID); derr != nil {
		if errors.Is(derr, engine.ErrUnsupported) {
			out.DiffNote = "this target type does not support diff"
		} else {
			out.DiffNote = derr.Error()
		}
	} else {
		out.Diff = diff
	}
	if res, rerr := s.be.Resources(r.Context(), latest.ID); rerr == nil {
		for _, rsrc := range res {
			out.Resources = append(out.Resources, resourceJSON{Kind: rsrc.Kind, Name: rsrc.Name, Namespace: rsrc.Namespace, Status: rsrc.Status, Parent: rsrc.Parent})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) targetActivity(ctx context.Context, ref string) ([]historyJSON, error) {
	if s.catalog == nil {
		return nil, nil
	}
	records, err := s.catalog.TargetActivity(ctx, ref)
	if err != nil {
		return nil, err
	}
	history := make([]historyJSON, 0, len(records))
	for _, rec := range records {
		id := rec.GetDeploymentId()
		if id == "" {
			id = rec.GetRolloutId()
		}
		principal := rec.GetActor()
		kind := strings.ToLower(strings.TrimPrefix(principal.GetType().String(), "PRINCIPAL_TYPE_"))
		history = append(history, historyJSON{At: rec.GetAt().AsTime().UTC().Format(time.RFC3339Nano),
			Phase: rec.GetPhase(), Rollout: id, By: kind + "/" + principal.GetId(), ByKind: kind})
	}
	return history, nil
}

func deploymentDisplayID(rolloutID string) string {
	if id, err := identity.DeploymentIDForPlan(identity.PlanID(rolloutID)); err == nil {
		return string(id)
	}
	return rolloutID
}

func (s *Server) authorizeDeploymentStatus(ctx context.Context, actor rollout.Identity, rolloutID, ref string) error {
	id, err := identity.DeploymentIDForPlan(identity.PlanID(rolloutID))
	if err == nil {
		if s.catalog == nil {
			return errors.New("deployment catalog unavailable")
		}
		_, err := s.catalog.GetDeployment(ctx, &pb.GetDeploymentRequest{Id: string(id)})
		return err
	}
	return s.authorize(actor, security.PermStatus, security.Scope{TargetRef: ref})
}

func (s *Server) apiApprove(w http.ResponseWriter, r *http.Request) {
	s.actByID(w, r, security.PermApprove, s.be.Approve, nil)
}
func (s *Server) apiReject(w http.ResponseWriter, r *http.Request) {
	s.actByID(w, r, security.PermApprove, s.be.Reject, nil)
}

func (s *Server) apiPromote(w http.ResponseWriter, r *http.Request) {
	s.actByID(w, r, security.PermPromote, func(ctx context.Context, id string, actor rollout.Identity) (rollout.Rollout, error) {
		return s.be.Promote(ctx, id, actor, false)
	}, func(ctx context.Context, id, reason string) error {
		_, err := s.catalog.PromoteDeployment(ctx, &pb.PromoteDeploymentRequest{DeploymentId: id, Reason: reason})
		return err
	})
}

func (s *Server) apiPause(w http.ResponseWriter, r *http.Request) {
	s.actByID(w, r, security.PermApply, s.be.Pause, func(ctx context.Context, id, reason string) error {
		_, err := s.catalog.PauseDeployment(ctx, &pb.PauseDeploymentRequest{DeploymentId: id, Reason: reason})
		return err
	})
}
func (s *Server) apiResume(w http.ResponseWriter, r *http.Request) {
	s.actByID(w, r, security.PermApply, s.be.Resume, func(ctx context.Context, id, reason string) error {
		_, err := s.catalog.ResumeDeployment(ctx, &pb.ResumeDeploymentRequest{DeploymentId: id, Reason: reason})
		return err
	})
}
func (s *Server) apiAbort(w http.ResponseWriter, r *http.Request) {
	s.actByID(w, r, security.PermApply, s.be.Abort, nil)
}
func (s *Server) apiCancel(w http.ResponseWriter, r *http.Request) {
	s.actByID(w, r, security.PermApply, nil, func(ctx context.Context, id, reason string) error {
		_, err := s.catalog.CancelDeployment(ctx, &pb.CancelDeploymentRequest{DeploymentId: id, Reason: reason})
		return err
	})
}

// actByID routes typed deployment commands to the catalog before looking up
// rollout-level scope for older commands.
func (s *Server) actByID(w http.ResponseWriter, r *http.Request, perm security.Permission,
	fn func(context.Context, string, rollout.Identity) (rollout.Rollout, error), typed func(context.Context, string, string) error) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		ID     string `json:"id"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes)).Decode(&body); err != nil || body.ID == "" {
		writeErr(w, http.StatusBadRequest, "id required")
		return
	}
	if typed != nil {
		planID, err := identity.ParsePlanID(body.ID)
		if err != nil {
			planID, err = identity.PlanIDForDeployment(identity.DeploymentID(body.ID))
		}
		if err == nil {
			s.runDeploymentCommand(w, r, planID, id, func(ctx context.Context, id string) error {
				return typed(ctx, id, body.Reason)
			})
			return
		}
	}
	if fn == nil {
		writeErr(w, http.StatusBadRequest, "deployment id required")
		return
	}
	rl, found := s.rolloutByID(r.Context(), body.ID)
	if !found {
		writeErr(w, http.StatusNotFound, "rollout not found")
		return
	}
	if err := s.authorize(id, perm, security.Scope{TargetRef: rl.TargetRef}); err != nil {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}
	if _, err := fn(r.Context(), body.ID, id); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) apiRollback(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Target string `json:"target"`
		ID     string `json:"id"`
		Force  bool   `json:"force"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes)).Decode(&body); err != nil || body.Target == "" {
		writeErr(w, http.StatusBadRequest, "target required")
		return
	}
	rows, err := s.be.List(r.Context(), 0)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not find the current rollout")
		return
	}
	var currentID string
	for _, row := range rows {
		if row.TargetRef == body.Target {
			currentID = row.ID
			break
		}
	}
	if body.ID != "" && currentID != body.ID && deploymentDisplayID(currentID) != body.ID {
		writeErr(w, http.StatusConflict, "the current rollout changed before confirmation")
		return
	}
	if planID, err := identity.ParsePlanID(currentID); err == nil {
		if body.Force {
			writeErr(w, http.StatusBadRequest, "force is unavailable for deployment rollback")
			return
		}
		s.runDeploymentCommand(w, r, planID, id, func(ctx context.Context, id string) error {
			_, err := s.catalog.RollbackDeployment(ctx, &pb.RollbackDeploymentRequest{DeploymentId: id})
			return err
		})
		return
	}
	if err := s.authorize(id, security.PermRollback, security.Scope{TargetRef: body.Target}); err != nil {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}
	if _, err := s.be.RollbackLastBy(r.Context(), body.Target, body.Force, id); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) runDeploymentCommand(w http.ResponseWriter, r *http.Request, planID identity.PlanID,
	actor rollout.Identity, run func(context.Context, string) error) {
	if s.catalog == nil {
		writeErr(w, http.StatusServiceUnavailable, "deployment commands are unavailable")
		return
	}
	id, err := identity.DeploymentIDForPlan(planID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid deployment")
		return
	}
	ctx := catalog.WithCaller(r.Context(), actor)
	if err := run(ctx, string(id)); err != nil {
		status, message := catalog.HTTPErrorDetails(err)
		writeErr(w, status, message)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) apiSync(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if err := s.authorize(id, security.PermApply, security.Scope{}); err != nil {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}
	if s.sync == nil {
		writeErr(w, http.StatusNotImplemented, "sync not available")
		return
	}
	if err := s.sync(r.Context()); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
