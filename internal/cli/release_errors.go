package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/status"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
)

type commandError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	ResourceID string `json:"resource_id,omitempty"`
	machine    bool
}

func (e *commandError) Error() string { return e.Message }

func invalid(message string) *commandError {
	return &commandError{Code: "INVALID_ARGUMENT", Message: message}
}

func publicError(err error) *commandError {
	var problem *commandError
	if errors.As(err, &problem) {
		return problem
	}
	if remote, ok := status.FromError(err); ok {
		for _, detail := range remote.Details() {
			if info, ok := detail.(*errdetails.ErrorInfo); ok && info.GetDomain() == "rollops.v1" {
				return &commandError{Code: info.GetReason(), Message: remote.Message()}
			}
		}
		return &commandError{Code: "DAEMON_ERROR", Message: "the daemon request failed"}
	}
	code, message := catalogapi.ErrorDetails(err)
	return &commandError{Code: code, Message: message}
}

// ReportError reports a command failure and returns the CLI exit code.
// Machine results go to stdout. Human errors and diagnostics go to stderr.
func ReportError(stdout, stderr io.Writer, err error) int {
	var problem *commandError
	if !errors.As(err, &problem) {
		_, _ = fmt.Fprintln(stderr, "rollops:", err)
		return 1
	}
	switch {
	case problem.machine:
		_ = json.NewEncoder(stdout).Encode(struct {
			Error *commandError `json:"error"`
		}{problem})
	case problem.ResourceID != "":
		_, _ = fmt.Fprintf(stderr, "rollops: %s (%s)\n", problem.Message, problem.ResourceID)
	default:
		_, _ = fmt.Fprintln(stderr, "rollops:", problem.Message)
	}
	switch problem.Code {
	case "INVALID_ARGUMENT", "ARTIFACT_UNAVAILABLE", "NOT_FOUND", "CAPABILITY_UNSUPPORTED", "PLAN_STALE", "CONFLICT":
		return 2
	case "FORBIDDEN", "UNAUTHORIZED", "POLICY_DENIED":
		return 3
	case "APPROVAL_REQUIRED":
		return 4
	case "VERIFICATION_FAILED":
		return 5
	case "EXECUTION_FAILED":
		return 6
	default:
		return 1
	}
}

// StartupError formats startup failures like typed command errors when needed.
func StartupError(args []string, err error, message string) error {
	if len(args) == 0 || !IsTypedCommand(args[0]) {
		return err
	}
	return &commandError{Code: "STARTUP_FAILED", Message: message, machine: requestsJSON(args[1:])}
}
