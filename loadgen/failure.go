package loadgen

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"

	"go.temporal.io/sdk/temporal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	PhaseSetup    = "setup"
	PhaseRun      = "run"
	PhaseTeardown = "teardown"
	PhaseVerify   = "verify"
)

type FailureRecord struct {
	Phase     string `json:"phase"`
	Operation string `json:"operation"`
	Code      string `json:"code"`
	Type      string `json:"type"`
	Class     string `json:"class"`
	TextHash  string `json:"textHash"`
}

// Classify uses run for an unspecified or unrecognized phase.
func Classify(phase, operation string, err error) FailureRecord {
	switch phase {
	case PhaseSetup, PhaseRun, PhaseTeardown, PhaseVerify:
	default:
		phase = PhaseRun
	}
	record := FailureRecord{Phase: phase, Operation: operation, Class: "other"}
	if err == nil {
		return record
	}

	// Hash the cause so iteration numbers and other wrapper text do not split a group.
	message := failureMessage(err)
	if st, name := failureStatus(err); st != nil {
		code := st.Code()
		record.Code, record.Type, record.Class = code.String(), name, failureClass(code)
		message = st.Message()
	}
	if record.Type == "" {
		record.Type = temporalFailureType(err)
	}
	switch {
	case errors.As(err, new(*ScenarioNotFoundError)):
		record.Class = "not-found"
	case errors.As(err, new(UsageError)):
		record.Class = "invalid"
	case errors.Is(err, context.DeadlineExceeded), record.Type == "TimeoutError":
		record.Class = "timeout"
	case record.Code == "" && errors.Is(err, context.Canceled), record.Type == "CanceledError":
		record.Class = "cancelled"
	}
	digest := sha256.Sum256([]byte(message))
	record.TextHash = hex.EncodeToString(digest[:8])
	return record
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
