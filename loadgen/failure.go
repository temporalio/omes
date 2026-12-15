package loadgen

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The phases of a run in which a failure can happen.
const (
	PhaseSetup    = "setup"
	PhaseRun      = "run"
	PhaseTeardown = "teardown"
	PhaseVerify   = "verify"
)

// FailureSummary describes a failure without its text: where it happened, what kind it is and a hash that groups
// equal messages. It complements [IterationFailure], which keeps the message of one failed iteration and stops at a
// limit. A summary also covers failures that are not iterations, such as a failed dial during setup.
type FailureSummary struct {
	Phase     string `json:"phase"`
	Operation string `json:"operation"`
	// Code is the gRPC status code name, empty when the error carries none.
	Code string `json:"code"`
	// Type is the Temporal service error or failure type name, empty when unknown.
	Type string `json:"type"`
	// Class is one of timeout, unavailable, not-active, not-found, already-exists, permission, invalid, cancelled or other.
	Class string `json:"class"`
	// TextHash identifies the message of the primary cause without publishing it.
	TextHash string `json:"textHash"`
}

// OperationError tags an error with the phase and operation it happened in. Its text is the wrapped error's, so
// logs do not change.
type OperationError struct {
	phase     string
	operation string
	err       error
}

// InOperation tags err with the phase and operation it happened in.
func InOperation(phase, operation string, err error) error {
	return &OperationError{phase: phase, operation: operation, err: err}
}

func (e *OperationError) Error() string { return e.err.Error() }
func (e *OperationError) Unwrap() error { return e.err }

// operationOf returns the innermost operation err passed through, since the one nearest the failure is the most
// precise. An error that joins several causes has no single chain, so it falls back to the first tag found.
func operationOf(err error) *OperationError {
	var found *OperationError
	for current := err; current != nil; current = errors.Unwrap(current) {
		if tagged, ok := current.(*OperationError); ok {
			found = tagged
		}
	}
	if found == nil {
		errors.As(err, &found)
	}
	return found
}

// SummarizeFailure describes err. An error that joins several causes is described by one primary cause, chosen by
// precedence: our usage and not-found errors, then an error with a status, then a Temporal failure, then a context
// error. So a run deadline joined with an unavailable server reads as unavailable, with that cause's message hashed.
// The phase and operation are those of the innermost [OperationError] in err, else the arguments. An unspecified or
// unrecognized phase is reported as run.
func SummarizeFailure(phase, operation string, err error) FailureSummary {
	if tagged := operationOf(err); tagged != nil {
		phase, operation = tagged.phase, tagged.operation
	}
	switch phase {
	case PhaseSetup, PhaseRun, PhaseTeardown, PhaseVerify:
	default:
		phase = PhaseRun
	}
	summary := FailureSummary{Phase: phase, Operation: operation, Class: "other"}
	if err == nil {
		return summary
	}

	// Hash the cause so iteration numbers and other wrapper text do not split a group.
	message := failureMessage(err)
	st, name := failureStatus(err)
	if st != nil {
		summary.Code, summary.Type, summary.Class = st.Code().String(), name, failureClass(st.Code())
		message = st.Message()
	}
	if summary.Type == "" {
		summary.Type = temporalFailureType(err)
	}
	switch {
	case errors.As(err, new(*ScenarioNotFoundError)):
		summary.Class = "not-found"
	case errors.As(err, new(UsageError)):
		summary.Class = "invalid"
	case errors.As(err, new(*serviceerror.NamespaceNotActive)):
		// A handover, not a bad request, though the server reports it as a failed precondition.
		summary.Class = "not-active"
	case st != nil:
		// The status already decided the class; a context error joined to it only says when the run ended.
	case errors.Is(err, context.DeadlineExceeded), summary.Type == "TimeoutError":
		summary.Class = "timeout"
	case errors.Is(err, context.Canceled), summary.Type == "CanceledError":
		summary.Class = "cancelled"
	}
	digest := sha256.Sum256([]byte(message))
	summary.TextHash = hex.EncodeToString(digest[:8])
	return summary
}

func failureStatus(err error) (*status.Status, string) {
	// Temporal service errors expose Status instead of the gRPC GRPCStatus method.
	var serviceErr interface{ Status() *status.Status }
	if errors.As(err, &serviceErr) {
		typ := reflect.TypeOf(serviceErr)
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if typ.PkgPath() == "go.temporal.io/api/serviceerror" {
			return serviceErr.Status(), typ.Name()
		}
	}
	var grpcErr interface{ GRPCStatus() *status.Status }
	if errors.As(err, &grpcErr) {
		return grpcErr.GRPCStatus(), ""
	}
	return nil, ""
}

func temporalFailureType(err error) string {
	switch {
	case errors.As(err, new(*temporal.TimeoutError)):
		return "TimeoutError"
	case errors.As(err, new(*temporal.CanceledError)):
		return "CanceledError"
	case errors.As(err, new(*temporal.ApplicationError)):
		return "ApplicationError"
	case errors.As(err, new(*temporal.TerminatedError)):
		return "TerminatedError"
	case errors.As(err, new(*temporal.PanicError)):
		return "PanicError"
	case errors.As(err, new(*temporal.ServerError)):
		return "ServerError"
	case errors.As(err, new(*temporal.ActivityError)):
		return "ActivityError"
	case errors.As(err, new(*temporal.ChildWorkflowExecutionError)):
		return "ChildWorkflowExecutionError"
	case errors.As(err, new(*temporal.WorkflowExecutionError)):
		return "WorkflowExecutionError"
	default:
		return ""
	}
}

func failureClass(code codes.Code) string {
	switch code {
	case codes.DeadlineExceeded:
		return "timeout"
	case codes.Unavailable:
		return "unavailable"
	case codes.NotFound:
		return "not-found"
	case codes.AlreadyExists:
		return "already-exists"
	case codes.PermissionDenied, codes.Unauthenticated:
		return "permission"
	case codes.InvalidArgument, codes.FailedPrecondition, codes.OutOfRange:
		return "invalid"
	case codes.Canceled:
		return "cancelled"
	default:
		return "other"
	}
}

func failureMessage(err error) string {
	for {
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			if causes := joined.Unwrap(); len(causes) == 1 {
				err = causes[0]
				continue
			}
		}
		cause := errors.Unwrap(err)
		if cause == nil {
			return err.Error()
		}
		err = cause
	}
}
