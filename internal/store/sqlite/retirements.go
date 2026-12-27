package sqlite

import (
	"context"
	"time"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/rollout"
)

// Retirements provides the persisted admission fence for v1 workload retirement.
func (s *Store) Retirements() port.RetirementRepository { return retirementRepo{s} }

type retirementRepo struct{ s *Store }

func (r retirementRepo) Admit(ctx context.Context, intent deployment.RetirementIntent) (bool, error) {
	result, err := r.s.conn(ctx).ExecContext(ctx, `INSERT INTO retirement_intents
		(plan_id, plan_hash, previous_plan_id, target_ref, admitted_at, supersedes)
		SELECT p.id, p.hash, previous.id, active.target_ref, ?, predecessor.plan_id
		FROM plans p
		JOIN environments env ON env.id = p.environment_id AND env.revision = p.base_revision
		JOIN plans previous ON previous.id = ? AND previous.environment_id = p.environment_id AND previous.release_id = p.release_id
		JOIN rollouts active ON active.id = previous.id AND active.target_ref = ? AND active.phase = ?
		LEFT JOIN retirement_intents predecessor ON predecessor.plan_id = ? AND predecessor.target_ref = active.target_ref
		  AND predecessor.previous_plan_id = previous.id AND predecessor.completed_at = ''
		WHERE p.id = ? AND p.hash = ?
		  AND json_extract(p.operations, '$[0].kind') IN (?, ?)
		  AND (? = '' OR predecessor.plan_id IS NOT NULL)
		  AND (predecessor.plan_id IS NOT NULL OR NOT EXISTS (
		    SELECT 1 FROM retirement_intents i WHERE i.target_ref = active.target_ref
		      AND NOT EXISTS (SELECT 1 FROM retirement_intents successor WHERE successor.supersedes = i.plan_id)
		      AND NOT EXISTS (SELECT 1 FROM retirement_reactivations restore WHERE restore.retirement_plan_id = i.plan_id)
		  ))
		ON CONFLICT DO NOTHING`, encodeTime(intent.AdmittedAt), intent.PreviousPlanID, intent.TargetRef, rollout.PhasePromoted,
		intent.Supersedes, intent.PlanID, intent.Hash.String(), plan.OperationRetire, plan.OperationRelinquish, intent.Supersedes)
	if err != nil {
		return false, wrap("admit workload retirement", err)
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

const retirementFields = `plan_id, plan_hash, previous_plan_id, target_ref, admitted_at,
	completed_at, COALESCE(supersedes, '')`

func (r retirementRepo) Get(ctx context.Context, id identity.PlanID) (deployment.RetirementIntent, error) {
	return scanRetirement(r.s.conn(ctx).QueryRowContext(ctx,
		`SELECT `+retirementFields+` FROM retirement_intents WHERE plan_id = ?`, id))
}

func (r retirementRepo) Active(ctx context.Context, targetRef string) (deployment.RetirementIntent, error) {
	return scanRetirement(r.s.conn(ctx).QueryRowContext(ctx, `SELECT `+retirementFields+`
		FROM retirement_intents i WHERE i.target_ref = ?
		  AND NOT EXISTS (SELECT 1 FROM retirement_intents successor WHERE successor.supersedes = i.plan_id)
		  AND NOT EXISTS (SELECT 1 FROM retirement_reactivations restore WHERE restore.retirement_plan_id = i.plan_id)`, targetRef))
}

func scanRetirement(row scanner) (deployment.RetirementIntent, error) {
	var intent deployment.RetirementIntent
	var hash, admitted, completed string
	err := row.Scan(&intent.PlanID, &hash, &intent.PreviousPlanID, &intent.TargetRef, &admitted, &completed, &intent.Supersedes)

	if err != nil {
		return deployment.RetirementIntent{}, notFoundAs(err, "workload retirement intent")
	}
	if intent.Hash, err = digest.Parse(hash); err != nil {
		return deployment.RetirementIntent{}, err
	}
	if intent.AdmittedAt, err = decodeTime(admitted); err != nil {
		return deployment.RetirementIntent{}, err
	}
	if completed != "" {
		intent.CompletedAt, err = decodeTime(completed)
	}
	return intent, err
}

func (r retirementRepo) Complete(ctx context.Context, id identity.PlanID, hash digest.Digest, at time.Time) (bool, error) {
	result, err := r.s.conn(ctx).ExecContext(ctx, `UPDATE retirement_intents AS i SET completed_at = ?
		WHERE i.plan_id = ? AND i.plan_hash = ? AND i.completed_at = ''
		  AND NOT EXISTS (SELECT 1 FROM retirement_intents successor WHERE successor.supersedes = i.plan_id)`, encodeTime(at), id, hash.String())
	if err != nil {
		return false, wrap("complete workload retirement", err)
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (r retirementRepo) Reactivate(ctx context.Context, retirement, deploymentPlan identity.PlanID, hash digest.Digest, targetRef string) (bool, error) {
	result, err := r.s.conn(ctx).ExecContext(ctx, `INSERT INTO retirement_reactivations (retirement_plan_id, deployment_plan_id)
		SELECT i.plan_id, p.id
		FROM retirement_intents i
		JOIN plans retired ON retired.id = i.plan_id
		JOIN plans p ON p.environment_id = retired.environment_id
		JOIN environments env ON env.id = p.environment_id AND env.revision = p.base_revision
		JOIN rollouts active ON active.id = p.id AND active.target_ref = i.target_ref AND active.phase = ?
		WHERE i.plan_id = ? AND i.target_ref = ? AND i.completed_at != ''
		  AND p.id = ? AND p.hash = ?
		  AND json_extract(p.operations, '$[0].kind') = ?
		  AND EXISTS (
		    SELECT 1 FROM json_each(p.operations, '$[0].changes') change
		    WHERE json_extract(change.value, '$.path') = ?
		      AND json_extract(change.value, '$.from') = i.plan_id
		      AND json_extract(change.value, '$.to') = 'active'
		      AND COALESCE(json_extract(change.value, '$.sensitive'), 0) = 0
		  )
		  AND NOT EXISTS (SELECT 1 FROM retirement_intents successor WHERE successor.supersedes = i.plan_id)
		ON CONFLICT DO NOTHING`, rollout.PhaseDeploying, retirement, targetRef, deploymentPlan, hash.String(),
		plan.OperationApply, plan.ReactivatesRetirementPath)
	if err != nil {
		return false, wrap("reactivate workload binding", err)
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (r retirementRepo) Generation(ctx context.Context, targetRef string) (identity.PlanID, error) {
	var generation identity.PlanID
	err := r.s.conn(ctx).QueryRowContext(ctx, `SELECT COALESCE((
		SELECT i.plan_id FROM retirement_reactivations restore
		JOIN retirement_intents i ON i.plan_id = restore.retirement_plan_id
		WHERE i.target_ref = ? ORDER BY restore.id DESC LIMIT 1
	), '')`, targetRef).Scan(&generation)
	if err != nil {
		return "", wrap("read workload retirement generation", err)
	}
	return generation, nil
}
