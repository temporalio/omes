package loadgen

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSummarizeFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		code  string
		typ   string
		class string
	}{
		{name: "deadline status", err: status.Error(codes.DeadlineExceeded, "late"), code: "DeadlineExceeded", class: "timeout"},
		{name: "wrapped status", err: fmt.Errorf("dial: %w", status.Error(codes.Unavailable, "down")), code: "Unavailable", class: "unavailable"},
		{name: "status alongside cancellation", err: errors.Join(status.Error(codes.Unavailable, "down"), context.Canceled), code: "Unavailable", class: "unavailable"},
		{name: "status alongside run deadline", err: errors.Join(status.Error(codes.Unavailable, "down"), context.DeadlineExceeded), code: "Unavailable", class: "unavailable"},
		{name: "status with no matching class", err: status.Error(codes.Internal, "internal"), code: "Internal", class: "other"},
		{name: "unknown status", err: status.Error(codes.Unknown, "unknown"), code: "Unknown", class: "other"},
		{name: "unauthenticated", err: status.Error(codes.Unauthenticated, "auth"), code: "Unauthenticated", class: "permission"},
		{name: "permission denied", err: serviceerror.NewPermissionDenied("forbidden", ""), code: "PermissionDenied", typ: "PermissionDenied", class: "permission"},
		{name: "missing namespace", err: fmt.Errorf("dial: %w", serviceerror.NewNamespaceNotFound("missing")), code: "NotFound", typ: "NamespaceNotFound", class: "not-found"},
		{name: "namespace not active", err: fmt.Errorf("start: %w", serviceerror.NewNamespaceNotActive("ns", "a", "b")), code: "FailedPrecondition", typ: "NamespaceNotActive", class: "not-active"},
		{name: "already exists", err: serviceerror.NewAlreadyExists("duplicate"), code: "AlreadyExists", typ: "AlreadyExists", class: "already-exists"},
		{name: "invalid argument", err: status.Error(codes.InvalidArgument, "invalid"), code: "InvalidArgument", class: "invalid"},
		{name: "invalid input", err: NewUsageError("invalid"), class: "invalid"},
		{name: "cancelled status", err: status.Error(codes.Canceled, "cancelled"), code: "Canceled", class: "cancelled"},
		{name: "wrapped context deadline", err: fmt.Errorf("waiting: %w", context.DeadlineExceeded), class: "timeout"},
		{name: "context cancelled", err: context.Canceled, class: "cancelled"},
		{name: "Temporal cancellation", err: fmt.Errorf("workflow: %w", temporal.NewCanceledError()), typ: "CanceledError", class: "cancelled"},
		{name: "Temporal application failure", err: temporal.NewApplicationError("failed", "Example"), typ: "ApplicationError", class: "other"},
		{name: "untyped text", err: errors.New("permission denied: deadline exceeded"), class: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := SummarizeFailure("setup", "dial", tc.err)
			require.Regexp(t, `^[0-9a-f]{16}$`, got.TextHash)
			require.Equal(t, FailureSummary{
				Phase: "setup", Operation: "dial", Code: tc.code, Type: tc.typ, Class: tc.class, TextHash: got.TextHash,
			}, got)
		})
	}
}

func TestFailureSummaryJSON(t *testing.T) {
	summary := SummarizeFailure("run", "execute-iteration", fmt.Errorf("iteration 1 failed: %w", errors.New("abc")))
	data, err := json.Marshal(summary)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"phase":"run", "operation":"execute-iteration", "code":"", "type":"", "class":"other",
		"textHash":"ba7816bf8f01cfea"
	}`, string(data))
	require.Equal(t, summary.TextHash, SummarizeFailure("run", "execute-iteration", errors.New("abc")).TextHash)
	require.NotEqual(t, summary.TextHash, SummarizeFailure("run", "execute-iteration", errors.New("def")).TextHash)
}

func TestSummarizeFailureHashesThePrimaryCause(t *testing.T) {
	down := status.Error(codes.Unavailable, "down")

	joined := SummarizeFailure("run", "execute-iteration", errors.Join(down, context.DeadlineExceeded))

	require.Equal(t, SummarizeFailure("run", "execute-iteration", down), joined)
}

func TestSummarizeFailureUsesTheInnermostOperation(t *testing.T) {
	cause := status.Error(codes.Unavailable, "down")
	inner := InOperation(PhaseSetup, "register-search-attributes", cause)
	outer := InOperation(PhaseRun, "execute-scenario", fmt.Errorf("failed scenario: %w", inner))

	for _, tc := range []struct {
		name          string
		err           error
		phase, action string
	}{
		{name: "untagged keeps the arguments", err: cause, phase: PhaseVerify, action: "fallback"},
		{name: "tagged", err: inner, phase: PhaseSetup, action: "register-search-attributes"},
		{name: "innermost wins", err: outer, phase: PhaseSetup, action: "register-search-attributes"},
		{name: "joined falls back to the tag", err: errors.Join(context.DeadlineExceeded, inner), phase: PhaseSetup, action: "register-search-attributes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := SummarizeFailure(PhaseVerify, "fallback", tc.err)

			require.Equal(t, tc.phase, got.Phase)
			require.Equal(t, tc.action, got.Operation)
		})
	}
	require.Equal(t, cause.Error(), inner.Error())
	require.Equal(t, fmt.Errorf("failed scenario: %w", inner).Error(), outer.Error())
}
