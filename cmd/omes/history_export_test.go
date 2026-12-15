package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	common "go.temporal.io/api/common/v1"
	enums "go.temporal.io/api/enums/v1"
	history "go.temporal.io/api/history/v1"
	workflow "go.temporal.io/api/workflow/v1"
	ws "go.temporal.io/api/workflowservice/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/temporalio/omes/loadgen"
)

var errScenarioFailed = errors.New("injected scenario failure")

func init() {
	// Omes names scenarios after the file that registers them.
	loadgen.MustRegisterScenario(loadgen.Scenario{ExecutorFn: func() loadgen.Executor {
		return loadgen.ExecutorFunc(func(context.Context, loadgen.ScenarioInfo) error {
			return errScenarioFailed
		})
	}})
}

func TestHistoryExportOnScenarioFailure(t *testing.T) {
	t.Setenv("TEMPORAL_OMES_AUTH_HEADER", "")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	ws.RegisterWorkflowServiceServer(server, &historyService{})
	t.Cleanup(server.Stop)
	go server.Serve(listener)

	runner := newRunner("history_export_test")
	runner.clientOptions.Address = listener.Addr().String()
	runner.clientOptions.Namespace = "default"
	runner.logger = zap.NewNop().Sugar()
	runner.exportHistoriesDir = t.TempDir()
	runner.exportHistoriesFilter = "failed"

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.ErrorIs(t, runner.run(ctx), errScenarioFailed)

	files, err := filepath.Glob(filepath.Join(runner.exportHistoriesDir, "histories-*", "wf@run.json"))
	require.NoError(t, err)
	require.Len(t, files, 1, "expected the requested history even though the scenario failed")
	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	var got history.History
	require.NoError(t, protojson.Unmarshal(data, &got))
	require.Len(t, got.Events, 1)
	require.Equal(t, enums.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED, got.Events[0].EventType)
}

// Stub only the Temporal calls needed to dial and export a single history.
type historyService struct {
	ws.UnimplementedWorkflowServiceServer
}

func (*historyService) GetSystemInfo(context.Context, *ws.GetSystemInfoRequest) (*ws.GetSystemInfoResponse, error) {
	return &ws.GetSystemInfoResponse{}, nil
}
func (*historyService) ListWorkflowExecutions(context.Context, *ws.ListWorkflowExecutionsRequest) (*ws.ListWorkflowExecutionsResponse, error) {
	return &ws.ListWorkflowExecutionsResponse{Executions: []*workflow.WorkflowExecutionInfo{{
		Execution: &common.WorkflowExecution{WorkflowId: "wf", RunId: "run"}, Status: enums.WORKFLOW_EXECUTION_STATUS_FAILED,
	}}}, nil
}
func (*historyService) GetWorkflowExecutionHistory(context.Context, *ws.GetWorkflowExecutionHistoryRequest) (*ws.GetWorkflowExecutionHistoryResponse, error) {
	return &ws.GetWorkflowExecutionHistoryResponse{History: &history.History{Events: []*history.HistoryEvent{{
		EventId: 1, EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED,
	}}}}, nil
}
