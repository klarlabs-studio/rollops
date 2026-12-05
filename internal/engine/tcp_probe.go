package engine

import (
	"context"
	"errors"
	"net"
	"syscall"

	"go.klarlabs.de/rollops/internal/config"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

func runTCPProbe(ctx context.Context, probe config.TCPProbe) (verifyv1.VerificationResult, error) {
	dialer := net.Dialer{Timeout: probe.Timeout}
	conn, err := dialer.DialContext(ctx, "tcp", probe.Address)
	switch {
	case err == nil:
		_ = conn.Close()
		return verificationResult(verifyv1.VerdictPass, "TCP probe connected"), nil
	case ctx.Err() != nil:
		return verifyv1.VerificationResult{}, ctx.Err()
	case errors.Is(err, syscall.ECONNREFUSED):
		return verificationResult(verifyv1.VerdictFail, "TCP probe connection was refused"), nil
	default:
		return verificationResult(verifyv1.VerdictInconclusive, "TCP probe could not observe the service"), nil
	}
}
