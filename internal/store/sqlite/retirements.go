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
		(plan_id, plan_hash, previous_plan_id, target_ref, admitted_at)
		SELECT p.id, p.hash, previous.id, active.target_ref, ?
		FROM plans p
		JOIN environments env ON env.id = p.environment_id AND env.revision = p.base_revision
		JOIN plans previous ON previous.id = ? AND previous.environment_id = p.environment_id AND previous.release_id = p.release_id
		JOIN rollouts active ON active.id = previous.id AND active.target_ref = ? AND active.phase = ?
		WHERE p.id = ? AND p.hash = ?
		  AND json_extract(p.operations, '$[0].kind') = ?
		ON CONFLICT DO NOTHING`, encodeTime(intent.AdmittedAt), intent.PreviousPlanID, intent.TargetRef, rollout.PhasePromoted,
		intent.PlanID, intent.Hash.String(), plan.OperationRetire)
	if err != nil {
		return false, wrap("admit workload retirement", err)
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (r retirementRepo) Active(ctx context.Context, targetRef string) (deployment.RetirementIntent, error) {
	var intent deployment.RetirementIntent
	var hash, admitted, completed string
	err := r.s.conn(ctx).QueryRowContext(ctx, `SELECT plan_id, plan_hash, previous_plan_id, target_ref, admitted_at, completed_at
		FROM retirement_intents WHERE target_ref = ?`, targetRef).
		Scan(&intent.PlanID, &hash, &intent.PreviousPlanID, &intent.TargetRef, &admitted, &completed)
	if err != nil {
		return deployment.RetirementIntent{}, notFoundAs(err, "retirement for target "+targetRef)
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
	result, err := r.s.conn(ctx).ExecContext(ctx, `UPDATE retirement_intents SET completed_at = ?
		WHERE plan_id = ? AND plan_hash = ? AND completed_at = ''`, encodeTime(at), id, hash.String())
	if err != nil {
		return false, wrap("complete workload retirement", err)
	}
	count, err := result.RowsAffected()
	return count == 1, err
}
