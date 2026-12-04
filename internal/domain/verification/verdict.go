// Package verification defines how individual check verdicts determine whether
// a deployment has sufficient evidence to promote.
package verification

import verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"

// Combine applies an all-checks policy. With no checks there is no evidence.
// An error or cancellation takes precedence over a recorded failed check.
func Combine(verdicts []verifyv1.Verdict) verifyv1.Verdict {
	if len(verdicts) == 0 {
		return verifyv1.VerdictInconclusive
	}
	combined := verifyv1.VerdictPass
	for _, verdict := range verdicts {
		switch verdict {
		case verifyv1.VerdictPass:
		case verifyv1.VerdictInconclusive:
			if combined == verifyv1.VerdictPass {
				combined = verdict
			}
		case verifyv1.VerdictFail:
			if combined != verifyv1.VerdictCancelled {
				combined = verdict
			}
		case verifyv1.VerdictCancelled:
			combined = verdict
		default:
			return verifyv1.VerdictError
		}
	}
	return combined
}
