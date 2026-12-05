package engine

import (
	"context"
	"fmt"
	"net/http"

	"go.klarlabs.de/rollops/internal/config"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

func runHTTPProbe(ctx context.Context, probe config.HTTPProbe) (verifyv1.VerificationResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probe.URL, nil)
	if err != nil {
		return verificationResult(verifyv1.VerdictError, "HTTP probe configuration is invalid"), nil
	}
	client := http.Client{
		Timeout: probe.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return verifyv1.VerificationResult{}, ctx.Err()
		}
		return verificationResult(verifyv1.VerdictInconclusive, "HTTP probe did not receive a response"), nil
	}
	_ = resp.Body.Close()
	if resp.StatusCode != probe.ExpectStatus {
		return verificationResult(verifyv1.VerdictFail, fmt.Sprintf("HTTP probe returned %d (expected %d)", resp.StatusCode, probe.ExpectStatus)), nil
	}
	return verificationResult(verifyv1.VerdictPass, "HTTP probe returned the expected status"), nil
}
