package engine

import (
	"context"
	"fmt"

	"go.klarlabs.de/rollops/internal/config"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

func (e *Engine) verifyNamedCommand(ctx context.Context, command config.CommandSnapshot) (verifyv1.VerificationResult, error) {
	args, digest, err := config.ResolveSmokeCommand(command.Check)
	if err != nil || digest.String() != command.Digest || command.Check.Timeout <= 0 {
		return verificationResult(verifyv1.VerdictError, "reviewed smoke command is unavailable"), nil
	}
	ctx, cancel := context.WithTimeout(ctx, command.Check.Timeout)
	defer cancel()
	code, err := e.smoke.Run(ctx, args)
	if err != nil || ctx.Err() != nil || code < 0 {
		return verificationResult(verifyv1.VerdictError, "smoke command did not complete"), nil
	}
	if code != command.Check.ExpectExit {
		return verificationResult(verifyv1.VerdictFail, fmt.Sprintf("smoke test exit %d (expected %d)", code, command.Check.ExpectExit)), nil
	}
	return verificationResult(verifyv1.VerdictPass, ""), nil
}
