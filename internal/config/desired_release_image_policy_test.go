package config

import (
	"strings"
	"testing"
)

// imagePolicy.merge says whether a pull-request proposal may merge itself
// (#369). auto is today's behaviour and the default; manual leaves the merge,
// and so the deploy, to a person. Anything else is refused before any registry
// request or Git write, as are the other policy fields.
func TestDesiredReleaseImagePolicyMerge(t *testing.T) {
	for _, tt := range []struct {
		name      string
		policy    DesiredReleaseImagePolicy
		refusal   string // empty: valid
		autoMerge bool
	}{
		{"unset is auto", DesiredReleaseImagePolicy{Mode: "patch", Writeback: WritebackPullRequest}, "", true},
		{"auto", DesiredReleaseImagePolicy{Mode: "patch", Writeback: WritebackPullRequest, Merge: MergeAuto}, "", true},
		{"manual", DesiredReleaseImagePolicy{Mode: "minor", Writeback: WritebackPullRequest, Merge: MergeManual}, "", false},
		{"push without merge", DesiredReleaseImagePolicy{Mode: "patch", Writeback: WritebackPush}, "", true},
		{"manual with push", DesiredReleaseImagePolicy{Mode: "patch", Writeback: WritebackPush, Merge: MergeManual}, "merge applies only to writeback pull-request", false},
		{"manual with writeback unset (a v1 pull request)", DesiredReleaseImagePolicy{Mode: "patch", Merge: MergeManual}, "", false},
		{"auto with push", DesiredReleaseImagePolicy{Mode: "patch", Writeback: WritebackPush, Merge: MergeAuto}, "merge applies only to writeback pull-request", false},
		{"unknown", DesiredReleaseImagePolicy{Mode: "patch", Writeback: WritebackPullRequest, Merge: "later"}, "unsupported desired release image policy merge", false},
		{"wrong case", DesiredReleaseImagePolicy{Mode: "patch", Writeback: WritebackPullRequest, Merge: "Manual"}, "unsupported desired release image policy merge", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.policy.Validate()
			if tt.refusal == "" {
				if err != nil {
					t.Fatalf("Validate = %v", err)
				}
				if got := tt.policy.AutoMerge(); got != tt.autoMerge {
					t.Fatalf("AutoMerge = %v, want %v", got, tt.autoMerge)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.refusal) {
				t.Fatalf("err = %v, want a refusal mentioning %q", err, tt.refusal)
			}
		})
	}
}
