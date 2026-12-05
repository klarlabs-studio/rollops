// Package reconcile is the reconcile loop: read desired state, observe the
// target, diff, and on drift detect → alert → reconcile back to desired, subject
// to the risk gate. Drift = desired fingerprint != observed fingerprint. The
// poll tick that drives this also doubles as the drift heartbeat.
package reconcile

import (
	"context"
	"fmt"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

// Reconciler diffs desired vs observed and reconciles drift through the engine.
type Reconciler struct {
	deploy deploy.DeploymentService
	eng    *engine.Engine
	audit  *audit.Logger
}

// New builds a Reconciler. The audit logger may be nil (no audit).
func New(eng *engine.Engine, a *audit.Logger) *Reconciler {
	return &Reconciler{deploy: deploy.DeploymentService{Engine: eng}, eng: eng, audit: a}
}

// Outcome reports what a reconcile did.
type Outcome struct {
	Drift      bool
	Reconciled bool
	Plan       *engine.Plan
	Rollout    *rollout.Rollout
}

// Reconcile observes the target, detects drift, and — if drifted — alerts and
// reconciles back to desired. In sync, it is a cheap no-op (the heartbeat).
func (r *Reconciler) Reconcile(ctx context.Context, c *config.Config, by rollout.Identity) (Outcome, error) {
	if admitted, managed, err := r.eng.CatalogDeploymentForTarget(ctx, c.Spec.Target.Ref); err != nil {
		return Outcome{}, err
	} else if managed {
		return Outcome{Rollout: &admitted}, nil
	}

	// A rollout already in flight owns this target: step it, never start a
	// second one. Checked BEFORE the plan is consulted, because the two
	// conditions are independent — an in-flight canary keeps ticking when Git
	// and the target match (Plan.Changed is false after the first Apply, but
	// the bake is not done), and it must equally keep ticking when they do not.
	//
	// While this lived under `!plan.Changed` a target whose plan reported a
	// change while a rollout was in flight could not progress at all: Apply
	// refuses with ErrTargetBusy, so the rollout never finished and the target
	// never converged. rollops' own daemon wedged that way on its first
	// self-deploy — it applied its Deployment, Recreate killed the pod driving
	// the rollout, and the replacement had no recorded state for the target, so
	// every reconcile from then on planned a create and was refused as busy.
	//
	// The plan comes after the tick: a plan that fails (the target cannot be
	// observed) must not also stop the in-flight rollout from being stepped.
	if inf, ok, err := r.eng.InFlight(ctx, c.Spec.Target.Ref); err != nil {
		return Outcome{}, err
	} else if ok {
		if _, err := identity.ParsePlanID(inf.ID); err == nil {
			return Outcome{Rollout: &inf}, nil
		}
		rl, tickErr := r.eng.Tick(ctx, inf.ID, c)
		if tickErr != nil {
			return Outcome{Rollout: rl}, fmt.Errorf("reconcile: tick: %w", tickErr)
		}
		plan, err := r.deploy.Plan(ctx, c)
		if err != nil {
			return Outcome{Rollout: rl}, fmt.Errorf("reconcile: plan: %w", err)
		}
		return r.finalize(ctx, c, by, plan, plan.Changed, rl)
	}

	plan, err := r.deploy.Plan(ctx, c)
	if err != nil {
		return Outcome{}, fmt.Errorf("reconcile: plan: %w", err)
	}

	if !plan.Changed {
		// A rollout left in verifying (its gate failed with auto-rollback off
		// or blocked) is otherwise never looked at again once live matches
		// Git: nothing changes, so nothing applies. It is not in flight, but
		// it is not promoted either, and every dependsOn dependent waits on it
		// forever. Run its gate again; a target that has since become healthy
		// is promoted.
		stuck, err := r.stuckVerifying(ctx, c.Spec.Target.Ref, plan.Desired.Checksum)
		if err != nil {
			return Outcome{Plan: plan}, fmt.Errorf("reconcile: %w", err)
		}
		if stuck != nil {
			return r.finalize(ctx, c, by, plan, false, stuck)
		}
		// detect mode: live drift found but intentionally not auto-corrected —
		// record an alert so operators see it, then stop (no apply).
		if plan.DriftAlert {
			r.record(audit.Entry{
				Action:    audit.ActionDrift,
				TargetRef: c.Spec.Target.Ref,
				Actor:     by,
				Detail:    plan.Summary,
			})
			return Outcome{Drift: true, Plan: plan}, nil
		}
		return Outcome{Drift: false, Plan: plan}, nil
	}

	r.record(audit.Entry{
		Action:    audit.ActionDrift,
		TargetRef: c.Spec.Target.Ref,
		Actor:     by,
		Detail:    plan.Summary,
	})

	rl, err := r.deploy.ApplyConfig(ctx, engine.ApplyRequest{Config: c, Initiator: by, ExpectedPlan: plan})
	if err != nil {
		return Outcome{Drift: true, Plan: plan, Rollout: rl}, fmt.Errorf("reconcile: apply: %w", err)
	}
	return r.finalize(ctx, c, by, plan, true, rl)
}

// finalize runs the post-deploy gate only once the stepper has reached
// verifying. deploying/paused/awaiting-approval halt this tick.
func (r *Reconciler) finalize(ctx context.Context, c *config.Config, by rollout.Identity, plan *engine.Plan, drifted bool, rl *rollout.Rollout) (Outcome, error) {
	if rl == nil {
		return Outcome{Drift: drifted, Plan: plan}, nil
	}
	switch rl.Phase {
	case rollout.PhaseAwaitingApproval, rollout.PhaseDeploying, rollout.PhasePaused:
		return Outcome{Drift: drifted, Plan: plan, Rollout: rl}, nil
	}

	// A store error must not fall back to rl.Desired: the "rollback" would
	// re-apply the manifest that just failed and record it as rolled back.
	prior := rl.Desired
	p, ok, err := r.eng.PriorManifestErr(ctx, rl.TargetRef, rl.Desired.Checksum)
	if err != nil {
		return Outcome{Drift: drifted, Plan: plan, Rollout: rl}, fmt.Errorf("reconcile: verify: %w", err)
	}
	if ok {
		prior = p
	}
	out, err := r.eng.VerifyOrRollback(ctx, rl.ID, prior, c)
	if err != nil {
		return Outcome{Drift: drifted, Reconciled: true, Plan: plan, Rollout: rl}, fmt.Errorf("reconcile: verify: %w", err)
	}
	final := out.Rollout
	r.record(audit.Entry{
		Action:    audit.ActionApply,
		RolloutID: final.ID,
		TargetRef: final.TargetRef,
		Phase:     string(final.Phase),
		Actor:     by,
		Detail:    "reconciled drift",
	})
	return Outcome{Drift: drifted, Reconciled: true, Plan: plan, Rollout: &final}, nil
}

// waitingOn returns a dependsOn target ref that is not currently promoted, or
// "" if every dependency is promoted (or there are none). A missing rollout
// is not promoted. Errors from the store are returned so a lookup failure is
// not silently treated as "ready".
func (r *Reconciler) waitingOn(ctx context.Context, c *config.Config) (string, error) {
	for _, dep := range c.Spec.DependsOn {
		ok, err := r.isPromoted(ctx, dep)
		if err != nil {
			return "", err
		}
		if !ok {
			return dep, nil
		}
	}
	return "", nil
}

// stuckVerifying returns the target's newest rollout when it is verifying and
// for the checksum that is live and desired, or nil.
func (r *Reconciler) stuckVerifying(ctx context.Context, targetRef, checksum string) (*rollout.Rollout, error) {
	rs, err := r.eng.List(ctx, 0)
	if err != nil {
		return nil, err
	}
	for i := range rs { // newest first
		if rs[i].TargetRef != targetRef {
			continue
		}
		if _, err := identity.ParsePlanID(rs[i].ID); err == nil {
			return nil, nil
		}
		if rs[i].Phase == rollout.PhaseVerifying && rs[i].Desired.Checksum == checksum {
			return &rs[i], nil
		}
		return nil, nil
	}
	return nil, nil
}

func (r *Reconciler) isPromoted(ctx context.Context, targetRef string) (bool, error) {
	rs, err := r.eng.List(ctx, 0)
	if err != nil {
		return false, err
	}
	for _, rl := range rs { // newest first
		if rl.TargetRef == targetRef {
			return rl.Phase == rollout.PhasePromoted, nil
		}
	}
	return false, nil
}

func (r *Reconciler) record(e audit.Entry) {
	if r.audit != nil {
		r.audit.Record(e)
	}
}
