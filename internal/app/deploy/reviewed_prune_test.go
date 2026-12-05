package deploy

import (
	"errors"
	"slices"
	"testing"

	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

func TestReadPruneChangeBindsExactReview(t *testing.T) {
	objects := []kubernetes.ReviewedPrune{{
		Object: kubernetes.PruneObject{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop", Name: "old"},
		UID:    "original", ResourceVersion: "821",
	}}
	valid, err := pruneChange(objects)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		enabled bool
		changes []plan.Change
		want    []kubernetes.ReviewedPrune
		stale   bool
	}{
		{name: "disabled"},
		{name: "enabled with no removals", enabled: true, changes: []plan.Change{{Path: reviewedPrunePath, From: "retain", To: "[]"}}},
		{name: "enabled with reviewed identities", enabled: true, changes: []plan.Change{valid}, want: objects},
		{name: "enablement changed", changes: []plan.Change{valid}, stale: true},
		{name: "missing review", enabled: true, stale: true},
		{name: "noncanonical empty review", enabled: true, changes: []plan.Change{{Path: reviewedPrunePath, From: "retain", To: "null"}}, stale: true},
		{name: "sensitive review", enabled: true, changes: []plan.Change{{Path: reviewedPrunePath, From: valid.From, To: valid.To, Sensitive: true}}, stale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, changes, err := readPruneChange(tc.changes, tc.enabled)
			if tc.stale {
				if !errors.Is(err, plan.ErrPlanStale) {
					t.Fatalf("got %v, want stale plan", err)
				}
				return
			}
			if err != nil || !slices.Equal(got, tc.want) || !slices.Equal(changes, tc.changes) {
				t.Fatalf("got %+v and %+v, err=%v", got, changes, err)
			}
		})
	}
}
