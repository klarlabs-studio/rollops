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
		  AND json_extract(p.operations, '$[0].kind') = ?
		  AND (? = '' OR predecessor.plan_id IS NOT NULL)
		ON CONFLICT DO NOTHING`, encodeTime(intent.AdmittedAt), intent.PreviousPlanID, intent.TargetRef, rollout.PhasePromoted,
		intent.Supersedes, intent.PlanID, intent.Hash.String(), plan.OperationRetire, intent.Supersedes)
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
		  AND NOT EXISTS (SELECT 1 FROM retirement_intents successor WHERE successor.supersedes = i.plan_id)`, targetRef))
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
