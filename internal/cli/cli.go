// Package cli is the Rollops command surface, shared by both modes: in-process
// (one-shot, engine linked directly) and gRPC client (talking to a running
// daemon). Commands dispatch through the Operations seam so the surface is
// identical regardless of mode.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/governance"
	"go.klarlabs.de/rollops/internal/notify"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	"go.klarlabs.de/rollops/internal/version"
)

// Operations is the engine surface the CLI drives. Both the in-process adapter
// and the gRPC client implement it, keeping the command surface identical.
type Operations interface {
	Plan(ctx context.Context, c *config.Config) (*engine.Plan, error)
	Apply(ctx context.Context, req engine.ApplyRequest) (*rollout.Rollout, error)
	Status(ctx context.Context, id string) (rollout.Rollout, error)
	Promote(ctx context.Context, id string, force bool) (rollout.Rollout, error)
	Verify(ctx context.Context, id string) (engine.VerifyReport, error)
	Approve(ctx context.Context, id string) (rollout.Rollout, error)
	Reject(ctx context.Context, id string) (rollout.Rollout, error)
	Pause(ctx context.Context, id string) (rollout.Rollout, error)
	Resume(ctx context.Context, id string) (rollout.Rollout, error)
	Abort(ctx context.Context, id string) (rollout.Rollout, error)
	RollbackLast(ctx context.Context, targetRef string, force bool) (rollout.Rollout, error)
	Freeze(ctx context.Context, on bool, reason string) (bool, string, error)
}

// EngineOps adapts an in-process *engine.Engine to Operations, supplying the
// local actor identity for approve/reject (which the engine attributes to the
// approver). The gRPC client implements Operations directly (identity travels in
// the bearer token), so daemon-mode needs no adapter.
type EngineOps struct {
	*engine.Engine
	Actor       rollout.Identity
	Deployments *deploy.DeploymentService
}

// Plan inspects the rollout through the in-process deployment service.
func (o EngineOps) Plan(ctx context.Context, cfg *config.Config) (*engine.Plan, error) {
	return (deploy.DeploymentService{Engine: o.Engine}).Plan(ctx, cfg)
}

// Apply executes through the in-process deployment service.
func (o EngineOps) Apply(ctx context.Context, req engine.ApplyRequest) (*rollout.Rollout, error) {
	return (deploy.DeploymentService{Engine: o.Engine}).ApplyConfig(ctx, req)
}

// ApplyStoredPlan applies a persisted plan through the in-process service.
func (o EngineOps) ApplyStoredPlan(ctx context.Context, id string) (*rollout.Rollout, error) {
	if o.Deployments == nil {
		return nil, errors.New("apply: stored plans are unavailable")
	}
	ref, err := identity.ParsePlanID(id)
	if err != nil {
		return nil, err
	}
	// The in-process entry point inherits authority from the operating system
	// user, like the existing config-based apply. Engine guardrails still run.
	return o.Deployments.ApplyStoredPlan(ctx, ref, o.Actor, func(config.Target) error { return nil })
}

type storedPlanOperations interface {
	ApplyStoredPlan(context.Context, string) (*rollout.Rollout, error)
}

type storedPlanReviewer interface {
	ReviewStoredPlan(context.Context, string, string, bool) (identity.ApprovalID, error)
}

// ReviewStoredPlan records a plan review using the in-process OS identity.
func (o EngineOps) ReviewStoredPlan(ctx context.Context, id, hash string, approve bool) (identity.ApprovalID, error) {
	if o.Deployments == nil {
		return "", errors.New("review: stored plans are unavailable")
	}
	ref, err := identity.ParsePlanID(id)
	if err != nil {
		return "", err
	}
	revision, err := digest.Parse(hash)
	if err != nil {
		return "", err
	}
	decision, reason := policy.ApprovalDenied, policy.OperatorRejected
	if approve {
		decision, reason = policy.ApprovalGranted, ""
	}
	a, err := o.Deployments.RecordApproval(ctx, deploy.ApprovalCommand{
		PlanID: ref, Hash: revision, Decision: decision, Reason: reason,
		Actor: identity.Principal{ID: o.Actor.Name, Type: identity.PrincipalType(o.Actor.Kind)},
	}, func(config.Target) error { return nil })
	return a.ID, err
}

// Drive advances one rollout one step, the way rollopsd does each tick: an
// in-flight canary is ticked, and a rollout that reached verifying runs the
// post-deploy gate (promote, or roll back). It never applies anything new —
// --wait finishes the rollout it started (or the one already in flight for
// its target), and a drift-triggered re-apply here
// would start another.
func (o EngineOps) Drive(ctx context.Context, c *config.Config, id string) (rollout.Rollout, error) {
	r, err := o.Status(ctx, id)
	if err != nil {
		return r, err
	}
	switch r.Phase {
	case rollout.PhaseDeploying:
		rl, err := o.Tick(ctx, id, c)
		if rl != nil {
			return *rl, err
		}
		return r, err
	case rollout.PhaseVerifying:
		prior := r.Desired
		if p, ok := o.PriorManifest(ctx, r.TargetRef, r.Desired.Checksum); ok {
			prior = p
		}
		out, err := o.VerifyOrRollback(ctx, id, prior, c)
		return out.Rollout, err
	}
	return r, nil
}

// RollbackLast restores the previous rollout, attributed to the local actor.
func (o EngineOps) RollbackLast(ctx context.Context, targetRef string, force bool) (rollout.Rollout, error) {
	return o.RollbackLastBy(ctx, targetRef, force, o.Actor)
}

// Promote promotes a rollout, attributed to the local actor. force overrides
// the post-deploy gates.
func (o EngineOps) Promote(ctx context.Context, id string, force bool) (rollout.Rollout, error) {
	return o.Engine.Promote(ctx, id, o.Actor, force)
}

// Approve approves a rollout, attributed to the local actor.
func (o EngineOps) Approve(ctx context.Context, id string) (rollout.Rollout, error) {
	return o.Engine.Approve(ctx, id, o.Actor)
}

// Reject rejects a rollout, attributed to the local actor.
func (o EngineOps) Reject(ctx context.Context, id string) (rollout.Rollout, error) {
	return o.Engine.Reject(ctx, id, o.Actor)
}

// Pause holds an in-flight canary, attributed to the local actor.
func (o EngineOps) Pause(ctx context.Context, id string) (rollout.Rollout, error) {
	return o.Engine.Pause(ctx, id, o.Actor)
}

// Resume continues an operator-paused canary, attributed to the local actor.
func (o EngineOps) Resume(ctx context.Context, id string) (rollout.Rollout, error) {
	return o.Engine.Resume(ctx, id, o.Actor)
}

// Abort stops an in-flight canary and rolls it back, attributed to the local actor.
func (o EngineOps) Abort(ctx context.Context, id string) (rollout.Rollout, error) {
	return o.Engine.Abort(ctx, id, o.Actor)
}

// Freeze toggles the emergency kill-switch, attributed to the local actor.
func (o EngineOps) Freeze(ctx context.Context, on bool, reason string) (bool, string, error) {
	return o.Engine.Freeze(ctx, on, o.Actor, reason)
}

type historyOperations interface {
	History(ctx context.Context, targetRef string) ([]rollout.RolloutRecord, error)
}

type fleetOperations interface {
	FleetStatus(ctx context.Context, filter string) (engine.FleetReport, error)
}

// App is a configured CLI.
type App struct {
	Ops           Operations
	Typed         *TypedOperations
	Out           io.Writer
	Actor         rollout.Identity // the invoking identity (one-shot inherits the local user)
	Doctor        Doctor
	PluginFetcher PluginFetcher                                                          // overrides plugin source retrieval (tests)
	CosignRun     func(ctx context.Context, name string, args ...string) (string, error) // overrides the cosign runner (tests)
	HTTPClient    *http.Client                                                           // for registry fetches (tests)
}

// DaemonProbe checks whether a daemon can be reached and authenticated, and
// reports the version it announced ("" when it announced none).
type DaemonProbe func(ctx context.Context, addr, token string) (string, error)

// Doctor configures the CLI's release-readiness diagnostics.
type Doctor struct {
	DBPath         string
	DaemonAddr     string
	Token          string
	Probe          DaemonProbe
	Notifier       notify.Notifier // when set, doctor sends a test event
	NotifyChannels []string        // channel names for display (email, webhook)
	// Governor, when set, is the external governance provider. doctor asks it a
	// question it can safely answer to prove it is reachable — because this gate fails
	// closed, and an operator should learn it is unreachable from doctor rather than
	// from a refused deploy during an incident.
	Governor    governance.Provider
	GovernorURL string
	// ToolProbe reports a render tool's version (kubectl/helm), or an error when
	// it is missing/unusable. Injectable for tests; defaults to execToolProbe.
	ToolProbe ToolProbe
}

// ToolProbe returns a render tool's version line, or an error when the tool is
// absent or fails to report a version.
type ToolProbe func(ctx context.Context, name string, args ...string) (string, error)

// execToolProbe locates a render tool and reads its version, so `doctor` can
// confirm a Kubernetes target's kustomize/Helm rendering will work before a
// rollout depends on it.
func execToolProbe(ctx context.Context, name string, args ...string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s not found on PATH", name)
	}
	out, err := exec.CommandContext(ctx, path, args...).CombinedOutput()
	line := strings.TrimSpace(firstLine(string(out)))
	if err != nil {
		if line != "" {
			return "", fmt.Errorf("%s: %s", err, line)
		}
		return "", err
	}
	if line == "" {
		line = path
	}
	return line, nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// Run dispatches a command. Returns a non-nil error on failure; the caller maps
// that to an exit code.
func (a *App) Run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return a.usage()
	}
	cmd, rest := args[0], args[1:]
	if IsTypedCommand(cmd) {
		return a.runTyped(ctx, cmd, rest)
	}
	switch cmd {
	case "rollout":
		if len(rest) == 0 {
			return fmt.Errorf("usage: rollops rollout <plan|apply|status|verify|promote|rollback|fleet|pause|resume|abort|approve|reject|freeze|unfreeze>")
		}
		return a.runLegacy(ctx, rest[0], rest[1:])
	case "doctor":
		return a.doctor(ctx, rest)
	case "plugin":
		return a.plugin(ctx, rest)
	case "migrate":
		return a.migrate(rest)
	case "version", "--version":
		return a.version()
	case "help", "-h", "--help":
		return a.usage()
	default:
		return a.runLegacy(ctx, cmd, rest)
	}
}

func (a *App) runLegacy(ctx context.Context, cmd string, rest []string) error {
	switch cmd {
	case "plan":
		return a.plan(ctx, rest)
	case "apply":
		return a.apply(ctx, rest)
	case "status":
		return a.status(ctx, rest)
	case "fleet":
		return a.fleet(ctx, rest)
	case "promote":
		return a.promote(ctx, rest)
	case "verify":
		return a.verify(ctx, rest)
	case "approve":
		return a.approve(ctx, rest)
	case "reject":
		return a.reject(ctx, rest)
	case "pause":
		return a.pause(ctx, rest)
	case "resume":
		return a.resume(ctx, rest)
	case "abort":
		return a.abort(ctx, rest)
	case "rollback":
		return a.rollback(ctx, rest)
	case "freeze":
		return a.freeze(ctx, rest, true)
	case "unfreeze":
		return a.freeze(ctx, rest, false)
	default:
		return fmt.Errorf("unknown command %q (see rollops help)", cmd)
	}
}

func (a *App) plan(ctx context.Context, args []string) error {
	docs, root, err := loadDocumentsArg(args)
	if err != nil {
		return err
	}
	ctx = engine.WithRoot(ctx, root)
	if len(docs) > 1 {
		_, _ = fmt.Fprintf(a.Out, "RolloutSet → %d targets\n", len(docs))
	}
	for _, d := range docs {
		p, err := a.Ops.Plan(ctx, d.Config)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(a.Out, p.Summary)
		if p.RiskScore > 0 || p.NeedsApproval || p.Sensitive || p.RecentFailures > 0 {
			_, _ = fmt.Fprintf(a.Out, "  risk: score=%.3f needs_approval=%v sensitive=%v recent_failures=%d\n",
				p.RiskScore, p.NeedsApproval, p.Sensitive, p.RecentFailures)
			if p.RiskReason != "" {
				_, _ = fmt.Fprintf(a.Out, "  reason: %s\n", p.RiskReason)
			}
		}
		if len(p.Rendered) > 0 {
			_, _ = fmt.Fprintf(a.Out, "\n--- rendered manifest (%s) ---\n%s\n", d.Config.Spec.Target.Ref, p.Rendered)
		}
	}
	return nil
}

func (a *App) apply(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "--plan-id" {
		if len(args) != 2 {
			return errors.New("usage: rollops apply --plan-id <id>")
		}
		ops, ok := a.Ops.(storedPlanOperations)
		if !ok {
			return errors.New("apply: stored plans are unavailable")
		}
		r, err := ops.ApplyStoredPlan(ctx, args[1])
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(a.Out, "rollout %s: %s (%s)\n", r.ID, r.Phase, r.TargetRef)
		return err
	}

	// --wait keeps this command running until the rollout settles, so a
	// canary with timed pauses can be finished without the daemon. Without
	// it, a positive pause returns "deploying" and only rollopsd advances it.
	wait := false
	waitTimeout := 30 * time.Minute
	var rest []string
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "--wait":
			wait = true
		case arg == "--wait-timeout" && i+1 < len(args):
			d, err := time.ParseDuration(args[i+1])
			if err != nil {
				return fmt.Errorf("apply: --wait-timeout: %w", err)
			}
			wait, waitTimeout = true, d
			i++
		case strings.HasPrefix(arg, "--wait-timeout="):
			d, err := time.ParseDuration(strings.TrimPrefix(arg, "--wait-timeout="))
			if err != nil {
				return fmt.Errorf("apply: --wait-timeout: %w", err)
			}
			wait, waitTimeout = true, d
		default:
			rest = append(rest, arg)
		}
	}
	args = rest
	data, root, err := readConfigFileArg(args)
	if err != nil {
		return err
	}
	if err := config.RefuseApplyRolloutSet(data); err != nil {
		return err
	}
	c, err := config.Load(data)
	if err != nil {
		return err
	}
	ctx = engine.WithRoot(ctx, root)
	// One-shot apply produces a plan first so it satisfies plan-before-apply.
	expected, err := a.Ops.Plan(ctx, c)
	if err != nil {
		return err
	}
	r, err := a.Ops.Apply(ctx, engine.ApplyRequest{Config: c, Root: root, Initiator: a.Actor, Planned: true, Risk: engine.RiskFromConfig(c), ExpectedPlan: expected})
	if err != nil {
		// A canary started without --wait (or by a build that did not have
		// it) stops at "deploying" with nothing to advance it when no daemon
		// watches the repo, and every later apply is refused as busy. With
		// --wait, finish that rollout instead: the same steps, nothing new
		// applied.
		if wait && errors.Is(err, engine.ErrTargetBusy) {
			if f, ok := a.Ops.(inFlightFinder); ok {
				if inf, found, ferr := f.InFlight(ctx, c.Spec.Target.Ref); ferr == nil && found {
					_, _ = fmt.Fprintf(a.Out, "rollout %s already in flight (%s, %s): waiting for it; nothing new is applied\n",
						inf.ID, inf.Phase, inf.TargetRef)
					return a.waitForRollout(ctx, c, inf, waitTimeout)
				}
			}
		}
		return err
	}
	_, _ = fmt.Fprintf(a.Out, "rollout %s: %s (%s)\n", r.ID, r.Phase, r.TargetRef)
	if !wait {
		return nil
	}
	return a.waitForRollout(ctx, c, *r, waitTimeout)
}

// inFlightFinder finds the rollout in flight for a target, so apply --wait
// can finish one it did not start.
type inFlightFinder interface {
	InFlight(ctx context.Context, targetRef string) (rollout.Rollout, bool, error)
}

// waitPoll is how often --wait advances or re-reads a rollout.
var waitPoll = 10 * time.Second

// rolloutDriver advances an in-flight rollout one reconcile step. The
// in-process engine implements it with the same engine steps rollopsd runs
// (tick, then the post-deploy gate), so a --wait apply and the daemon behave
// the same; a remote backend does not, and --wait then only watches the daemon.
type rolloutDriver interface {
	Drive(ctx context.Context, c *config.Config, id string) (rollout.Rollout, error)
}

// waitForRollout drives (or watches) a rollout until it settles, reporting
// each step, and fails if it rolled back or the timeout passes.
func (a *App) waitForRollout(ctx context.Context, c *config.Config, r rollout.Rollout, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	lastNote := ""
	for {
		switch r.Phase {
		case rollout.PhasePromoted:
			_, _ = fmt.Fprintf(a.Out, "rollout %s: promoted\n", r.ID)
			return nil
		case rollout.PhaseRolledBack:
			return fmt.Errorf("rollout %s: rolled back: %s", r.ID, r.Note)
		case rollout.PhaseAwaitingApproval, rollout.PhasePaused:
			_, _ = fmt.Fprintf(a.Out, "rollout %s: %s — waiting on an operator, not on time\n", r.ID, r.Phase)
			return nil
		}
		if note := fmt.Sprintf("%s %d/%d", r.Phase, r.StepIndex, r.StepTotal); note != lastNote {
			_, _ = fmt.Fprintf(a.Out, "rollout %s: %s", r.ID, r.Phase)
			if r.StepTotal > 0 {
				_, _ = fmt.Fprintf(a.Out, " (step %d/%d, %d%%)", r.StepIndex, r.StepTotal, r.StepWeight)
			}
			_, _ = fmt.Fprintln(a.Out)
			lastNote = note
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("rollout %s: still %s after %s", r.ID, r.Phase, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(waitPoll):
		}
		var next rollout.Rollout
		var err error
		if d, ok := a.Ops.(rolloutDriver); ok {
			next, err = d.Drive(ctx, c, r.ID)
		} else {
			next, err = a.Ops.Status(ctx, r.ID)
		}
		// A failed step rolls the rollout back and reports why as an error;
		// that is the rollback outcome, reported as such, not a CLI failure.
		if err != nil && next.Phase != rollout.PhaseRolledBack {
			return err
		}
		if err != nil && next.Note == "" {
			next.Note = err.Error()
		}
		r = next
	}
}

func (a *App) status(ctx context.Context, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("status: rollout id required")
	}
	r, err := a.Ops.Status(ctx, args[0])
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(a.Out, "%s\t%s\t%s\t%s\n", r.ID, r.Phase, r.TargetRef, r.Strategy)
	if r.StepTotal > 0 {
		_, _ = fmt.Fprintf(a.Out, "steps\t%d/%d (%d%%)\n", r.StepIndex, r.StepTotal, r.StepWeight)
	}
	if h, ok := a.Ops.(historyOperations); ok {
		if hist, herr := h.History(ctx, r.TargetRef); herr == nil {
			for _, rec := range hist {
				if rec.RolloutID == r.ID && rec.Note != "" {
					_, _ = fmt.Fprintf(a.Out, "note\t%s\n", rec.Note)
					break
				}
			}
		}
	}
	return nil
}

func (a *App) fleet(ctx context.Context, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("fleet: set name or prefix required (e.g. web or web@)")
	}
	f, ok := a.Ops.(fleetOperations)
	if !ok {
		return fmt.Errorf("fleet: not supported by this operations backend")
	}
	rep, err := f.FleetStatus(ctx, args[0])
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(a.Out, "%s: %d/%d promoted", rep.Name, rep.Promoted, rep.Total)
	if rep.Active > 0 {
		_, _ = fmt.Fprintf(a.Out, " (%d active)", rep.Active)
	}
	if rep.Degraded > 0 {
		_, _ = fmt.Fprintf(a.Out, " (%d degraded)", rep.Degraded)
	}
	if rep.Awaiting > 0 {
		_, _ = fmt.Fprintf(a.Out, " (%d awaiting)", rep.Awaiting)
	}
	_, _ = fmt.Fprintln(a.Out)
	for _, m := range rep.Members {
		_, _ = fmt.Fprintf(a.Out, "  %s\t%s\t%s\n", m.Target, m.Phase, m.ID)
	}
	return nil
}

func (a *App) promote(ctx context.Context, args []string) error {
	// --force overrides the post-deploy gates (health, smoke, metric analysis)
	// that promote otherwise enforces. Accept it in any position, like rollback.
	force := false
	var rest []string
	for _, arg := range args {
		if arg == "--force" || arg == "-f" {
			force = true
			continue
		}
		rest = append(rest, arg)
	}
	if len(rest) < 1 {
		return fmt.Errorf("promote: rollout id required")
	}
	r, err := a.Ops.Promote(ctx, rest[0], force)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(a.Out, "rollout %s: %s\n", r.ID, r.Phase)
	return nil
}

// verify dry-runs the post-deploy gate and prints one line per gate. It exits
// non-zero when a gate fails, so it composes in a script:
//
//	rollops rollout verify ro-123 && rollops rollout promote ro-123
func (a *App) verify(ctx context.Context, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("verify: rollout id required")
	}
	rep, err := a.Ops.Verify(ctx, args[0])
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(a.Out, "rollout %s: %s\n", rep.RolloutID, rep.Phase)
	for _, g := range rep.Gates {
		if g.Detail != "" {
			_, _ = fmt.Fprintf(a.Out, "%s\t%s\t%s\n", g.Gate, g.Status, g.Detail)
			continue
		}
		_, _ = fmt.Fprintf(a.Out, "%s\t%s\n", g.Gate, g.Status)
	}
	if !rep.OK {
		// A failing gate is a verdict, not a crash: report it as the command's
		// exit status without a stack of wrapping.
		return fmt.Errorf("verify: %s", rep.Reason)
	}
	_, _ = fmt.Fprintln(a.Out, "verify: ok (nothing changed)")
	return nil
}

func (a *App) pause(ctx context.Context, args []string) error {
	return a.rolloutIDCmd(ctx, args, "pause", a.Ops.Pause)
}

func (a *App) resume(ctx context.Context, args []string) error {
	return a.rolloutIDCmd(ctx, args, "resume", a.Ops.Resume)
}

func (a *App) abort(ctx context.Context, args []string) error {
	return a.rolloutIDCmd(ctx, args, "abort", a.Ops.Abort)
}

func (a *App) rolloutIDCmd(ctx context.Context, args []string, name string, op func(context.Context, string) (rollout.Rollout, error)) error {
	if len(args) < 1 {
		return fmt.Errorf("%s: rollout id required", name)
	}
	r, err := op(ctx, args[0])
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(a.Out, "rollout %s: %s\n", r.ID, r.Phase)
	return nil
}

func (a *App) approve(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "--plan-id" {
		return a.reviewPlan(ctx, args, true)
	}
	if len(args) < 1 {
		return fmt.Errorf("approve: rollout id required")
	}
	r, err := a.Ops.Approve(ctx, args[0])
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(a.Out, "rollout %s: %s\n", r.ID, r.Phase)
	return nil
}

func (a *App) reject(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "--plan-id" {
		return a.reviewPlan(ctx, args, false)
	}
	if len(args) < 1 {
		return fmt.Errorf("reject: rollout id required")
	}
	r, err := a.Ops.Reject(ctx, args[0])
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(a.Out, "rollout %s: %s\n", r.ID, r.Phase)
	return nil
}

func (a *App) reviewPlan(ctx context.Context, args []string, approve bool) error {
	action := "reject"
	if approve {
		action = "approve"
	}
	if len(args) != 4 || args[2] != "--plan-hash" {
		return fmt.Errorf("usage: rollops %s --plan-id <id> --plan-hash <hash>", action)
	}
	ops, ok := a.Ops.(storedPlanReviewer)
	if !ok {
		return errors.New("review: stored plans are unavailable")
	}
	id, err := ops.ReviewStoredPlan(ctx, args[1], args[3], approve)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(a.Out, id)
	return err
}

// freeze engages (on) or lifts (off) the emergency kill-switch. For freeze, any
// args are joined into the reason.
func (a *App) freeze(ctx context.Context, args []string, on bool) error {
	reason := strings.Join(args, " ")
	active, r, err := a.Ops.Freeze(ctx, on, reason)
	if err != nil {
		return err
	}
	if active {
		_, _ = fmt.Fprintf(a.Out, "frozen: %s\n", r)
	} else {
		_, _ = fmt.Fprintln(a.Out, "unfrozen")
	}
	return nil
}

func (a *App) rollback(ctx context.Context, args []string) error {
	// --force overrides the backward-compatibility gate (non-backwardCompatible
	// migration with no reverse command). Accept it in any position.
	force := false
	var rest []string
	for _, arg := range args {
		if arg == "--force" || arg == "-f" {
			force = true
			continue
		}
		rest = append(rest, arg)
	}
	if len(rest) < 1 {
		return fmt.Errorf("rollback: target ref required")
	}
	r, err := a.Ops.RollbackLast(ctx, rest[0], force)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(a.Out, "rollout %s: %s (%s)\n", r.ID, r.Phase, r.TargetRef)
	return nil
}

func (a *App) doctor(ctx context.Context, args []string) error {
	var failed []string
	var cfg *config.Config
	if len(args) > 0 {
		docs, _, err := loadDocumentsArg(args[:1])
		if err != nil {
			_, _ = fmt.Fprintf(a.Out, "config: fail (%v)\n", err)
			failed = append(failed, "config")
		} else {
			_, _ = fmt.Fprintf(a.Out, "config: ok (%s) — %d rollout(s)\n", args[0], len(docs))
			for _, d := range docs {
				if note := d.Config.HonestStrategy(); note != "" {
					_, _ = fmt.Fprintf(a.Out, "strategy %s: %s\n", d.Config.Spec.Target.Ref, note)
				}
			}
			if len(docs) > 0 {
				cfg = docs[0].Config // probe tools from first member
			}
		}
	} else {
		_, _ = fmt.Fprintln(a.Out, "config: skipped (pass rollops.yaml to validate)")
	}

	if path := os.Getenv("ROLLOPS_CLUSTERS"); path != "" {
		clusters, err := config.LoadClustersFile(path)
		if err != nil {
			_, _ = fmt.Fprintf(a.Out, "clusters: fail (%v)\n", err)
			failed = append(failed, "clusters")
		} else {
			_, _ = fmt.Fprintf(a.Out, "clusters: ok (%s) — %d cluster(s)\n", path, len(clusters))
		}
	} else {
		_, _ = fmt.Fprintln(a.Out, "clusters: skipped (set ROLLOPS_CLUSTERS for cluster generators)")
	}

	// Render-tool readiness: a Kubernetes target renders through kubectl (always)
	// and helm (only when the spec uses a Helm source). Probe just what the config
	// needs, so a kustomize-only user is not told to install helm.
	if cfg != nil && cfg.Spec.Target.Kind == "kubernetes" {
		failed = append(failed, a.probeRenderTools(ctx, cfg.Spec.Target.Spec)...)
	}

	if a.Doctor.DaemonAddr != "" {
		if a.Doctor.Probe == nil {
			_, _ = fmt.Fprintln(a.Out, "daemon: fail (probe not configured)")
			failed = append(failed, "daemon")
		} else if daemonVersion, err := a.Doctor.Probe(ctx, a.Doctor.DaemonAddr, a.Doctor.Token); err != nil {
			_, _ = fmt.Fprintf(a.Out, "daemon: fail (%v)\n", err)
			failed = append(failed, "daemon")
		} else {
			switch {
			case daemonVersion == "":
				// Older than the version handshake, so the skew cannot be
				// measured — say that rather than claim they match.
				_, _ = fmt.Fprintf(a.Out, "daemon: ok (%s, version not reported — older than this check)\n", a.Doctor.DaemonAddr)
			case daemonVersion != version.Version:
				// The daemon runs the rollouts: a client fix is not in force
				// until the daemon has it, so this fails the check.
				_, _ = fmt.Fprintf(a.Out, "daemon: fail (%s runs %s, this client is %s — update the daemon)\n",
					a.Doctor.DaemonAddr, daemonVersion, version.Version)
				failed = append(failed, "daemon")
			default:
				_, _ = fmt.Fprintf(a.Out, "daemon: ok (%s, %s)\n", a.Doctor.DaemonAddr, daemonVersion)
			}
		}
	} else {
		dbPath := a.Doctor.DBPath
		if dbPath == "" {
			dbPath = "rollops.db"
		}
		db, err := sqlite.Open(dbPath)
		if err != nil {
			_, _ = fmt.Fprintf(a.Out, "database: fail (%v)\n", err)
			failed = append(failed, "database")
		} else {
			_ = db.Close()
			_, _ = fmt.Fprintf(a.Out, "database: ok (%s)\n", dbPath)
		}
	}

	if a.Doctor.Notifier != nil {
		if err := a.Doctor.Notifier.Notify(ctx, notify.Event{Kind: notify.Test, TargetRef: "doctor"}); err != nil {
			_, _ = fmt.Fprintf(a.Out, "notify: fail (%v)\n", err)
			failed = append(failed, "notify")
		} else {
			_, _ = fmt.Fprintf(a.Out, "notify: ok (%s)\n", strings.Join(a.Doctor.NotifyChannels, ", "))
		}
	} else {
		_, _ = fmt.Fprintln(a.Out, "notify: skipped (set ROLLOPS_BRIEFKASTEN_URL, ROLLOPS_SMTP_ADDR, or ROLLOPS_WEBHOOK_URL)")
	}

	if a.Doctor.Governor != nil {
		// A probe rather than a real request: action "probe" tells a governor this is a
		// readiness check and not a deploy it should record. Its verdict is irrelevant —
		// a governor answering "no" is still working. Only an error means trouble, and
		// with this gate failing closed, an unreachable governor blocks every apply.
		_, err := a.Doctor.Governor.Evaluate(ctx, governance.Request{Action: "probe", TargetRef: "doctor"})
		if err != nil {
			_, _ = fmt.Fprintf(a.Out, "governance: fail (%v) — applies will be refused while this is unreachable\n", err)
			failed = append(failed, "governance")
		} else {
			_, _ = fmt.Fprintf(a.Out, "governance: ok (%s, fail-closed)\n", a.Doctor.GovernorURL)
		}
	} else {
		_, _ = fmt.Fprintln(a.Out, "governance: skipped (set ROLLOPS_GOVERNANCE_URL to require external approval)")
	}

	if len(failed) > 0 {
		return fmt.Errorf("doctor failed: %s", strings.Join(failed, ", "))
	}
	return nil
}

// probeRenderTools checks the render tools a Kubernetes target needs and prints
// an ok/fail line per tool, returning the names that failed. kubectl is always
// required (cluster apply/diff + kustomize); helm only when the spec renders a
// Helm chart.
func (a *App) probeRenderTools(ctx context.Context, spec map[string]any) []string {
	probe := a.Doctor.ToolProbe
	if probe == nil {
		probe = execToolProbe
	}
	var failed []string
	check := func(name string, args ...string) {
		ver, err := probe(ctx, name, args...)
		if err != nil {
			_, _ = fmt.Fprintf(a.Out, "%s: fail (%v)\n", name, err)
			failed = append(failed, name)
			return
		}
		_, _ = fmt.Fprintf(a.Out, "%s: ok (%s)\n", name, ver)
	}
	check("kubectl", "version", "--client")
	if specUsesHelm(spec) {
		check("helm", "version", "--short")
	}
	return failed
}

// specUsesHelm reports whether a Kubernetes target spec renders a Helm chart —
// via the flat `helm` key or a `manifestFrom.helm` referenced source.
func specUsesHelm(spec map[string]any) bool {
	if _, ok := spec["helm"]; ok {
		return true
	}
	if mf, ok := spec["manifestFrom"].(map[string]any); ok {
		if _, ok := mf["helm"]; ok {
			return true
		}
	}
	return false
}

func (a *App) usage() error {
	_, _ = fmt.Fprint(a.Out, `rollops <command> [args]

Catalog:
  project create <name>                 create a project
  environment create <request.json>      create a typed environment
  artifact register <request.json>       register an immutable artifact
  release create <request.json>          create a release from existing artifacts
  project|environment|artifact|release  list or get catalog objects

Delivery:
  plan <environment-id> --release <id> --strategy rolling|canary
  plan show <plan-id>                    inspect a stored plan
  diff <environment-id> --release <id> --strategy rolling|canary
  review <plan-id> --plan-hash <hash> --decision grant|deny
  deploy --plan-id <id> --plan-hash <hash>
  status|verify|promote|cancel <deployment-id>
  rollback <deployment-id|environment-id>
  history <environment-id>               list deployments
  timeline <deployment-id>               list deployment events

Pass --output json for machine output, or --help to see command usage.
Use rollops rollout <operation> for RolloutConfig commands, including
  rollout plan <config.yaml>, rollout apply <config.yaml> [--wait],
  rollout status <rollout-id>, and rollout verify <rollout-id>.
  rollout pause <rollout-id>, rollout resume <rollout-id>, rollout abort <rollout-id>.
  Existing non-conflicting verbs such as apply, approve, reject, fleet,
  pause, resume, abort, freeze, and unfreeze remain available.

  doctor [config.yaml]                   check local and daemon readiness
  plugin <operation>                     manage plugins
  migrate config <file>                  preview legacy configuration translation
  version                                print build version
`)
	return nil
}

func (a *App) version() error {
	_, _ = fmt.Fprintln(a.Out, version.String())
	return nil
}

func readConfigFileArg(args []string) ([]byte, string, error) {
	if len(args) < 1 {
		return nil, "", fmt.Errorf("config file path required")
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		return nil, "", fmt.Errorf("read config: %w", err)
	}
	return data, filepath.Dir(args[0]), nil
}

// loadDocumentsArg expands a RolloutConfig or RolloutSet the same way the
// watcher does, and loads ROLLOPS_CLUSTERS for cluster generators.
func loadDocumentsArg(args []string) ([]config.NamedConfig, string, error) {
	data, root, err := readConfigFileArg(args)
	if err != nil {
		return nil, "", err
	}
	if err := config.LoadClusterRegistryEnv(os.Getenv); err != nil {
		return nil, "", err
	}
	docs, err := config.LoadDocuments(data, args[0])
	if err != nil {
		return nil, "", err
	}
	return docs, root, nil
}
