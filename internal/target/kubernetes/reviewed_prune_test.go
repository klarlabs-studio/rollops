package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestReviewedPruneUsesExactObjectIdentity(t *testing.T) {
	const owner = "8f05dea1d67a1d61ce37a8c263c6240a2da08f7097b20dd0c2e6a581b84d0e0a"
	ref := PruneObject{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop", Name: "old"}
	identity := ReviewedPrune{Object: ref, UID: "original-uid", ResourceVersion: "821"}
	for _, tc := range []struct {
		name      string
		live      string
		wantError bool
		deletes   int
		dryRun    bool
	}{
		{name: "dry run", live: livePruneObject(owner, "original-uid", "821"), deletes: 1, dryRun: true},
		{name: "reviewed delete", live: livePruneObject(owner, "original-uid", "821"), deletes: 1},
		{name: "replay after deletion"},
		{name: "owned object was replaced", live: livePruneObject(owner, "new-uid", "821"), wantError: true},
		{name: "object was edited", live: livePruneObject(owner, "original-uid", "822"), wantError: true},
		{name: "ownership changed", live: livePruneObject("unrelated", "original-uid", "821"), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes int
			run := func(_ context.Context, data []byte, args ...string) (string, error) {
				switch strings.Join(args, " ") {
				case "get configmaps old -n shop --ignore-not-found -o json":
					if writes == 1 && !tc.dryRun {
						return "", nil
					}
					return tc.live, nil
				case "delete --raw /api/v1/namespaces/shop/configmaps/old -f -":
					writes++
					var body struct {
						APIVersion        string
						Kind              string
						Preconditions     map[string]string
						PropagationPolicy string
						DryRun            []string
					}
					if err := json.Unmarshal(data, &body); err != nil {
						return "", err
					}
					if body.APIVersion != "v1" || body.Kind != "DeleteOptions" || body.PropagationPolicy != "Orphan" ||
						body.Preconditions["uid"] != identity.UID || body.Preconditions["resourceVersion"] != identity.ResourceVersion ||
						(tc.dryRun && (len(body.DryRun) != 1 || body.DryRun[0] != "All")) || (!tc.dryRun && len(body.DryRun) != 0) {
						t.Fatalf("unsafe delete body %s", data)
					}
					return "", nil
				default:
					t.Fatalf("unexpected kubectl call %q", args)
					return "", nil
				}
			}
			err := removeReviewedObject(t.Context(), run, "shop", owner, identity, tc.dryRun)
			if tc.wantError && !errors.Is(err, ErrPruneChanged) || !tc.wantError && err != nil || tc.deletes != writes {
				t.Fatalf("expected error=%v and %d deletes, got err=%v and %d deletes", tc.wantError, tc.deletes, err, writes)
			}
		})
	}
}

func livePruneObject(owner, uid, version string) string {
	return `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"old","namespace":"shop","annotations":{"rollops.klarlabs.de/owner":"` +
		owner + `"},"uid":"` + uid + `","resourceVersion":"` + version + `"}}`
}

func TestReviewedPruneRejectsInvalidIdentitiesBeforeKubernetesCalls(t *testing.T) {
	noExec := func(_ context.Context, _ []byte, args ...string) (string, error) {
		t.Fatalf("unsafe object reached kubectl: %q", args)
		return "", nil
	}
	for _, ref := range []PruneObject{
		{APIVersion: "v1", Kind: "ConfigMap", Namespace: "elsewhere", Name: "old"},
		{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop", Name: "../other"},
		{APIVersion: "v1", Kind: "Secret", Namespace: "shop", Name: "old"},
		{APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: "shop", Name: "old"},
		{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "shop", Name: "old"},
	} {
		err := removeReviewedObject(t.Context(), noExec, "shop", "owner", ReviewedPrune{
			Object: ref, UID: "exact-uid", ResourceVersion: "1",
		}, false)
		if !errors.Is(err, ErrPruneChanged) {
			t.Errorf("%+v: %v", ref, err)
		}
	}
}

func TestReviewedPruneResolvesLostAcknowledgment(t *testing.T) {
	const owner = "target-owner"
	const original = "original-uid"
	review := ReviewedPrune{
		Object: PruneObject{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop", Name: "old"},
		UID:    original, ResourceVersion: "821",
	}
	lost := errors.New("delete response lost")
	for _, tc := range []struct {
		name, after string
		want        error
	}{
		{name: "removed"},
		{name: "same incarnation terminating", after: strings.Replace(livePruneObject(owner, original, "822"),
			"\"resourceVersion\"", "\"deletionTimestamp\":\"2026-01-01T00:00:00Z\",\"resourceVersion\"", 1), want: ErrPrunePending},
		{name: "unchanged", after: livePruneObject(owner, original, "821"), want: lost},
		{name: "replaced", after: livePruneObject(owner, "replacement", "822"), want: ErrPruneChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads, deletes int
			run := func(_ context.Context, _ []byte, args ...string) (string, error) {
				switch args[0] {
				case "get":
					reads++
					if reads == 1 {
						return livePruneObject(owner, original, "821"), nil
					}
					return tc.after, nil
				case "delete":
					deletes++
					return "", lost
				default:
					t.Fatalf("unexpected kubectl call %q", args)
					return "", nil
				}
			}
			if err := removeReviewedObject(t.Context(), run, "shop", owner, review, false); !errors.Is(err, tc.want) {
				t.Fatalf("delete returned %v, want %v", err, tc.want)
			}
			if reads != 2 || deletes != 1 {
				t.Fatalf("got %d reads and %d deletes", reads, deletes)
			}
		})
	}
}

func TestPruneCandidatesCompareReleaseInventories(t *testing.T) {
	const namespace = "shop"
	const workload = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: app
spec:
  template:
    spec:
      containers:
      - image: example.test/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
`
	const config = "\n---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: retired}\n"
	const service = "\n---\napiVersion: v1\nkind: Service\nmetadata: {name: current, namespace: shop}\n"
	const volume = "\n---\napiVersion: v1\nkind: PersistentVolumeClaim\nmetadata: {name: protected}\n"
	scope := releaseManifestScope{namespace: namespace, resource: "deployment/app"}
	for _, tc := range []struct {
		name, former, current string
		wantName              string
		wantErr               bool
	}{
		{name: "removed support object", former: workload + service + config, current: workload + service, wantName: "retired"},
		{name: "unchanged identities in different order", former: workload + service + config, current: workload + config + service},
		{name: "current release adds an object", former: workload, current: workload + config},
		{name: "PVC is protected", former: workload + volume, current: workload, wantErr: true},
		{name: "PVC retained", former: workload + volume, current: workload + volume},
		{name: "malformed previous release", former: workload + config + config, current: workload, wantErr: true},
		{name: "namespace escape", former: workload + config, current: strings.ReplaceAll(workload+service, "namespace: shop", "namespace: other"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := scope.pruneCandidates([]byte(tc.former), []byte(tc.current))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("unsafe inventory accepted: %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantName == "" && len(got) != 0 || tc.wantName != "" &&
				(len(got) != 1 || got[0] != (PruneObject{APIVersion: "v1", Kind: "ConfigMap", Namespace: namespace, Name: tc.wantName})) {
				t.Fatalf("unexpected prune candidates: %+v", got)
			}
		})
	}
}

func TestPruneOwnerUsesExactBoundTargetIdentity(t *testing.T) {
	first := releaseOwner("shop/prod/app", "shop", "deployment/app")
	second := releaseOwner("shop-prod-app", "shop", "deployment/app")
	otherWorkload := releaseOwner("shop/prod/app", "shop", "deployment/other")
	if first == second || first == otherWorkload || first == "" {
		t.Fatalf("ambiguous release ownership: %q, %q, %q", first, second, otherWorkload)
	}
	manifest := []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
  annotations:
    rollops.klarlabs.de/owner: fixture
    annotation.example.test/keep: intact
---
apiVersion: v1
kind: Service
metadata:
  name: app
`)
	stamped, err := markManifest(manifest, "shop-prod-app", first)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(stamped), pruneOwnershipAnnotation+": "+first) != 2 ||
		!strings.Contains(string(stamped), "annotation.example.test/keep: intact") ||
		strings.Contains(string(stamped), pruneOwnershipAnnotation+": fixture") {
		t.Fatalf("ownership annotation was not bound to the exact release: %s", stamped)
	}
}

func TestReviewPruneObjectsDryRunsOnlyOwnedRetiredObjects(t *testing.T) {
	const owner = "target-owner"
	old := PruneObject{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop", Name: "old"}
	absent := PruneObject{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop", Name: "absent"}
	k := &kubectlCluster{namespace: "shop", pruneOwner: owner}
	var dryRuns int
	run := func(_ context.Context, data []byte, args ...string) (string, error) {
		switch strings.Join(args, " ") {
		case "get configmaps old -n shop --ignore-not-found -o json":
			return livePruneObject(owner, "original-uid", "821"), nil
		case "get configmaps absent -n shop --ignore-not-found -o json":
			return "", nil
		case "delete --raw /api/v1/namespaces/shop/configmaps/old -f -":
			if !strings.Contains(string(data), `"dryRun":["All"]`) {
				t.Fatalf("planning submitted a live delete: %s", data)
			}
			dryRuns++
			return "", nil
		default:
			t.Fatalf("unexpected kubectl call %q", args)
			return "", nil
		}
	}
	reviews, err := k.reviewPruneObjects(t.Context(), run, []PruneObject{old, absent})
	if err != nil || len(reviews) != 1 || reviews[0] != (ReviewedPrune{Object: old, UID: "original-uid", ResourceVersion: "821"}) || dryRuns != 1 {
		t.Fatalf("got %+v after %d dry runs, err=%v", reviews, dryRuns, err)
	}
}

func TestReviewedPruneChecksAllObjectsBeforeFirstDeletion(t *testing.T) {
	const owner = "target-owner"
	old := PruneObject{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop", Name: "old"}
	later := PruneObject{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop", Name: "later"}
	k := &kubectlCluster{namespace: "shop", pruneOwner: owner}
	run := func(_ context.Context, data []byte, args ...string) (string, error) {
		switch strings.Join(args, " ") {
		case "get configmaps old -n shop --ignore-not-found -o json":
			return livePruneObject(owner, "original-uid", "821"), nil
		case "get configmaps later -n shop --ignore-not-found -o json":
			return strings.Replace(livePruneObject(owner, "replacement", "1"), `"name":"old"`, `"name":"later"`, 1), nil
		default:
			t.Fatalf("replaced object allowed a prior deletion: %q %s", args, data)
			return "", nil
		}
	}
	err := k.applyPruneObjects(t.Context(), run, []ReviewedPrune{
		{Object: old, UID: "original-uid", ResourceVersion: "821"},
		{Object: later, UID: "former", ResourceVersion: "1"},
	})
	if !errors.Is(err, ErrPruneChanged) {
		t.Fatalf("expected changed reviewed identity, got %v", err)
	}
}
