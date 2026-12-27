package ui

import (
	"context"
	"io"
	"mime"
	"net/http"

	"go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func (s *Server) catalogCaller(w http.ResponseWriter, r *http.Request) (context.Context, bool) {
	actor, ok := identityFrom(r.Context())
	if !ok || actor.Name == "" || actor.Kind == "" {
		writeErr(w, http.StatusUnauthorized, "authentication required")
		return nil, false
	}
	if s.catalog == nil {
		writeErr(w, http.StatusNotImplemented, "deployment catalog unavailable")
		return nil, false
	}
	return catalog.WithCaller(r.Context(), actor), true
}

func (s *Server) apiPlan(w http.ResponseWriter, r *http.Request) {
	ctx, ok := s.catalogCaller(w, r)
	if !ok {
		return
	}
	p, err := s.catalog.GetPlan(ctx, &pb.GetPlanRequest{Id: r.PathValue("id")})
	writeCatalogResult(w, p, err)
}

func (s *Server) apiPlanReview(w http.ResponseWriter, r *http.Request) {
	ctx, ok := s.catalogCaller(w, r)
	if !ok {
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeErr(w, http.StatusUnsupportedMediaType, "review requires application/json")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	var review pb.ReviewPlanRequest
	if err != nil || protojson.Unmarshal(data, &review) != nil || review.GetPlanId() != "" {
		writeErr(w, http.StatusBadRequest, "invalid review request")
		return
	}
	review.PlanId = r.PathValue("id")
	approval, err := s.catalog.ReviewPlan(ctx, &review)
	writeCatalogResult(w, approval, err)
}

func (s *Server) apiVerifyDeployment(w http.ResponseWriter, r *http.Request) {
	ctx, ok := s.catalogCaller(w, r)
	if !ok {
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeErr(w, http.StatusUnsupportedMediaType, "verification requires application/json")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	var verify pb.VerifyDeploymentRequest
	if err != nil || protojson.Unmarshal(data, &verify) != nil || verify.GetDeploymentId() != "" {
		writeErr(w, http.StatusBadRequest, "invalid verification request")
		return
	}
	verify.DeploymentId = r.PathValue("id")
	result, err := s.catalog.VerifyDeployment(ctx, &verify)
	writeCatalogResult(w, result, err)
}

func readPlanCommand(w http.ResponseWriter, r *http.Request, request proto.Message) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeErr(w, http.StatusUnsupportedMediaType, "plan command requires application/json")
		return false
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil || protojson.Unmarshal(data, request) != nil {
		writeErr(w, http.StatusBadRequest, "invalid plan command")
		return false
	}
	return true
}

func (s *Server) apiRetirementPlan(w http.ResponseWriter, r *http.Request) {
	ctx, ok := s.catalogCaller(w, r)
	if !ok {
		return
	}
	var request pb.CreateRetirementPlanRequest
	if !readPlanCommand(w, r, &request) {
		return
	}
	if request.GetDeploymentId() != "" {
		writeErr(w, http.StatusBadRequest, "use the deployment ID in the path")
		return
	}
	request.DeploymentId = r.PathValue("id")
	p, err := s.catalog.CreateRetirementPlan(ctx, &request)
	writeCatalogResult(w, p, err)
}

func (s *Server) apiExecuteRetirement(w http.ResponseWriter, r *http.Request) {
	ctx, ok := s.catalogCaller(w, r)
	if !ok {
		return
	}
	var request pb.ExecuteRetirementRequest
	if !readPlanCommand(w, r, &request) {
		return
	}
	if request.GetPlanId() != "" {
		writeErr(w, http.StatusBadRequest, "use the plan ID in the path")
		return
	}
	request.PlanId = r.PathValue("id")
	receipt, err := s.catalog.ExecuteRetirement(ctx, &request)
	writeCatalogResult(w, receipt, err)
}

// apiRelinquishmentPlan plans ending management of a target without
// deleting anything (#417). The receipt is read like a retirement's.
func (s *Server) apiRelinquishmentPlan(w http.ResponseWriter, r *http.Request) {
	ctx, ok := s.catalogCaller(w, r)
	if !ok {
		return
	}
	var request pb.CreateRelinquishmentPlanRequest
	if !readPlanCommand(w, r, &request) {
		return
	}
	if request.GetDeploymentId() != "" {
		writeErr(w, http.StatusBadRequest, "use the deployment ID in the path")
		return
	}
	request.DeploymentId = r.PathValue("id")
	p, err := s.catalog.CreateRelinquishmentPlan(ctx, &request)
	writeCatalogResult(w, p, err)
}

func (s *Server) apiExecuteRelinquishment(w http.ResponseWriter, r *http.Request) {
	ctx, ok := s.catalogCaller(w, r)
	if !ok {
		return
	}
	var request pb.ExecuteRelinquishmentRequest
	if !readPlanCommand(w, r, &request) {
		return
	}
	if request.GetPlanId() != "" {
		writeErr(w, http.StatusBadRequest, "use the plan ID in the path")
		return
	}
	request.PlanId = r.PathValue("id")
	receipt, err := s.catalog.ExecuteRelinquishment(ctx, &request)
	writeCatalogResult(w, receipt, err)
}

func (s *Server) apiGetRetirement(w http.ResponseWriter, r *http.Request) {
	ctx, ok := s.catalogCaller(w, r)
	if !ok {
		return
	}
	receipt, err := s.catalog.GetRetirement(ctx, &pb.GetRetirementRequest{PlanId: r.PathValue("id")})
	writeCatalogResult(w, receipt, err)
}

func (s *Server) apiReactivationPlan(w http.ResponseWriter, r *http.Request) {
	ctx, ok := s.catalogCaller(w, r)
	if !ok {
		return
	}
	var request pb.CreatePlanRequest
	if !readPlanCommand(w, r, &request) {
		return
	}
	if request.GetEnvironmentId() != "" || request.GetReactivatesRetirementPlanId() == "" {
		writeErr(w, http.StatusBadRequest, "use the environment ID in the path and supply the completed retirement plan ID")
		return
	}
	request.EnvironmentId = r.PathValue("id")
	p, err := s.catalog.CreatePlan(ctx, &request)
	writeCatalogResult(w, p, err)
}

func (s *Server) apiExecuteReactivation(w http.ResponseWriter, r *http.Request) {
	ctx, ok := s.catalogCaller(w, r)
	if !ok {
		return
	}
	var request pb.ApplyPlanRequest
	if !readPlanCommand(w, r, &request) {
		return
	}
	if request.GetPlanId() != "" {
		writeErr(w, http.StatusBadRequest, "use the plan ID in the path")
		return
	}
	request.PlanId = r.PathValue("id")
	p, err := s.catalog.GetPlan(ctx, &pb.GetPlanRequest{Id: request.PlanId})
	if err != nil {
		writeCatalogResult(w, nil, err)
		return
	}
	if p.GetReactivatesRetirementPlanId() == "" {
		writeErr(w, http.StatusBadRequest, "a reviewed reactivation plan is required")
		return
	}
	deployment, err := s.catalog.ApplyPlan(ctx, &request)
	writeCatalogResult(w, deployment, err)
}

func writeCatalogResult(w http.ResponseWriter, result proto.Message, err error) {
	if err != nil {
		code, message := catalog.HTTPErrorDetails(err)
		writeErr(w, code, message)
		return
	}
	data, err := (protojson.MarshalOptions{EmitDefaultValues: true}).Marshal(result)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not encode catalog response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}
