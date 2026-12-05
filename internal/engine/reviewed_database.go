package engine

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/rollout"
)

// DatabaseReview pins the command registrations for a release on one target.
type DatabaseReview struct {
	Hooks         release.DatabaseHooks
	ForwardDigest string
	ReverseDigest string
}

// ReviewDatabase resolves hook identities without executing any commands.
func ReviewDatabase(target string, hooks release.DatabaseHooks) (*DatabaseReview, error) {
	if hooks == (release.DatabaseHooks{}) {
		return nil, nil
	}
	if err := hooks.Validate(); err != nil {
		return nil, err
	}
	review := &DatabaseReview{Hooks: hooks}
	for _, entry := range []struct {
		command release.DatabaseCommand
		digest  *string
	}{{hooks.Forward, &review.ForwardDigest}, {hooks.Reverse, &review.ReverseDigest}} {
		if entry.command.Command != "" {
			_, observed, err := config.ResolveDatabaseCommand(target, entry.command)
			if err != nil {
				return nil, err
			}
			*entry.digest = observed.String()
		}
	}
	return review, nil
}

type databaseStatus string

const (
	databaseStarted   databaseStatus = "started"
	databaseCompleted databaseStatus = "completed"
)

type reviewedDatabaseProgress struct {
	Review  DatabaseReview
	Forward databaseStatus
	Reverse databaseStatus
}

func loadReviewedDatabase(r rollout.Rollout) (*reviewedDatabaseProgress, error) {
	if len(r.ReviewedDatabase) == 0 {
		return nil, nil
	}
	var state reviewedDatabaseProgress
	if err := json.Unmarshal(r.ReviewedDatabase, &state); err != nil || state.Review.Hooks == (release.DatabaseHooks{}) || state.Review.Hooks.Validate() != nil ||
		!validDatabaseCheckpoint(state.Review.Hooks.Forward, state.Review.ForwardDigest, state.Forward) ||
		!validDatabaseCheckpoint(state.Review.Hooks.Reverse, state.Review.ReverseDigest, state.Reverse) {
		return nil, ErrDeploymentState
	}
	return &state, nil
}

func validDatabaseCheckpoint(command release.DatabaseCommand, expected string, status databaseStatus) bool {
	if command.Command == "" {
		return expected == "" && status == ""
	}
	d, err := digest.Parse(expected)
	return err == nil && d.Algorithm() == digest.SHA256 && (status == "" || status == databaseStarted || status == databaseCompleted)
}

func (e *Engine) saveReviewedDatabase(ctx context.Context, r *rollout.Rollout, state reviewedDatabaseProgress) error {
	encoded, err := json.Marshal(state)
	if err != nil {
		return err
	}
	next := *r
	next.ReviewedDatabase, next.UpdatedAt = encoded, e.now()
	if err := e.store.SaveRollout(ctx, next); err != nil {
		return err
	}
	*r = next
	return nil
}

type databaseOperationKey struct{}
type databaseForwardOperationKey struct{}

const (
	databaseOperationEnv        = "ROLLOPS_DATABASE_OPERATION_ID"
	databaseForwardOperationEnv = "ROLLOPS_DATABASE_FORWARD_OPERATION_ID"
)

func resolveReviewedDatabase(target string, command release.DatabaseCommand, expected string) ([]string, error) {
	args, current, err := config.ResolveDatabaseCommand(target, command)
	if err != nil || current.String() != expected {
		return nil, errors.Join(ErrDeploymentState, errors.New("reviewed database command registration changed"))
	}
	return args, nil
}

func databaseKey(id, stage string) string {
	return digest.Of([]byte("database\x00" + id + "\x00" + stage)).String()
}

func (e *Engine) runReviewedDatabase(ctx context.Context, r *rollout.Rollout, state *reviewedDatabaseProgress, reverse bool) error {
	command, expected, status, stage := state.Review.Hooks.Forward, state.Review.ForwardDigest, &state.Forward, "forward"
	if reverse {
		command, expected, status, stage = state.Review.Hooks.Reverse, state.Review.ReverseDigest, &state.Reverse, "reverse"
	}
	if command.Command == "" || *status == databaseCompleted {
		return nil
	}
	args, err := resolveReviewedDatabase(r.TargetRef, command, expected)
	if err != nil {
		return err
	}
	if *status == "" {
		*status = databaseStarted
		if err := e.saveReviewedDatabase(ctx, r, *state); err != nil {
			return err
		}
	}
	ctx = context.WithValue(ctx, databaseOperationKey{}, databaseKey(r.ID, stage))
	forwardKey := ""
	if reverse && state.Review.Hooks.Forward.Command != "" {
		forwardKey = databaseKey(r.ID, "forward")
	}
	ctx = context.WithValue(ctx, databaseForwardOperationKey{}, forwardKey)
	timeout := command.Timeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	run, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := e.dbRollback.Run(run, args); err != nil {
		return errors.Join(ErrTargetUnavailable, errors.New("reviewed database command did not confirm completion"))
	}
	*status = databaseCompleted
	return e.saveReviewedDatabase(ctx, r, *state)
}

func (p *reviewedDatabaseProgress) promotionStarted() bool {
	return p != nil && p.Review.Hooks.When == release.DatabasePostPromote && p.Forward != ""
}

func (p reviewedDatabaseProgress) checkRollback(target string) (needsReverse bool, err error) {
	hooks := p.Review.Hooks
	if hooks.Forward.Command != "" && p.Forward == "" {
		return false, nil
	}
	if hooks.Reverse.Command == "" {
		if !hooks.BackwardCompatible {
			return false, errors.Join(ErrDeploymentState, errors.New("database rollback requires a reviewed reverse command"))
		}
		return false, nil
	}
	if p.Reverse != databaseCompleted {
		_, err := resolveReviewedDatabase(target, hooks.Reverse, p.Review.ReverseDigest)
		return true, err
	}
	return true, nil
}
