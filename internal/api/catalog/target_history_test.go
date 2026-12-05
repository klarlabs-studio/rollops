package catalog_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/api"
	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	"go.klarlabs.de/rollops/internal/target"
)

func TestTargetHistoryPreservesScopedTransitionsAcrossCutover(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	const ref = "payments/prod/checkout"
	const other = "billing/prod/app"
	now := time.Now().UTC()
	actor := rollout.Identity{Kind: "human", Name: "operator"}
	previous := rollout.Rollout{ID: "original-rollout", TargetRef: ref, Phase: rollout.PhaseDeploying,
		Strategy: rollout.StrategyRolling, Initiator: actor, CreatedAt: now, UpdatedAt: now}
	must(t, db.SaveRollout(ctx, previous))
	previous.Phase, previous.Note, previous.UpdatedAt = rollout.PhasePromoted, "private-unstructured-detail", now.Add(time.Second)
	must(t, db.SaveRollout(ctx, previous))
	another := previous
	another.ID, another.TargetRef = "other-project-rollout", other
	must(t, db.SaveRollout(ctx, another))
	planID, err := identity.NewPlanID(identity.NewGenerator())
	must(t, err)
	deploymentID, err := identity.DeploymentIDForPlan(planID)
	must(t, err)
	storedPlan := previous
	storedPlan.ID = string(planID)
	must(t, db.SaveRollout(ctx, storedPlan))

	policy := security.DefaultRBACPolicy()
	policy.DefineRole(security.Role{Name: "target-reader", Grants: []security.Grant{{
		Perm: security.PermStatus, Scope: security.Scope{TargetRef: ref},
	}}})
	policy.Bind("human:operator", "target-reader")
	eng := engine.New(db, target.Builtin())
	auth := api.TokenAuth{"reader": actor}
	handler := api.New(eng, auth, policy).WithCatalog(catalogapi.New(ctx, eng, db, policy)).Handler()
	list := func(target, token string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		q := url.Values{"page_size": {"1"}}
		if token != "" {
			q.Set("page_token", token)
		}
		r := httptest.NewRequest(http.MethodGet, "/v1/targets/"+url.PathEscape(target)+"/history?"+q.Encode(), nil)
		r.Header.Set("Authorization", "Bearer reader")
		handler.ServeHTTP(w, r)
		return w
	}
	type historyPage struct {
		Records []struct {
			RolloutID    string `json:"rollout_id"`
			DeploymentID string `json:"deployment_id"`
			Phase        string
		}
		NextPageToken string `json:"next_page_token"`
	}
	w := list(ref, "")
	var first historyPage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &first) != nil ||
		len(first.Records) != 1 || first.Records[0].RolloutID != "" || first.Records[0].DeploymentID != string(deploymentID) ||
		first.Records[0].Phase != string(rollout.PhasePromoted) || first.NextPageToken == "" ||
		strings.Contains(w.Body.String(), previous.Note) {
		t.Fatalf("first page = %d %s", w.Code, w.Body)
	}
	w = list(ref, first.NextPageToken)
	var second historyPage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &second) != nil ||
		len(second.Records) != 1 || second.Records[0].RolloutID != previous.ID ||
		second.Records[0].Phase != string(rollout.PhasePromoted) || second.NextPageToken == "" {
		t.Fatalf("second page = %d %s", w.Code, w.Body)
	}
	w = list(ref, second.NextPageToken)
	var third historyPage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &third) != nil ||
		len(third.Records) != 1 || third.Records[0].RolloutID != previous.ID ||
		third.Records[0].Phase != string(rollout.PhaseDeploying) || third.NextPageToken != "" {
		t.Fatalf("third page = %d %s", w.Code, w.Body)
	}
	exact := func(id, target, token, bearer string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		q := url.Values{"rollout_id": {id}, "target_ref": {target}, "page_size": {"1"}}
		if token != "" {
			q.Set("page_token", token)
		}
		r := httptest.NewRequest(http.MethodGet, "/v1/target-history?"+q.Encode(), nil)
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		handler.ServeHTTP(w, r)
		return w
	}
	w = exact(previous.ID, "", "", "reader")
	var exactFirst historyPage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &exactFirst) != nil ||
		len(exactFirst.Records) != 1 || exactFirst.Records[0].RolloutID != previous.ID ||
		exactFirst.Records[0].Phase != string(rollout.PhasePromoted) || exactFirst.NextPageToken == "" ||
		strings.Contains(w.Body.String(), previous.Note) {
		t.Fatalf("exact history first page = %d %s", w.Code, w.Body)
	}
	w = exact(previous.ID, ref, exactFirst.NextPageToken, "reader")
	var exactSecond historyPage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &exactSecond) != nil ||
		len(exactSecond.Records) != 1 || exactSecond.Records[0].RolloutID != previous.ID ||
		exactSecond.Records[0].Phase != string(rollout.PhaseDeploying) || exactSecond.NextPageToken != "" {
		t.Fatalf("exact history second page = %d %s", w.Code, w.Body)
	}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"unknown":      exact("missing-id", "", "", "reader"),
		"unauthorized": exact(another.ID, "", "", "reader"),
		"mismatched":   exact(previous.ID, other, "", "reader"),
	} {
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "NOT_FOUND") {
			t.Errorf("%s exact history = %d %s", name, w.Code, w.Body)
		}
	}
	if w := exact(previous.ID, "", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated exact history = %d %s", w.Code, w.Body)
	}
	if w := exact(string(planID), "", "", "reader"); w.Code != http.StatusBadRequest {
		t.Fatalf("typed plan ID in original rollout filter = %d %s", w.Code, w.Body)
	}
	if w := exact(previous.ID, "", first.NextPageToken, "reader"); w.Code != http.StatusBadRequest {
		t.Fatalf("unrelated page token in exact history = %d %s", w.Code, w.Body)
	}
	if w := list(other, first.NextPageToken); w.Code != http.StatusForbidden {
		t.Fatalf("cross-target history = %d %s", w.Code, w.Body)
	}
	if w := list(ref, "invalid-cursor"); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid page token = %d %s", w.Code, w.Body)
	}
}
