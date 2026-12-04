package trafficprofile

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/omes/workers/go/harness"
	"go.temporal.io/api/enums/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	sdkclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/mocks"
)

const wfType = "AutomationEmojiGenerationWorkflow"

func testConfig(t *testing.T, mutate func(m map[string]any)) []byte {
	m := map[string]any{
		"time_scale":   0.001,
		"records_path": filepath.Join(t.TempDir(), "rec.jsonl"),
		"schedule":     []string{wfType + ".a", wfType + ".b"},
		"profiles": map[string]any{
			wfType + ".a": map[string]any{"type": wfType, "variant": "a", "input_bytes": 4, "run_timeout_ms": 10, "params": map[string]any{}},
			wfType + ".b": map[string]any{"type": wfType, "variant": "b", "params": map[string]any{},
				"external": []map[string]any{{"offset_ms": 0, "kind": "signal_with_start", "name": "s", "bytes": 3}, {"offset_ms": 1, "kind": "signal", "name": "s2"}, {"offset_ms": 2, "kind": "update", "name": "u", "bytes": 2}}},
		},
	}
	if mutate != nil {
		mutate(m)
	}
	b, err := json.Marshal(m)
	require.NoError(t, err)
	return b
}

func TestConfigValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(map[string]any)
		want   string
	}{
		"missing profile": {func(m map[string]any) { m["schedule"] = []string{"X.y"} }, "no profile"},
		"unregistered": {func(m map[string]any) {
			m["profiles"].(map[string]any)[wfType+".a"].(map[string]any)["type"] = "Nope"
		}, "not registered"},
		"bad scale": {func(m map[string]any) { m["time_scale"] = 0 }, "time_scale"},
	} {
		t.Run(name, func(t *testing.T) {
			err := (&driver{}).init(nil, harness.ProjectInitContext{ConfigJSON: testConfig(t, tc.mutate)})
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func records(t *testing.T, cfg []byte) []record {
	var c projectConfig
	require.NoError(t, json.Unmarshal(cfg, &c))
	data, err := os.ReadFile(c.RecordsPath)
	require.NoError(t, err)
	var out []record
	for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var r record
		require.NoError(t, json.Unmarshal([]byte(l), &r))
		out = append(out, r)
	}
	return out
}

func newRun() *mocks.WorkflowRun {
	r := &mocks.WorkflowRun{}
	r.On("Get", mock.Anything, mock.Anything).Return(nil)
	return r
}

func TestDriverSelectionAndRecords(t *testing.T) {
	cfg := testConfig(t, nil)
	d := &driver{}
	require.NoError(t, d.init(nil, harness.ProjectInitContext{ConfigJSON: cfg}))

	c := &mocks.Client{}
	run := newRun()
	var gotOpts sdkclient.StartWorkflowOptions
	c.On("ExecuteWorkflow", mock.Anything, mock.Anything, wfType, mock.Anything).
		Run(func(a mock.Arguments) { gotOpts = a.Get(1).(sdkclient.StartWorkflowOptions) }).Return(run, nil)
	c.On("SignalWithStartWorkflow", mock.Anything, "e2-"+wfType+"-1", "s", mock.MatchedBy(func(b []byte) bool { return len(b) == 3 }), mock.Anything, wfType, mock.Anything).Return(run, nil)
	c.On("SignalWorkflow", mock.Anything, "e2-"+wfType+"-1", "", "s2", mock.Anything).Return(fmt.Errorf("workflow execution already completed"))
	c.On("DescribeWorkflowExecution", mock.Anything, "e2-"+wfType+"-1", "").Return(&workflowservice.DescribeWorkflowExecutionResponse{
		WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{Status: enums.WORKFLOW_EXECUTION_STATUS_COMPLETED}}, nil)
	h := &mocks.WorkflowUpdateHandle{}
	h.On("Get", mock.Anything, mock.Anything).Return(nil)
	c.On("UpdateWorkflow", mock.Anything, mock.MatchedBy(func(o sdkclient.UpdateWorkflowOptions) bool {
		return o.UpdateName == "u" && o.WaitForStage == sdkclient.WorkflowUpdateStageCompleted
	})).Return(h, nil)

	// iteration 0 -> profile a (plain start); the same iteration under another execution ID gets another workflow ID.
	require.NoError(t, d.run(context.Background(), c, harness.ProjectExecuteContext{Run: harness.ProjectRunMetadata{ExecutionID: "e1"}, TaskQueue: "q", Iteration: 0}))
	require.Equal(t, "e1-"+wfType+"-0", gotOpts.ID)
	require.Equal(t, "q", gotOpts.TaskQueue)
	require.Equal(t, int64(1), int64(gotOpts.WorkflowRunTimeout.Seconds())) // 10 ms * 0.001 floored to 1 s
	// iteration 1 -> profile b
	require.NoError(t, d.run(context.Background(), c, harness.ProjectExecuteContext{Run: harness.ProjectRunMetadata{ExecutionID: "e2"}, TaskQueue: "q", Iteration: 1}))

	recs := records(t, cfg)
	var calls []string
	for _, r := range recs {
		calls = append(calls, r.Call+fmt.Sprint(r.OK))
	}
	require.Equal(t, []string{"starttrue", "signal_with_starttrue", "signalfalse", "updatetrue"}, calls)
	require.Equal(t, "b", recs[1].Variant)
	require.Contains(t, recs[2].Err, "already completed")
	run.AssertNumberOfCalls(t, "Get", 2)
}

func TestDriverTerminatesWhenExternalCallFailsOnRunningWorkflow(t *testing.T) {
	cfg := testConfig(t, nil)
	d := &driver{}
	require.NoError(t, d.init(nil, harness.ProjectInitContext{ConfigJSON: cfg}))
	id := "e3-" + wfType + "-1"
	c := &mocks.Client{}
	c.On("SignalWithStartWorkflow", mock.Anything, id, "s", mock.Anything, mock.Anything, wfType, mock.Anything).Return(newRun(), nil)
	c.On("SignalWorkflow", mock.Anything, id, "", "s2", mock.Anything).Return(fmt.Errorf("unavailable"))
	c.On("DescribeWorkflowExecution", mock.Anything, id, "").Return(&workflowservice.DescribeWorkflowExecutionResponse{
		WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{Status: enums.WORKFLOW_EXECUTION_STATUS_RUNNING}}, nil)
	c.On("TerminateWorkflow", mock.Anything, id, "", mock.Anything).Return(nil)

	err := d.run(context.Background(), c, harness.ProjectExecuteContext{Run: harness.ProjectRunMetadata{ExecutionID: "e3"}, TaskQueue: "q", Iteration: 1})
	require.ErrorContains(t, err, "unavailable")
	c.AssertCalled(t, "TerminateWorkflow", mock.Anything, id, "", mock.Anything)
}
