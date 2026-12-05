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
