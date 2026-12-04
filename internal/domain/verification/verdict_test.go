package verification

import (
	"testing"

	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

func TestCombine(t *testing.T) {
	for _, tt := range []struct {
		name   string
		checks []verifyv1.Verdict
		want   verifyv1.Verdict
	}{
		{name: "no evidence", want: verifyv1.VerdictInconclusive},
		{name: "all pass", checks: []verifyv1.Verdict{verifyv1.VerdictPass, verifyv1.VerdictPass}, want: verifyv1.VerdictPass},
		{name: "inconclusive alongside a pass", checks: []verifyv1.Verdict{verifyv1.VerdictInconclusive, verifyv1.VerdictPass}, want: verifyv1.VerdictInconclusive},
		{name: "observed failure", checks: []verifyv1.Verdict{verifyv1.VerdictFail, verifyv1.VerdictInconclusive}, want: verifyv1.VerdictFail},
		{name: "cancellation", checks: []verifyv1.Verdict{verifyv1.VerdictCancelled, verifyv1.VerdictFail}, want: verifyv1.VerdictCancelled},
		{name: "error", checks: []verifyv1.Verdict{verifyv1.VerdictPass, verifyv1.VerdictError}, want: verifyv1.VerdictError},
		{name: "unknown verdict", checks: []verifyv1.Verdict{verifyv1.VerdictPass, "future"}, want: verifyv1.VerdictError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Combine(tt.checks); got != tt.want {
				t.Fatalf("Combine(%v) = %q, want %q", tt.checks, got, tt.want)
			}
		})
	}
}
