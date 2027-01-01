package catalog

import (
	"context"
	"errors"
	"net/http"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.klarlabs.de/rollops/internal/app/catalog"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

var (
	// ErrUnauthenticated reports a request without a valid authenticated principal.
	ErrUnauthenticated = errors.New("authentication required")
	errInvalid         = errors.New("invalid argument")
	errRoute           = errors.New("route not found")
	errConflict        = errors.New("command conflicts with existing state")
)

type failure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	http    int
	grpc    codes.Code
}

func classify(err error) failure {
	var forbidden security.ErrForbidden
	var requiredHook *config.RequiredDatabaseHookError
	switch {
	case errors.Is(err, ErrUnauthenticated):
		return unauthorized()
	case errors.Is(err, context.Canceled):
		return failure{"CANCELLED", "the request was cancelled", 499, codes.Canceled}
	case errors.Is(err, context.DeadlineExceeded):
		return failure{"DEADLINE_EXCEEDED", "the request deadline elapsed", http.StatusGatewayTimeout, codes.DeadlineExceeded}
	case errors.Is(err, errInvalid), errors.Is(err, catalog.ErrInvalid), errors.Is(err, plan.ErrInvalidSchedule):
		return failure{"INVALID_ARGUMENT", "invalid request fields", http.StatusBadRequest, codes.InvalidArgument}
	case errors.Is(err, errRoute), errors.Is(err, port.ErrNotFound), errors.Is(err, store.ErrNotFound):
		return failure{"NOT_FOUND", "the requested resource or route was not found", http.StatusNotFound, codes.NotFound}
	case errors.As(err, &forbidden):
		return failure{"FORBIDDEN", "the caller cannot perform this operation", http.StatusForbidden, codes.PermissionDenied}
	case errors.Is(err, plan.ErrPlanStale), errors.Is(err, plan.ErrPlanExpired),
		errors.Is(err, plan.ErrPlanTampered), errors.Is(err, engine.ErrPlanChanged):
		return failure{"PLAN_STALE", "the plan is stale or no longer matches", http.StatusConflict, codes.FailedPrecondition}
	case errors.Is(err, plan.ErrPlanNotDue):
		return failure{"PLAN_NOT_DUE", "the scheduled start has not arrived", http.StatusConflict, codes.FailedPrecondition}
	case errors.Is(err, policy.ErrRequirementUnmet), errors.Is(err, engine.ErrStoredPlanApproval):
		return failure{"APPROVAL_REQUIRED", "the plan requires approval", http.StatusPreconditionFailed, codes.FailedPrecondition}
	case errors.Is(err, deploy.ErrPolicyRefused), errors.Is(err, security.ErrFrozen), errors.Is(err, engine.ErrGovernanceDenied):
		return failure{"POLICY_DENIED", "policy denied the operation", http.StatusForbidden, codes.PermissionDenied}
	case errors.As(err, new(*engine.TargetFencedError)):
		// The same code as before; the message now says which fence holds.
		return failure{"CONFLICT", err.Error(), http.StatusConflict, codes.Aborted}
	case errors.As(err, new(*engine.HookRunChangedError)):
		return failure{"DATABASE_HOOK_RUN_CHANGED", err.Error(), http.StatusConflict, codes.Aborted}
	case errors.As(err, new(*engine.HookStillRunningError)):
		var running *engine.HookStillRunningError
		errors.As(err, &running)
		return failure{"DATABASE_HOOK_RUNNING", running.Error(), http.StatusConflict, codes.Aborted}
	case errors.Is(err, port.ErrAlreadyExists), errors.Is(err, port.ErrRevisionConflict), errors.Is(err, errConflict),
		errors.Is(err, deploy.ErrApprovalConflict), errors.Is(err, deploy.ErrApprovalClosed), errors.Is(err, engine.ErrTargetBusy), errors.Is(err, engine.ErrDeploymentState), errors.Is(err, engine.ErrTargetRetired):
		return failure{"CONFLICT", "the request conflicts with existing state", http.StatusConflict, codes.Aborted}
	case errors.Is(err, deploy.ErrArtifactContent):
		return failure{"ARTIFACT_UNAVAILABLE", "the staged artifact could not be verified against its registered digest and size", http.StatusUnprocessableEntity, codes.FailedPrecondition}
	case errors.Is(err, engine.ErrTargetUnavailable):
		return failure{"TARGET_UNAVAILABLE", "the deployment target could not be reached", http.StatusServiceUnavailable, codes.Unavailable}
	case errors.Is(err, engine.ErrExecutionFailed):
		return failure{"EXECUTION_FAILED", "the target operation did not complete", http.StatusBadGateway, codes.FailedPrecondition}
	case errors.As(err, &requiredHook):
		return failure{"CAPABILITY_UNSUPPORTED", requiredHook.Error(), http.StatusUnprocessableEntity, codes.FailedPrecondition}
	case errors.Is(err, deploy.ErrUnsupportedPlan), errors.Is(err, engine.ErrUnsupported), targetv1.IsUnsupported(err):
		return failure{"CAPABILITY_UNSUPPORTED", "the requested combination is unsupported", http.StatusUnprocessableEntity, codes.FailedPrecondition}
	case errors.Is(err, deploy.ErrCrossProject):
		return failure{"INVALID_ARGUMENT", "the release and environment have different projects", http.StatusBadRequest, codes.InvalidArgument}
	case errors.Is(err, security.ErrRateLimited):
		return failure{"POLICY_DENIED", "the caller exceeded a policy limit", http.StatusTooManyRequests, codes.ResourceExhausted}
	case errors.Is(err, engine.ErrVerificationFailed):
		return failure{"VERIFICATION_FAILED", "deployment checks did not pass", http.StatusPreconditionFailed, codes.FailedPrecondition}
	default:
		return failure{"INTERNAL", "the request could not be completed", http.StatusInternalServerError, codes.Internal}
	}
}

func unauthorized() failure {
	return failure{"UNAUTHORIZED", "authentication is required", http.StatusUnauthorized, codes.Unauthenticated}
}

// ErrorDetails returns the stable code and public message shared by catalog transports.
func ErrorDetails(err error) (code, message string) {
	f := classify(err)
	return f.Code, f.Message
}

// HTTPErrorDetails returns the catalog HTTP status and public message.
func HTTPErrorDetails(err error) (int, string) {
	f := classify(err)
	return f.http, f.Message
}

// GRPCError preserves the catalog error code in the standard ErrorInfo detail.
func GRPCError(err error) error {
	if err == nil {
		return nil
	}
	return classify(err).status()
}

// GRPCUnauthorized reports missing or invalid catalog credentials.
func GRPCUnauthorized() error { return unauthorized().status() }

func (f failure) status() error {
	s, err := status.New(f.grpc, f.Message).WithDetails(&errdetails.ErrorInfo{Reason: f.Code, Domain: "rollops.v1"})
	if err != nil {
		return status.Error(f.grpc, f.Message)
	}
	return s.Err()
}
