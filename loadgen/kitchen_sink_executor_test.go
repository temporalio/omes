package loadgen_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/temporalio/omes/clioptions"
	. "github.com/temporalio/omes/internal/workertest"
	. "github.com/temporalio/omes/loadgen"
	. "github.com/temporalio/omes/loadgen/kitchensink"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

var (
	sdks = []clioptions.Language{
		clioptions.LangGo,
		clioptions.LangJava,
		clioptions.LangPython,
		clioptions.LangRuby,
		clioptions.LangRust,
		clioptions.LangTypeScript,
		clioptions.LangDotNet,
	}
	onlySDK   = os.Getenv("SDK")
	javaMutex sync.Mutex

	nexusUnsupportedSDKs = map[clioptions.Language]string{}

	nexusWorkflowActionUnsupportedSDKs = map[clioptions.Language]string{}

	nexusActivityUnsupportedSDKs = map[clioptions.Language]string{}

	standaloneNexusUnsupportedSDKs = map[clioptions.Language]string{}

	standaloneActivityOperatorCommandsUnsupportedSDKs = map[clioptions.Language]string{}
)

type testCase struct {
	name                    string
	onlySDKs                []clioptions.Language
	testInput               *TestInput
	historyMatcher          HistoryMatcher
	firstRunHistoryMatcher  HistoryMatcher
	childHistoryMatcher     HistoryMatcher
	expectedUnsupportedErrs map[clioptions.Language]string
	expectedWorkflowError   string
	expectedWorkflowOutput  *common.Payload
	noWorkflowTimeout       bool
	// These cases serve Nexus operations from the worker under test, so they
	// need an SDK that can handle Nexus operations, not just call them.
	requiresNativeNexusHandler bool
}

// TestKitchenSink tests specific kitchensink features across SDKs.
// Use the `SDK` environment variable to run only a specific SDK.
func TestKitchenSink(t *testing.T) {
	if os.Getenv("CI") != "" && onlySDK == "" {
		t.Skip("Skipping kitchensink test in CI without specific SDK set")
	}

	var only clioptions.Language
	if onlySDK != "" {
		require.NoError(t, only.Set(onlySDK), "invalid SDK env var")
	}

	var enabledSDKs []clioptions.Language
	for _, sdk := range sdks {
		if only != "" && sdk != only {
			continue // not using t.Skip as it's too noisy
		}
		enabledSDKs = append(enabledSDKs, sdk)
	}
	require.NotEmpty(t, enabledSDKs, "SDK=%q matches no known SDK", onlySDK)

	server := StartDevServer(t, WithDynamicConfig(map[string]any{
		// Enable StartNexusOperationExecution for the standalone-nexus subtests.
		"nexusoperation.enableStandalone": true,
		// Standalone Nexus system callbacks require CHASM callbacks.
		"history.enableCHASMCallbacks": true,
		// Nexus Signals rely on CHASM signal backlinks.
		"history.enableCHASMSignalBacklinks": true,
		// Nexus Updates rely on CHASM update callbacks.
		"history.enableUpdateCallbacks": true,
		// Enable StartActivityExecution for the standalone-activity subtest.
		"activity.enableStandalone":                        true,
		"activity.enableCallbacks":                         true,
		"history.enableStandaloneActivityOperatorCommands": true,
	}))

	testEnvironments := make(map[clioptions.Language]*TestEnvironment, len(enabledSDKs))
	for _, sdk := range enabledSDKs {
		testEnvironments[sdk] = SetupTestEnvironment(t,
			WithDevServer(server),
			WithNamespace(fmt.Sprintf("kitchensink-%s", sdk)),
		)
	}

	// Default workflow execution timeout for tests
	defaultWorkflowTimeout := 30 * time.Second

	binaryChildInput, err := converter.NewProtoPayloadConverter().ToPayload(&WorkflowInput{
		InitialActions: ListActionSet(NewEmptyReturnResultAction()),
	})
	require.NoError(t, err)

	for _, tc := range []testCase{
		{
			name: "TimerAction",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						&Action{
							Variant: &Action_Timer{
								Timer: &TimerAction{
									Milliseconds: 1,
									AwaitableChoice: &AwaitableChoice{
										Condition: &AwaitableChoice_WaitFinish{
											WaitFinish: &emptypb.Empty{},
										},
									},
								},
							},
						}),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				TimerStarted {"startToFireTimeout":"0.001s"}
				TimerFired`),
		},
		{
			name: "ReturnResult",
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				NewReturnResultAction(ConvertToPayload("workflow-result")),
			)}},
			historyMatcher:         PartialHistoryMatcher(`WorkflowExecutionCompleted`),
			expectedWorkflowOutput: ConvertToPayload("workflow-result"),
		},
		{
			name: "ExecActivity/Noop",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						&Action{
							Variant: &Action_ExecActivity{
								ExecActivity: &ExecuteActivityAction{
									ActivityType: &ExecuteActivityAction_Noop{
										Noop: &emptypb.Empty{},
									},
									ScheduleToCloseTimeout: durationpb.New(10 * time.Second),
									ScheduleToStartTimeout: durationpb.New(9 * time.Second),
									StartToCloseTimeout:    durationpb.New(8 * time.Second),
								},
							},
						}),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"noop"},"scheduleToCloseTimeout":"10s","scheduleToStartTimeout":"9s","startToCloseTimeout":"8s"}
				ActivityTaskStarted
				ActivityTaskCompleted`),
		},
		{
			name:     "ExecActivity/DisableEager",
			onlySDKs: []clioptions.Language{clioptions.LangPython},
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				&Action{Variant: &Action_ExecActivity{ExecActivity: &ExecuteActivityAction{
					ActivityType:        &ExecuteActivityAction_Noop{Noop: &emptypb.Empty{}},
					StartToCloseTimeout: durationpb.New(5 * time.Second),
					Locality: &ExecuteActivityAction_Remote{
						Remote: &RemoteActivityOptions{DoNotEagerlyExecute: true},
					},
				}}},
			)}},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled
				ActivityTaskStarted
				ActivityTaskCompleted`),
		},
		{
			name:     "ExecActivity/FractionalTimeout",
			onlySDKs: []clioptions.Language{clioptions.LangPython},
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				&Action{Variant: &Action_ExecActivity{ExecActivity: &ExecuteActivityAction{
					ActivityType: &ExecuteActivityAction_Timeout{
						Timeout: &ExecuteActivityAction_TimeoutActivity{
							FailAttempts:    1,
							FailureDuration: durationpb.New(2900 * time.Millisecond),
							SuccessDuration: durationpb.New(200 * time.Millisecond),
						},
					},
					StartToCloseTimeout: durationpb.New(2400 * time.Millisecond),
					RetryPolicy: &common.RetryPolicy{
						InitialInterval: durationpb.New(100 * time.Millisecond),
						MaximumAttempts: 2,
					},
				}}},
			)}},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"timeout"}}
				ActivityTaskStarted {"attempt":2}
				ActivityTaskCompleted`),
		},
		{
			name: "ExecActivity/GenericNoop",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						GenericActivity("noop", DefaultLocalActivity),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`MarkerRecorded`),
		},
		{
			name:     "ExecActivity/PriorityAndFairness",
			onlySDKs: []clioptions.Language{clioptions.LangDotNet, clioptions.LangJava, clioptions.LangPython, clioptions.LangGo, clioptions.LangTypeScript},
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				&Action{Variant: &Action_ExecActivity{ExecActivity: &ExecuteActivityAction{
					ActivityType:        &ExecuteActivityAction_Noop{Noop: &emptypb.Empty{}},
					StartToCloseTimeout: durationpb.New(5 * time.Second),
					Priority:            &common.Priority{PriorityKey: 1},
					FairnessKey:         "tenant-a",
					FairnessWeight:      2,
				}}},
			)}},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"noop"},"priority":{"priorityKey":1,"fairnessKey":"tenant-a","fairnessWeight":2}}
				ActivityTaskStarted
				ActivityTaskCompleted`),
		},
		{
			name:     "ExecActivity/RustPriorityAndFairness",
			onlySDKs: []clioptions.Language{clioptions.LangRust},
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				&Action{Variant: &Action_ExecActivity{ExecActivity: &ExecuteActivityAction{
					ActivityType:        &ExecuteActivityAction_Noop{Noop: &emptypb.Empty{}},
					StartToCloseTimeout: durationpb.New(5 * time.Second),
					Priority:            &common.Priority{PriorityKey: 1},
					FairnessKey:         "tenant-a",
					FairnessWeight:      2,
				}}},
			)}},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"priority":{"priorityKey":1,"fairnessKey":"tenant-a","fairnessWeight":2}}`),
		},
		{
			name:     "ExecChildWorkflow/BinaryInput",
			onlySDKs: []clioptions.Language{clioptions.LangRust},
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				&Action{Variant: &Action_ExecChildWorkflow{ExecChildWorkflow: &ExecuteChildWorkflowAction{
					WorkflowId:   "rust-binary-input-child",
					WorkflowType: "kitchenSink",
					Input:        []*common.Payload{binaryChildInput},
				}}},
			)}},
			historyMatcher: PartialHistoryMatcher(`
				ChildWorkflowExecutionCompleted`),
		},
		{
			name:     "UpsertSearchAttributes",
			onlySDKs: []clioptions.Language{clioptions.LangRust},
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				&Action{Variant: &Action_UpsertSearchAttributes{UpsertSearchAttributes: &UpsertSearchAttributesAction{
					SearchAttributes: map[string]*common.Payload{
						"KS_Int":     ConvertToPayload(42),
						"KS_Keyword": ConvertToPayload("value"),
					},
				}}},
			)}},
			historyMatcher: PartialHistoryMatcher(`
				UpsertWorkflowSearchAttributes {"searchAttributes":{"indexedFields":{"KS_Int":{"data":"NDI="},"KS_Keyword":{"data":"InZhbHVlIg=="}}}}
				WorkflowExecutionCompleted`),
		},
		{
			name: "ExecActivity/Noop (local)",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						&Action{
							Variant: &Action_ExecActivity{
								ExecActivity: &ExecuteActivityAction{
									ActivityType: &ExecuteActivityAction_Noop{
										Noop: &emptypb.Empty{},
									},
									Locality: &ExecuteActivityAction_IsLocal{
										IsLocal: &emptypb.Empty{},
									},
									StartToCloseTimeout: durationpb.New(5 * time.Second),
								},
							},
						}),
				},
			},
			historyMatcher: FullHistoryMatcher(`
				WorkflowExecutionStarted
				WorkflowTaskScheduled
				WorkflowTaskStarted
				WorkflowTaskCompleted
				MarkerRecorded  			# fields across SDKs vary here
				WorkflowExecutionCompleted`),
		},
		{
			name: "ExecActivity/HeartbeatIntervalAfterTimeout",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						&Action{
							Variant: &Action_ExecActivity{
								ExecActivity: &ExecuteActivityAction{
									ActivityType: &ExecuteActivityAction_Heartbeat{
										Heartbeat: &ExecuteActivityAction_HeartbeatTimeoutActivity{
											FailAttempts:      1,
											SuccessDuration:   durationpb.New(5 * time.Second),
											FailureDuration:   durationpb.New(5 * time.Second),
											HeartbeatInterval: durationpb.New(100 * time.Millisecond),
										},
									},
									ScheduleToCloseTimeout: durationpb.New(20 * time.Second),
									StartToCloseTimeout:    durationpb.New(10 * time.Second),
									HeartbeatTimeout:       durationpb.New(2 * time.Second),
								},
							},
						},
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"heartbeat"}}
				ActivityTaskStarted
				ActivityTaskCompleted`),
		},
		{
			name: "ExecActivity/ExecChildWorkflow",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						&Action{
							Variant: &Action_ExecChildWorkflow{
								ExecChildWorkflow: &ExecuteChildWorkflowAction{
									WorkflowId:   "my-child",
									WorkflowType: "kitchenSink",
									Input: []*common.Payload{
										ConvertToPayload(&WorkflowInput{
											InitialActions: ListActionSet(
												NewReturnResultAction(ConvertToPayload("child-result")),
											),
										})},
								},
							},
						}),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				StartChildWorkflowExecutionInitiated {"workflowId":"my-child"}
				ChildWorkflowExecutionStarted
				WorkflowTaskScheduled
				WorkflowTaskStarted
				WorkflowTaskCompleted
				ChildWorkflowExecutionCompleted
			`),
		},
		{
			name:     "ExecChildWorkflow/GeneratedOptions",
			onlySDKs: []clioptions.Language{clioptions.LangGo, clioptions.LangPython},
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				&Action{Variant: &Action_ExecChildWorkflow{ExecChildWorkflow: &ExecuteChildWorkflowAction{
					WorkflowId:   "child-options",
					WorkflowType: "kitchenSink",
					Input: []*common.Payload{ConvertToPayload(&WorkflowInput{InitialActions: ListActionSet(
						NewEmptyReturnResultAction(),
					)})},
					WorkflowExecutionTimeout: durationpb.New(120 * time.Second),
					WorkflowRunTimeout:       durationpb.New(60 * time.Second),
					WorkflowTaskTimeout:      durationpb.New(10 * time.Second),
					RetryPolicy: &common.RetryPolicy{
						InitialInterval: durationpb.New(time.Second),
						MaximumAttempts: 1,
					},
					Memo: map[string]*common.Payload{"fuzzer-child": ConvertToPayload("child")},
				}}},
			)}},
			historyMatcher: PartialHistoryMatcher(`
				StartChildWorkflowExecutionInitiated {"workflowId":"child-options","workflowExecutionTimeout":"120s","workflowRunTimeout":"60s","workflowTaskTimeout":"10s","retryPolicy":{"maximumAttempts":1},"memo":{"fields":{"fuzzer-child":{}}}}
				ChildWorkflowExecutionStarted
				ChildWorkflowExecutionCompleted`),
		},
		{
			name:     "ExecChildWorkflow/UnsupportedMemo",
			onlySDKs: []clioptions.Language{clioptions.LangRust},
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				&Action{Variant: &Action_ExecChildWorkflow{ExecChildWorkflow: &ExecuteChildWorkflowAction{
					Memo: map[string]*common.Payload{"fuzzer-child": ConvertToPayload("child")},
				}}},
			)}},
			expectedUnsupportedErrs: map[clioptions.Language]string{clioptions.LangRust: "child memo is not supported"},
		},
		{
			name: "ExecActivity/Client/Signal/DoActions",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						ClientActivity(
							ClientActions(&ClientAction{
								Variant: &ClientAction_DoSignal{
									DoSignal: &DoSignal{
										Variant: &DoSignal_DoSignalActions_{
											DoSignalActions: &DoSignal_DoSignalActions{
												Variant: &DoSignal_DoSignalActions_DoActions{
													DoActions: SingleActionSet(
														NewSetWorkflowStateAction("status", "done"),
													),
												},
											},
										},
									},
								},
							}),
							DefaultRemoteActivity,
						),
						NewAwaitWorkflowStateAction("status", "done"),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`WorkflowExecutionSignaled`),
		},
		{
			name: "ExecActivity/Client/Signal/WithStart",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						ClientActivity(
							ClientActions(&ClientAction{
								Variant: &ClientAction_DoSignal{
									DoSignal: &DoSignal{
										Variant: &DoSignal_DoSignalActions_{
											DoSignalActions: &DoSignal_DoSignalActions{
												Variant: &DoSignal_DoSignalActions_DoActions{
													DoActions: SingleActionSet(
														NewSetWorkflowStateAction("status", "done"),
													),
												},
											},
										},
										WithStart: true, // This makes it a signal-with-start
									},
								},
							}),
							DefaultRemoteActivity,
						),
						NewAwaitWorkflowStateAction("status", "done"),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`WorkflowExecutionSignaled`),
		},
		{
			name: "ExecActivity/Client/Signal/Custom",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						ClientActivity(
							ClientActions(&ClientAction{
								Variant: &ClientAction_DoSignal{
									DoSignal: &DoSignal{
										Variant: &DoSignal_Custom{
											Custom: &HandlerInvocation{
												Name: "test_signal",
											},
										},
									},
								},
							}),
							DefaultRemoteActivity,
						),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`WorkflowExecutionSignaled {"signalName":"test_signal"}`),
		},
		{
			name: "ExecActivity/Client/Query/ReportState",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						ClientActivity(
							ClientActions(&ClientAction{
								Variant: &ClientAction_DoQuery{
									DoQuery: &DoQuery{
										Variant: &DoQuery_ReportState{
											ReportState: &common.Payloads{},
										},
									},
								},
							}),
							DefaultRemoteActivity,
						),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"client"}}
				ActivityTaskStarted
				ActivityTaskCompleted`),
		},
		{
			name: "ExecActivity/Client/Query/Custom/Failure",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						ClientActivity(
							ClientActions(&ClientAction{
								Variant: &ClientAction_DoQuery{
									DoQuery: &DoQuery{
										Variant: &DoQuery_Custom{
											Custom: &HandlerInvocation{
												Name: "nonexistent_query",
											},
										},
										FailureExpected: true, // This query doesn't exist
									},
								},
							}),
							DefaultRemoteActivity,
						),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"client"}}
				ActivityTaskStarted
				ActivityTaskCompleted`),
		},
		{
			name: "ExecActivity/Client/Update/DoActions",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						ClientActivity(
							ClientActions(&ClientAction{
								Variant: &ClientAction_DoUpdate{
									DoUpdate: &DoUpdate{
										Variant: &DoUpdate_DoActions{
											DoActions: &DoActionsUpdate{
												Variant: &DoActionsUpdate_DoActions{
													DoActions: SingleActionSet(NewTimerAction(1)),
												},
											},
										},
										UpdateId: "exec-activity-client-update",
									},
								},
							}),
							DefaultRemoteActivity,
						),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"client"}}
				...
				WorkflowExecutionUpdateAccepted {"acceptedRequest":{"meta":{"updateId":"exec-activity-client-update"},"input":{"name":"do_actions_update"}}}`),
		},
		{
			name: "ExecActivity/Client/Update/Custom/Failure",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						ClientActivity(
							ClientActions(&ClientAction{
								Variant: &ClientAction_DoUpdate{
									DoUpdate: &DoUpdate{
										Variant: &DoUpdate_Custom{
											Custom: &HandlerInvocation{
												Name: "nonexistent_update",
											},
										},
										FailureExpected: true, // This update doesn't exist
									},
								},
							}),
							DefaultRemoteActivity,
						),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"client"}}
				ActivityTaskStarted
				ActivityTaskCompleted`),
		},
		{
			name: "ExecActivity/Client/Update/WithStart",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						ClientActivity(
							ClientActions(&ClientAction{
								Variant: &ClientAction_DoUpdate{
									DoUpdate: &DoUpdate{
										Variant: &DoUpdate_DoActions{
											DoActions: &DoActionsUpdate{
												Variant: &DoActionsUpdate_DoActions{
													DoActions: SingleActionSet(
														NewSetWorkflowStateAction("status", "done"),
													),
												},
											},
										},
										WithStart: true, // This makes it an update-with-start
										UpdateId:  "exec-activity-client-update-with-start",
									},
								},
							}),
							DefaultRemoteActivity,
						),
						NewAwaitWorkflowStateAction("status", "done"),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				WorkflowExecutionUpdateAccepted {"acceptedRequest":{"meta":{"updateId":"exec-activity-client-update-with-start"},"input":{"name":"do_actions_update"}}}
				WorkflowExecutionUpdateCompleted`),
		},
		{
			name: "ExecActivity/Client/Concurrent",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						ClientActivity(
							&ClientSequence{
								ActionSets: []*ClientActionSet{
									{
										Concurrent: true,
										Actions:    []*ClientAction{},
									},
								},
							},
							DefaultRemoteActivity,
						),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"client"}}
				ActivityTaskStarted
				ActivityTaskCompleted`),
		},
		{
			name:     "ExecActivity/Client/Concurrent/ExecutesActions",
			onlySDKs: []clioptions.Language{clioptions.LangDotNet, clioptions.LangPython},
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				ClientActivity(&ClientSequence{ActionSets: []*ClientActionSet{{
					Concurrent: true,
					Actions: []*ClientAction{
						{Variant: &ClientAction_DoSignal{DoSignal: &DoSignal{
							Variant: &DoSignal_DoSignalActions_{DoSignalActions: &DoSignal_DoSignalActions{
								Variant: &DoSignal_DoSignalActions_DoActions{DoActions: SingleActionSet(
									NewSetWorkflowStateAction("concurrent", "done"),
								)},
							}},
						}}},
						{Variant: &ClientAction_DoDescribe{DoDescribe: &DoDescribe{}}},
					},
				}}}, DefaultRemoteActivity),
				NewAwaitWorkflowStateAction("concurrent", "done"),
			)}},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"client"}}
				WorkflowExecutionSignaled
				...
				ActivityTaskCompleted`),
		},
		{
			name:     "ContinueAsNew/WaitForSignalHandler",
			onlySDKs: []clioptions.Language{clioptions.LangDotNet, clioptions.LangJava, clioptions.LangPython},
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{},
				ClientSequence: &ClientSequence{ActionSets: []*ClientActionSet{
					{
						Concurrent: true,
						WaitAtEnd:  durationpb.New(100 * time.Millisecond),
						Actions: []*ClientAction{{Variant: &ClientAction_DoSignal{DoSignal: &DoSignal{
							Variant: &DoSignal_DoSignalActions_{DoSignalActions: &DoSignal_DoSignalActions{
								Variant: &DoSignal_DoSignalActions_DoActions{DoActions: SingleActionSet(
									NewTimerAction(2 * time.Second),
								)},
							}},
						}}}},
					},
					{
						WaitForCurrentRunToFinishAtEnd: true,
						Actions: []*ClientAction{{Variant: &ClientAction_DoSignal{DoSignal: &DoSignal{
							Variant: &DoSignal_DoSignalActions_{DoSignalActions: &DoSignal_DoSignalActions{
								Variant: &DoSignal_DoSignalActions_DoActionsInMain{DoActionsInMain: SingleActionSet(
									&Action{Variant: &Action_ContinueAsNew{ContinueAsNew: &ContinueAsNewAction{
										WorkflowType: "kitchenSink",
										Arguments: []*common.Payload{ConvertToPayload(&WorkflowInput{
											InitialActions: ListActionSet(NewEmptyReturnResultAction()),
										})},
									}}},
								)},
							}},
						}}}},
					},
				}},
			},
			expectedWorkflowOutput: ConvertToPayload(nil),
			historyMatcher:         PartialHistoryMatcher(`WorkflowExecutionCompleted`),
			firstRunHistoryMatcher: PartialHistoryMatcher(`
				TimerStarted
				TimerFired
				...
				WorkflowExecutionContinuedAsNew`),
		},
		{
			name:     "ExecActivity/Client/WaitForCurrentRun",
			onlySDKs: []clioptions.Language{clioptions.LangJava},
			testInput: &TestInput{WorkflowInput: &WorkflowInput{
				InitialActions: ListActionSet(ClientActivity(
					&ClientSequence{ActionSets: []*ClientActionSet{{
						WaitForCurrentRunToFinishAtEnd: true,
						Actions: []*ClientAction{{Variant: &ClientAction_DoSignal{DoSignal: &DoSignal{
							Variant: &DoSignal_DoSignalActions_{DoSignalActions: &DoSignal_DoSignalActions{
								Variant: &DoSignal_DoSignalActions_DoActionsInMain{DoActionsInMain: SingleActionSet(
									&Action{Variant: &Action_ContinueAsNew{ContinueAsNew: &ContinueAsNewAction{
										Arguments: []*common.Payload{ConvertToPayload(&WorkflowInput{})},
									}}},
								)},
							}},
						}}}},
					}, {
						Actions: []*ClientAction{{Variant: &ClientAction_DoSignal{DoSignal: &DoSignal{
							Variant: &DoSignal_DoSignalActions_{DoSignalActions: &DoSignal_DoSignalActions{
								Variant: &DoSignal_DoSignalActions_DoActionsInMain{DoActionsInMain: SingleActionSet(
									NewEmptyReturnResultAction(),
								)},
							}},
						}}}},
					}}},
					func(activity *ExecuteActivityAction) *Action {
						activity.AwaitableChoice = &AwaitableChoice{
							Condition: &AwaitableChoice_Abandon{Abandon: &emptypb.Empty{}},
						}
						return DefaultRemoteActivity(activity)
					},
				)),
			}},
			expectedWorkflowOutput: ConvertToPayload(nil),
			firstRunHistoryMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"client"}}
				WorkflowExecutionSignaled
				WorkflowExecutionContinuedAsNew`),
			historyMatcher: PartialHistoryMatcher(`
				WorkflowExecutionSignaled
				WorkflowExecutionCompleted`),
		},
		{
			name: "ExecActivity/Client/Nested",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						&Action{
							Variant: &Action_NestedActionSet{
								NestedActionSet: &ActionSet{
									Actions: []*Action{
										ClientActivity(
											ClientActions(&ClientAction{
												Variant: &ClientAction_DoSignal{
													DoSignal: &DoSignal{
														Variant: &DoSignal_DoSignalActions_{
															DoSignalActions: &DoSignal_DoSignalActions{
																Variant: &DoSignal_DoSignalActions_DoActions{
																	DoActions: SingleActionSet(NewTimerAction(1)),
																},
															},
														},
													},
												},
											}),
											DefaultRemoteActivity,
										),
										ClientActivity(
											ClientActions(&ClientAction{
												Variant: &ClientAction_DoUpdate{
													DoUpdate: &DoUpdate{
														Variant: &DoUpdate_DoActions{
															DoActions: &DoActionsUpdate{
																Variant: &DoActionsUpdate_DoActions{
																	DoActions: SingleActionSet(NewTimerAction(1)),
																},
															},
														},
													},
												},
											}),
											DefaultRemoteActivity,
										),
									},
								},
							},
						}),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				WorkflowExecutionSignaled
				...
				WorkflowExecutionUpdateCompleted`),
		},
		{
			name: "SendSignal/DoActions",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						&Action{
							Variant: &Action_ExecChildWorkflow{
								ExecChildWorkflow: &ExecuteChildWorkflowAction{
									WorkflowId:   "send-signal-target",
									WorkflowType: "kitchenSink",
									Input: []*common.Payload{ConvertToPayload(&WorkflowInput{
										InitialActions: ListActionSet(
											NewAwaitWorkflowStateAction("status", "done"),
											NewEmptyReturnResultAction(),
										),
									})},
									AwaitableChoice: &AwaitableChoice{
										Condition: &AwaitableChoice_Abandon{Abandon: &emptypb.Empty{}},
									},
								},
							},
						},
						NewTimerAction(time.Millisecond),
						&Action{
							Variant: &Action_SendSignal{
								SendSignal: &SendSignalAction{
									WorkflowId: "send-signal-target",
									SignalName: "do_actions_signal",
									Arg: ConvertToPayload(&DoSignal_DoSignalActions{
										Variant: &DoSignal_DoSignalActions_DoActions{
											DoActions: SingleActionSet(NewSetWorkflowStateAction("status", "done")),
										},
									}),
								},
							},
						},
						NewTimerAction(100*time.Millisecond),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				StartChildWorkflowExecutionInitiated {"workflowId":"send-signal-target"}
				ChildWorkflowExecutionStarted
				...
				ExternalWorkflowExecutionSignaled
				...
				ChildWorkflowExecutionCompleted`),
		},
		{
			name:     "ExternalCommands",
			onlySDKs: []clioptions.Language{clioptions.LangTypeScript},
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				&Action{Variant: &Action_ExecActivity{ExecActivity: &ExecuteActivityAction{
					ActivityType:        &ExecuteActivityAction_Noop{Noop: &emptypb.Empty{}},
					StartToCloseTimeout: durationpb.New(5 * time.Second),
					Locality:            &ExecuteActivityAction_Remote{Remote: &RemoteActivityOptions{DoNotEagerlyExecute: true}},
				}}},
				&Action{Variant: &Action_ExecChildWorkflow{ExecChildWorkflow: &ExecuteChildWorkflowAction{
					WorkflowId: "external-commands-target",
					Input: []*common.Payload{ConvertToPayload(&WorkflowInput{InitialActions: ListActionSet(
						NewAwaitWorkflowStateAction("status", "never"),
					)})},
					AwaitableChoice: &AwaitableChoice{Condition: &AwaitableChoice_WaitStarted{WaitStarted: &emptypb.Empty{}}},
				}}},
				&Action{Variant: &Action_SendSignal{SendSignal: &SendSignalAction{
					WorkflowId: "external-commands-target",
					SignalName: "custom",
				}}},
				&Action{Variant: &Action_CancelWorkflow{CancelWorkflow: &CancelWorkflowAction{
					WorkflowId: "external-commands-target",
				}}},
				&Action{Variant: &Action_ContinueAsNew{ContinueAsNew: &ContinueAsNewAction{
					Arguments: []*common.Payload{ConvertToPayload(&WorkflowInput{InitialActions: ListActionSet(NewEmptyReturnResultAction())})},
				}}},
			)}},
			firstRunHistoryMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled
				...
				StartChildWorkflowExecutionInitiated {"workflowId":"external-commands-target"}
				ChildWorkflowExecutionStarted
				...
				SignalExternalWorkflowExecutionInitiated
				ExternalWorkflowExecutionSignaled
				...
				RequestCancelExternalWorkflowExecutionInitiated {"workflowExecution":{"workflowId":"external-commands-target"}}
				ExternalWorkflowExecutionCancelRequested
				...
				WorkflowExecutionContinuedAsNew`),
			historyMatcher: PartialHistoryMatcher(`
				WorkflowExecutionStarted
				...
				WorkflowExecutionCompleted`),
		},
		{
			name:     "ExternalWorkflow/Cancel",
			onlySDKs: []clioptions.Language{clioptions.LangJava},
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				&Action{Variant: &Action_ExecActivity{ExecActivity: &ExecuteActivityAction{
					ActivityType:        &ExecuteActivityAction_Noop{Noop: &emptypb.Empty{}},
					StartToCloseTimeout: durationpb.New(5 * time.Second),
					Locality:            &ExecuteActivityAction_Remote{Remote: &RemoteActivityOptions{DoNotEagerlyExecute: true}},
				}}},
				&Action{Variant: &Action_ExecChildWorkflow{ExecChildWorkflow: &ExecuteChildWorkflowAction{
					WorkflowId:      "java-external-cancel-target",
					Input:           []*common.Payload{ConvertToPayload(&WorkflowInput{})},
					AwaitableChoice: &AwaitableChoice{Condition: &AwaitableChoice_Abandon{Abandon: &emptypb.Empty{}}},
				}}},
				NewTimerAction(time.Millisecond),
				&Action{Variant: &Action_SendSignal{SendSignal: &SendSignalAction{
					WorkflowId: "java-external-cancel-target",
					SignalName: "do_actions_signal",
					Arg: ConvertToPayload(&DoSignal_DoSignalActions{Variant: &DoSignal_DoSignalActions_DoActions{
						DoActions: SingleActionSet(NewSetWorkflowStateAction("signal", "received")),
					}}),
				}}},
				&Action{Variant: &Action_CancelWorkflow{CancelWorkflow: &CancelWorkflowAction{
					WorkflowId: "java-external-cancel-target",
				}}},
			)}},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled
				StartChildWorkflowExecutionInitiated
				SignalExternalWorkflowExecutionInitiated
				ExternalWorkflowExecutionSignaled
				RequestCancelExternalWorkflowExecutionInitiated {"workflowExecution":{"workflowId":"java-external-cancel-target"}}
				ExternalWorkflowExecutionCancelRequested
				WorkflowExecutionCompleted`),
		},
		{
			name:     "CancelWorkflow/DetachedCleanup",
			onlySDKs: []clioptions.Language{clioptions.LangRuby},
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(NewTimerAction(30 * time.Second)),
					OnCancel:       &WorkflowCancelBehavior{CleanupActions: workflowCancelCleanup()},
				},
				ClientSequence:         cancelWorkflowClientSequence(),
				ExpectWorkflowCanceled: true,
			},
			historyMatcher: PartialHistoryMatcher(`
				TimerStarted {"startToFireTimeout":"30s"}
				WorkflowExecutionCancelRequested
				TimerCanceled
				TimerStarted {"startToFireTimeout":"0.050s"}
				TimerFired
				ActivityTaskScheduled {"activityType":{"name":"noop"}}
				ActivityTaskCompleted
				WorkflowExecutionCanceled`),
		},
		{
			name:     "CancelWorkflow/SwallowAfterSignal",
			onlySDKs: []clioptions.Language{clioptions.LangRuby},
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					OnCancel: &WorkflowCancelBehavior{
						SwallowCancel:  true,
						CleanupActions: workflowCancelCleanup(NewReturnResultAction(ConvertToPayload("cleanup result"))),
					},
				},
				WithStartAction: &WithStartClientAction{Variant: &WithStartClientAction_DoSignal{DoSignal: &DoSignal{
					WithStart: true,
					Variant: &DoSignal_DoSignalActions_{DoSignalActions: &DoSignal_DoSignalActions{
						Variant: &DoSignal_DoSignalActions_DoActions{
							DoActions: SingleActionSet(NewTimerAction(30 * time.Second)),
						},
					}},
				}}},
				ClientSequence: cancelWorkflowClientSequence(),
			},
			expectedWorkflowOutput: ConvertToPayload("cleanup result"),
			historyMatcher: PartialHistoryMatcher(`
				WorkflowExecutionSignaled {"signalName":"do_actions_signal"}
				TimerStarted {"startToFireTimeout":"30s"}
				WorkflowExecutionCancelRequested
				TimerCanceled
				TimerStarted {"startToFireTimeout":"0.050s"}
				TimerFired
				ActivityTaskScheduled {"activityType":{"name":"noop"}}
				ActivityTaskCompleted
				WorkflowExecutionCompleted`),
		},
		{
			name:     "CancelWorkflow/SwallowWithCleanupError",
			onlySDKs: []clioptions.Language{clioptions.LangRuby},
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(NewTimerAction(30 * time.Second)),
					OnCancel: &WorkflowCancelBehavior{
						SwallowCancel:  true,
						CleanupActions: SingleActionSet(NewErrorAction("cleanup failed")),
					},
				},
				ClientSequence: cancelWorkflowClientSequence(),
			},
			expectedWorkflowError: "cleanup failed",
			historyMatcher: PartialHistoryMatcher(`
				WorkflowExecutionCancelRequested
				WorkflowExecutionFailed`),
		},
		{
			name:     "CancelWorkflow/SwallowWithNoCleanup",
			onlySDKs: []clioptions.Language{clioptions.LangRuby},
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					OnCancel: &WorkflowCancelBehavior{SwallowCancel: true},
				},
				ClientSequence: cancelWorkflowClientSequence(),
			},
			expectedWorkflowOutput: ConvertToPayload(nil),
			historyMatcher: PartialHistoryMatcher(`
				WorkflowExecutionCancelRequested
				WorkflowExecutionCompleted`),
		},
		{
			name:     "CancelWorkflow/ChildWaitCancellationCompleted",
			onlySDKs: []clioptions.Language{clioptions.LangRuby},
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				&Action{Variant: &Action_ExecChildWorkflow{ExecChildWorkflow: &ExecuteChildWorkflowAction{
					WorkflowType: "kitchenSink",
					Input: []*common.Payload{ConvertToPayload(&WorkflowInput{
						InitialActions: ListActionSet(NewTimerAction(30 * time.Second)),
						OnCancel:       &WorkflowCancelBehavior{CleanupActions: workflowCancelCleanup()},
					})},
					CancellationType: ChildWorkflowCancellationType_CHILD_WF_WAIT_CANCELLATION_COMPLETED,
					AwaitableChoice:  &AwaitableChoice{Condition: &AwaitableChoice_CancelAfterStarted{CancelAfterStarted: &emptypb.Empty{}}},
				}}},
			)}},
			historyMatcher: PartialHistoryMatcher(`
				ChildWorkflowExecutionStarted
				ChildWorkflowExecutionCanceled
				WorkflowExecutionCompleted`),
			childHistoryMatcher: PartialHistoryMatcher(`
				WorkflowExecutionCancelRequested
				TimerStarted {"startToFireTimeout":"0.050s"}
				TimerFired
				ActivityTaskScheduled {"activityType":{"name":"noop"}}
				ActivityTaskCompleted
				WorkflowExecutionCanceled`),
		},
		{
			name:     "CancelWorkflow/ExternalChild",
			onlySDKs: []clioptions.Language{clioptions.LangRuby, clioptions.LangDotNet},
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						&Action{
							Variant: &Action_ExecChildWorkflow{
								ExecChildWorkflow: &ExecuteChildWorkflowAction{
									WorkflowId:   "cancel-workflow-target",
									WorkflowType: "kitchenSink",
									Input: []*common.Payload{ConvertToPayload(&WorkflowInput{
										InitialActions: ListActionSet(
											NewTimerAction(30*time.Second),
											NewEmptyReturnResultAction(),
										),
									})},
									AwaitableChoice: &AwaitableChoice{
										Condition: &AwaitableChoice_Abandon{Abandon: &emptypb.Empty{}},
									},
								},
							},
						},
						NewTimerAction(100*time.Millisecond),
						&Action{
							Variant: &Action_CancelWorkflow{
								CancelWorkflow: &CancelWorkflowAction{
									WorkflowId: "cancel-workflow-target",
								},
							},
						},
						NewTimerAction(200*time.Millisecond),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				StartChildWorkflowExecutionInitiated {"workflowId":"cancel-workflow-target"}
				ChildWorkflowExecutionStarted
				...
				RequestCancelExternalWorkflowExecutionInitiated {"workflowExecution":{"workflowId":"cancel-workflow-target"}}
				ExternalWorkflowExecutionCancelRequested
				...
				ChildWorkflowExecutionCanceled`),
		},
		{
			name: "ClientSequence/Signal/DoActions",
			testInput: &TestInput{
				ClientSequence: ClientActions(&ClientAction{
					Variant: &ClientAction_DoSignal{
						DoSignal: &DoSignal{
							Variant: &DoSignal_DoSignalActions_{
								DoSignalActions: &DoSignal_DoSignalActions{
									Variant: &DoSignal_DoSignalActions_DoActions{
										DoActions: SingleActionSet(NewTimerAction(1)),
									},
								},
							},
						},
					},
				}),
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						NewTimerAction(2000), // timer to keep workflow open long enough for client action
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`WorkflowExecutionSignaled`),
		},
		{
			name: "ClientSequence/Signal/Deduplication",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					ExpectedSignalCount: 5,
					// Keep the workflow open until the client has sent every data
					// signal. Expected IDs 1..5 alone permit completion before the
					// unexpected IDs 6..10 arrive, making the history check race.
					InitialActions: ListActionSet(&Action{Variant: &Action_AwaitWorkflowState{
						AwaitWorkflowState: &AwaitWorkflowState{Key: "all_sent", Value: "yes"},
					}}),
				},
				ClientSequence: &ClientSequence{
					ActionSets: []*ClientActionSet{
						{
							Actions: append(NewSignalActionsWithIDs(1, 2, 3, 4, 5, 6, 7, 8, 9, 10),
								&ClientAction{Variant: &ClientAction_DoSignal{DoSignal: &DoSignal{
									Variant: &DoSignal_DoSignalActions_{DoSignalActions: &DoSignal_DoSignalActions{
										// ID zero is a barrier, not part of dedup accounting.
										Variant: &DoSignal_DoSignalActions_DoActions{DoActions: SingleActionSet(
											&Action{Variant: &Action_SetWorkflowState{SetWorkflowState: &WorkflowState{
												Kvs: map[string]string{"all_sent": "yes"},
											}}},
										)},
									}},
								}}}),
						},
					},
				},
			},
			historyMatcher: signalIDsHistoryMatcher{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
		},
		{
			name:              "ClientSequence/Signal/Deduplication/NoExecutionTimeout",
			onlySDKs:          []clioptions.Language{clioptions.LangTypeScript},
			noWorkflowTimeout: true,
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{ExpectedSignalCount: 1},
				ClientSequence: &ClientSequence{ActionSets: []*ClientActionSet{
					{WaitAtEnd: durationpb.New(2 * time.Second)},
					{Actions: NewSignalActionsWithIDs(1)},
				}},
			},
			historyMatcher: signalIDsHistoryMatcher{1},
		},
		{
			name: "ClientSequence/Signal/Deduplication/MissingSignal",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					ExpectedSignalCount: 3,
					InitialActions: ListActionSet(
						NewTimerAction(1000),
					),
				},
				ClientSequence: &ClientSequence{
					ActionSets: []*ClientActionSet{
						{
							// Only send 2 signals, expect 3 and WF should fail
							Actions: NewSignalActionsWithIDs(1, 2),
						},
					},
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				WorkflowExecutionSignaled
				WorkflowExecutionSignaled`),
			expectedWorkflowError: "missing signal",
		},
		{
			name: "ClientSequence/Signal/Deduplication/DuplicatedSignal",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					ExpectedSignalCount: 3,
					InitialActions: ListActionSet(
						NewTimerAction(1000),
					),
				},
				ClientSequence: &ClientSequence{
					ActionSets: []*ClientActionSet{
						{
							// Send the 2 signal twice, then 3
							Actions: NewSignalActionsWithIDs(1, 2, 2, 3),
						},
					},
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				WorkflowExecutionSignaled
				WorkflowExecutionSignaled
				WorkflowExecutionSignaled
				WorkflowExecutionSignaled`),
		},
		{
			name: "ErrorFromInitialActions/SkipsSignalWaiting",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					ExpectedSignalCount: 3, // Expect 3 signals (but don't send any)
					InitialActions: ListActionSet(
						NewErrorAction("error from initial actions"),
					),
				},
				// No ClientSequence - no signals will be sent
			},
			expectedWorkflowError: "error from initial actions",
			historyMatcher: FullHistoryMatcher(`
				WorkflowExecutionStarted
				WorkflowTaskScheduled
				WorkflowTaskStarted
				WorkflowTaskCompleted
				WorkflowExecutionFailed`), // No TimerStarted for AwaitWithTimeout
		},
		{
			name: "ErrorInInitialActions/WithExpectedSignals",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					ExpectedSignalCount: 2, // Expect signals but error before waiting
					InitialActions: ListActionSet(
						// Send some signals first
						ClientActivity(
							&ClientSequence{
								ActionSets: []*ClientActionSet{
									{
										Actions: NewSignalActionsWithIDs(1, 2),
									},
								},
							},
							DefaultRemoteActivity,
						),
						// Then error - this should skip signal waiting even though signals arrived
						NewErrorAction("error after signals sent"),
					),
				},
			},
			expectedWorkflowError: "error after signals sent",
			historyMatcher: PartialHistoryMatcher(`
				WorkflowExecutionStarted
				WorkflowTaskScheduled
				WorkflowTaskStarted
				WorkflowTaskCompleted
				ActivityTaskScheduled
				...
				WorkflowExecutionSignaled
				WorkflowExecutionSignaled
				...
				ActivityTaskCompleted
				...
				WorkflowExecutionFailed`), // No TimerStarted - error skips signal waiting
		},
		{
			name: "ClientSequence/Signal/Custom",
			testInput: &TestInput{
				ClientSequence: ClientActions(&ClientAction{
					Variant: &ClientAction_DoSignal{
						DoSignal: &DoSignal{
							Variant: &DoSignal_Custom{
								Custom: &HandlerInvocation{
									Name: "my-signal",
								},
							},
						},
					},
				}),
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						NewTimerAction(2000), // timer to keep workflow open long enough for client action
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`WorkflowExecutionSignaled`),
		},
		{
			name: "ClientSequence/Query/ReportState",
			testInput: &TestInput{
				ClientSequence: ClientActions(&ClientAction{
					Variant: &ClientAction_DoQuery{
						DoQuery: &DoQuery{
							Variant: &DoQuery_ReportState{
								ReportState: &common.Payloads{},
							},
						},
					},
				}),
				WorkflowInput: &WorkflowInput{},
			},
			historyMatcher: FullHistoryMatcher(`
				WorkflowExecutionStarted
				WorkflowTaskScheduled
				WorkflowTaskStarted
				WorkflowTaskCompleted
				WorkflowExecutionCompleted`),
		},
		{
			name: "ClientSequence/Query/Custom/Failure",
			testInput: &TestInput{
				ClientSequence: ClientActions(&ClientAction{
					Variant: &ClientAction_DoQuery{
						DoQuery: &DoQuery{
							FailureExpected: true,
							Variant: &DoQuery_Custom{
								Custom: &HandlerInvocation{
									Name: "nonexistent-query",
								},
							},
						},
					},
				}),
				WorkflowInput: &WorkflowInput{},
			},
			historyMatcher: FullHistoryMatcher(`
				WorkflowExecutionStarted
				WorkflowTaskScheduled
				WorkflowTaskStarted
				WorkflowTaskCompleted
				WorkflowExecutionCompleted`),
		},
		{
			name: "ClientSequence/Update/DoActions",
			testInput: &TestInput{
				ClientSequence: ClientActions(&ClientAction{
					Variant: &ClientAction_DoUpdate{
						DoUpdate: &DoUpdate{
							Variant: &DoUpdate_DoActions{
								DoActions: &DoActionsUpdate{
									Variant: &DoActionsUpdate_DoActions{
										DoActions: SingleActionSet(
											NewTimerAction(1),
											NewSetWorkflowStateAction("status", "done"),
										),
									},
								},
							},
						},
					},
				}),
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						NewAwaitWorkflowStateAction("status", "done"),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`WorkflowExecutionUpdateCompleted`),
		},
		{
			name: "ClientSequence/Update/Custom/Failure",
			testInput: &TestInput{
				ClientSequence: ClientActions(&ClientAction{
					Variant: &ClientAction_DoUpdate{
						DoUpdate: &DoUpdate{
							FailureExpected: true,
							Variant: &DoUpdate_Custom{
								Custom: &HandlerInvocation{
									Name: "nonexistent-update",
								},
							},
						},
					},
				}),
				WorkflowInput: &WorkflowInput{},
			},
			historyMatcher: FullHistoryMatcher(`
				WorkflowExecutionStarted
				WorkflowTaskScheduled
				WorkflowTaskStarted
				WorkflowTaskCompleted
				WorkflowExecutionCompleted`),
		},
		{
			name: "ClientSequence/Nested",
			testInput: &TestInput{
				ClientSequence: &ClientSequence{
					ActionSets: []*ClientActionSet{
						{
							Actions: []*ClientAction{
								{
									Variant: &ClientAction_DoSignal{
										DoSignal: &DoSignal{
											Variant: &DoSignal_DoSignalActions_{
												DoSignalActions: &DoSignal_DoSignalActions{
													Variant: &DoSignal_DoSignalActions_DoActions{
														DoActions: SingleActionSet(NewTimerAction(1)),
													},
												},
											},
										},
									},
								},
								{
									Variant: &ClientAction_DoUpdate{
										DoUpdate: &DoUpdate{
											Variant: &DoUpdate_DoActions{
												DoActions: &DoActionsUpdate{
													Variant: &DoActionsUpdate_DoActions{
														DoActions: SingleActionSet(NewTimerAction(1)),
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						NewTimerAction(5000), // timer to keep workflow open long enough for client action
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				WorkflowExecutionSignaled
				...
				WorkflowExecutionUpdateCompleted`),
		},
		{
			name: "WithStartAction/Signal",
			testInput: &TestInput{
				WithStartAction: &WithStartClientAction{
					Variant: &WithStartClientAction_DoSignal{
						DoSignal: &DoSignal{
							WithStart: true,
							Variant: &DoSignal_DoSignalActions_{
								DoSignalActions: &DoSignal_DoSignalActions{
									Variant: &DoSignal_DoSignalActions_DoActions{
										DoActions: SingleActionSet(),
									},
								},
							},
						},
					},
				},
			},
			historyMatcher: FullHistoryMatcher(`
				WorkflowExecutionStarted
				WorkflowExecutionSignaled {"signalName":"do_actions_signal"}
				WorkflowTaskScheduled
				WorkflowTaskStarted
				WorkflowTaskCompleted
				WorkflowExecutionCompleted`),
		},
		{
			name: "WithStartAction/Update",
			testInput: &TestInput{
				WithStartAction: &WithStartClientAction{
					Variant: &WithStartClientAction_DoUpdate{
						DoUpdate: &DoUpdate{
							WithStart: true,
							Variant: &DoUpdate_DoActions{
								DoActions: &DoActionsUpdate{
									Variant: &DoActionsUpdate_DoActions{
										DoActions: SingleActionSet(),
									},
								},
							},
						},
					},
				},
			},
			historyMatcher: FullHistoryMatcher(`
				WorkflowExecutionStarted
				WorkflowTaskScheduled
				WorkflowTaskStarted
				WorkflowTaskCompleted
				WorkflowExecutionUpdateAccepted
				WorkflowExecutionUpdateCompleted
				WorkflowExecutionCompleted`),
		},
		{
			name:                       "NexusOperation/Sync/Echo",
			requiresNativeNexusHandler: true,
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						NexusOperation(&ExecuteNexusOperation{
							Input: &NexusOperationRequest{
								Action: &NexusOperationRequest_Echo{Echo: "hello"},
							},
							ExpectedOutput: ConvertToPayload("hello"),
							AwaitableChoice: &AwaitableChoice{
								Condition: &AwaitableChoice_WaitFinish{
									WaitFinish: &emptypb.Empty{},
								},
							},
						}),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationScheduled {"operation":"execute"}
				NexusOperationCompleted`),
			expectedUnsupportedErrs: nexusUnsupportedSDKs,
		},
		{
			name:                       "NexusOperation/Async/Activity",
			requiresNativeNexusHandler: true,
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						NexusOperation(&ExecuteNexusOperation{
							Input: &NexusOperationRequest{
								Action: &NexusOperationRequest_StartActivity{StartActivity: &ExecuteActivityAction{
									ActivityType: &ExecuteActivityAction_Noop{},
								}},
							},
						}),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationScheduled {"operation":"execute"}
				NexusOperationStarted
				NexusOperationCompleted`),
			expectedUnsupportedErrs: nexusActivityUnsupportedSDKs,
		},
		{
			name:                       "NexusOperation/Sync/ExpectedOutputMismatch",
			requiresNativeNexusHandler: true,
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						NexusOperation(&ExecuteNexusOperation{
							Input: &NexusOperationRequest{
								Action: &NexusOperationRequest_Echo{Echo: "hello"},
							},
							ExpectedOutput: ConvertToPayload("goodbye"),
							AwaitableChoice: &AwaitableChoice{
								Condition: &AwaitableChoice_WaitFinish{
									WaitFinish: &emptypb.Empty{},
								},
							},
						}),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationScheduled {"operation":"execute"}
				NexusOperationCompleted`),
			expectedUnsupportedErrs: nexusUnsupportedSDKs,
			expectedWorkflowError:   `goodbye`,
		},
		{
			name:                       "NexusOperation/Async/StartWorkflow",
			requiresNativeNexusHandler: true,
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						NexusOperation(&ExecuteNexusOperation{
							Input: &NexusOperationRequest{
								Action: &NexusOperationRequest_WorkflowAction{
									WorkflowAction: &NexusWorkflowAction{
										StartOptions: &NexusWorkflowStartOptions{
											WorkflowInput: &WorkflowInput{
												InitialActions: ListActionSet(
													NewTimerAction(1),
													NewReturnResultAction(ConvertToPayload("nexus-workflow-result")),
												),
											},
										},
										Action: &NexusWorkflowAction_Start{Start: &emptypb.Empty{}},
									},
								},
							},
							ExpectedOutput: ConvertToPayload("nexus-workflow-result"),
							AwaitableChoice: &AwaitableChoice{
								Condition: &AwaitableChoice_WaitFinish{
									WaitFinish: &emptypb.Empty{},
								},
							},
						}),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationScheduled {"operation":"execute"}
				NexusOperationStarted
				NexusOperationCompleted`),
			expectedUnsupportedErrs: nexusUnsupportedSDKs,
		},
		{
			name:                       "NexusOperation/Async/Cancel",
			requiresNativeNexusHandler: true,
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						NexusOperation(&ExecuteNexusOperation{
							Input: &NexusOperationRequest{
								Action: &NexusOperationRequest_WorkflowAction{
									WorkflowAction: &NexusWorkflowAction{
										StartOptions: &NexusWorkflowStartOptions{
											WorkflowInput: &WorkflowInput{
												InitialActions: ListActionSet(
													NewAwaitWorkflowStateAction("never", "resolves"),
												),
											},
										},
										Action: &NexusWorkflowAction_Start{Start: &emptypb.Empty{}},
									},
								},
							},
							AwaitableChoice: &AwaitableChoice{
								Condition: &AwaitableChoice_CancelAfterStarted{
									CancelAfterStarted: &emptypb.Empty{},
								},
							},
						}),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationScheduled {"operation":"execute"}
				NexusOperationStarted
				NexusOperationCancelRequested
				NexusOperationCanceled`),
			expectedUnsupportedErrs: nexusUnsupportedSDKs,
		},
		{
			name:                       "NexusOperation/Sync/Abandon",
			requiresNativeNexusHandler: true,
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						NexusOperation(&ExecuteNexusOperation{
							Input: &NexusOperationRequest{
								Action: &NexusOperationRequest_Echo{Echo: "abandoned"},
							},
							AwaitableChoice: &AwaitableChoice{
								Condition: &AwaitableChoice_Abandon{
									Abandon: &emptypb.Empty{},
								},
							},
						}),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationScheduled {"operation":"execute"}
				...
				WorkflowExecutionCompleted`),
			expectedUnsupportedErrs: nexusUnsupportedSDKs,
		},
		{
			name:                       "ExecActivity/Client/StandaloneNexusOperation/Async",
			requiresNativeNexusHandler: true,
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						ClientActivity(
							ClientActions(&ClientAction{
								Variant: &ClientAction_DoStandaloneNexusOperation{
									DoStandaloneNexusOperation: &DoStandaloneNexusOperation{
										Operation: &ExecuteNexusOperation{
											// Endpoint filled by PrepareTestInput
											Operation: KitchenSinkNexusOperationName,
											Input: &NexusOperationRequest{
												Action: &NexusOperationRequest_WorkflowAction{
													WorkflowAction: &NexusWorkflowAction{
														StartOptions: &NexusWorkflowStartOptions{
															WorkflowInput: &WorkflowInput{
																InitialActions: ListActionSet(NewEmptyReturnResultAction()),
															},
														},
														Action: &NexusWorkflowAction_Start{Start: &emptypb.Empty{}},
													},
												},
											},
										},
									},
								},
							}),
							DefaultRemoteActivity,
						),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"client"}}
				ActivityTaskStarted
				ActivityTaskCompleted`),
			expectedUnsupportedErrs: standaloneNexusUnsupportedSDKs,
		},
		{
			name:                       "ExecActivity/Client/StandaloneNexusOperation/Sync",
			requiresNativeNexusHandler: true,
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						ClientActivity(
							ClientActions(&ClientAction{
								Variant: &ClientAction_DoStandaloneNexusOperation{
									DoStandaloneNexusOperation: &DoStandaloneNexusOperation{
										Operation: &ExecuteNexusOperation{
											// Endpoint filled by PrepareTestInput
											Operation: KitchenSinkNexusOperationName,
											Input: &NexusOperationRequest{
												Action: &NexusOperationRequest_Echo{Echo: "hello"},
											},
											ExpectedOutput: ConvertToPayload("hello"),
										},
									},
								},
							}),
							DefaultRemoteActivity,
						),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"client"}}
				ActivityTaskStarted
				ActivityTaskCompleted`),
			expectedUnsupportedErrs: standaloneNexusUnsupportedSDKs,
		},
		{
			name: "ExecActivity/Client/StandaloneActivity",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						ClientActivity(
							ClientActions(&ClientAction{
								Variant: &ClientAction_DoStandaloneActivity{
									DoStandaloneActivity: &DoStandaloneActivity{
										Activity: &ExecuteActivityAction{
											ActivityType:        &ExecuteActivityAction_Noop{},
											StartToCloseTimeout: &durationpb.Duration{Seconds: 5},
											// TaskQueue filled by PrepareTestInput
										},
									},
								},
							}),
							DefaultRemoteActivity,
						),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"client"}}
				ActivityTaskStarted
				ActivityTaskCompleted`),
		},
		standaloneActivityOperatorCommandsTestCase("Pause",
			DoStandaloneActivityOperatorCommands_COMMAND_TYPE_PAUSE),
		standaloneActivityOperatorCommandsTestCase("Reset",
			DoStandaloneActivityOperatorCommands_COMMAND_TYPE_RESET),
		standaloneActivityOperatorCommandsTestCase("Update",
			DoStandaloneActivityOperatorCommands_COMMAND_TYPE_UPDATE),
		{
			name:                       "NexusOperation/Sync/Query",
			requiresNativeNexusHandler: true,
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						// Start the target workflow so it can be queried.
						NexusOperation(&ExecuteNexusOperation{
							Input: &NexusOperationRequest{
								Action: &NexusOperationRequest_WorkflowAction{
									WorkflowAction: &NexusWorkflowAction{
										WorkflowId: "nexus-query-target",
										Action:     &NexusWorkflowAction_Start{Start: &emptypb.Empty{}},
										StartOptions: &NexusWorkflowStartOptions{
											WorkflowInput: &WorkflowInput{
												InitialActions: ListActionSet(
													NewSetWorkflowStateAction("query-result", "query successful"),
													NewAwaitWorkflowStateAction("never", "resolves"),
												),
											},
										},
									},
								},
							},
							AwaitableChoice: &AwaitableChoice{
								Condition: &AwaitableChoice_WaitStarted{
									WaitStarted: &emptypb.Empty{},
								},
							},
						}),
						// Now, Query the target workflow as a Nexus op.
						NexusOperation(&ExecuteNexusOperation{
							Input: &NexusOperationRequest{
								Action: &NexusOperationRequest_WorkflowAction{
									WorkflowAction: &NexusWorkflowAction{
										WorkflowId: "nexus-query-target",
										Action: &NexusWorkflowAction_Query{
											Query: &DoQuery{
												Variant: &DoQuery_ReportState{
													ReportState: &common.Payloads{},
												},
											},
										},
									},
								},
							},
							ExpectedOutput: ConvertToPayload(
								&WorkflowState{
									Kvs: map[string]string{"query-result": "query successful"},
								},
							),
						}),
					),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationCompleted {"links":[{"workflow":{"workflowId":"nexus-query-target","reason":"Query processed"}}]}`),
			expectedUnsupportedErrs: nexusWorkflowActionUnsupportedSDKs,
		},
		{
			name:                       "NexusOperation/Sync/Signal",
			requiresNativeNexusHandler: true,
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				NexusOperation(&ExecuteNexusOperation{
					Input: &NexusOperationRequest{
						Action: &NexusOperationRequest_WorkflowAction{WorkflowAction: &NexusWorkflowAction{
							WorkflowId: "nexus-signal-target",
							StartOptions: &NexusWorkflowStartOptions{
								WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
									NewAwaitWorkflowStateAction("status", "done"),
									NewEmptyReturnResultAction(),
								)},
							},
							Action: &NexusWorkflowAction_Start{Start: &emptypb.Empty{}},
						}},
					},
					AwaitableChoice: &AwaitableChoice{Condition: &AwaitableChoice_WaitStarted{WaitStarted: &emptypb.Empty{}}},
				}),
				NexusOperation(&ExecuteNexusOperation{
					Input: &NexusOperationRequest{
						Action: &NexusOperationRequest_WorkflowAction{WorkflowAction: &NexusWorkflowAction{
							WorkflowId: "nexus-signal-target",
							Action: &NexusWorkflowAction_Signal{Signal: &DoSignal{
								Variant: &DoSignal_DoSignalActions_{DoSignalActions: &DoSignal_DoSignalActions{
									Variant: &DoSignal_DoSignalActions_DoActions{DoActions: SingleActionSet(
										NewSetWorkflowStateAction("status", "done"),
									)},
								}},
							}},
						}},
					},
					ExpectedOutput: ConvertToPayload("nexus-signal-target"),
				}),
				&Action{Variant: &Action_AwaitPendingActions{AwaitPendingActions: &AwaitPendingActions{}}},
			)}},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationCompleted {"links":[{"workflowEvent":{"workflowId":"nexus-signal-target","requestIdRef":{"eventType":"EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED"}}}]}`),
			expectedUnsupportedErrs: nexusWorkflowActionUnsupportedSDKs,
		},
		{
			name:                       "NexusOperation/Sync/SignalWithStart",
			requiresNativeNexusHandler: true,
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				NexusOperation(&ExecuteNexusOperation{
					Input: &NexusOperationRequest{
						Action: &NexusOperationRequest_WorkflowAction{WorkflowAction: &NexusWorkflowAction{
							WorkflowId: "nexus-sws-target",
							StartOptions: &NexusWorkflowStartOptions{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
								NewAwaitWorkflowStateAction("status", "done"),
								NewEmptyReturnResultAction(),
							)}},
							Action: &NexusWorkflowAction_Signal{Signal: &DoSignal{
								Variant: &DoSignal_DoSignalActions_{DoSignalActions: &DoSignal_DoSignalActions{
									Variant: &DoSignal_DoSignalActions_DoActions{DoActions: SingleActionSet(
										NewSetWorkflowStateAction("status", "done"),
									)},
								}},
								WithStart: true,
							}},
						}},
					},
					ExpectedOutput: ConvertToPayload("nexus-sws-target"),
				}),
				&Action{Variant: &Action_AwaitPendingActions{AwaitPendingActions: &AwaitPendingActions{}}},
			)}},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationCompleted {"links":[{"workflowEvent":{"workflowId":"nexus-sws-target","requestIdRef":{"eventType":"EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED"}}}]}`),
			expectedUnsupportedErrs: nexusWorkflowActionUnsupportedSDKs,
		},
		// Repeating a completed update ID makes StartUpdateWorkflow return synchronously.
		{
			name:                       "NexusOperation/Sync/Update",
			requiresNativeNexusHandler: true,
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				NexusOperation(&ExecuteNexusOperation{
					Input: &NexusOperationRequest{
						Action: &NexusOperationRequest_WorkflowAction{WorkflowAction: &NexusWorkflowAction{
							WorkflowId: "nexus-sync-update-target",
							StartOptions: &NexusWorkflowStartOptions{
								WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
									NewAwaitWorkflowStateAction("status", "done"),
									NewEmptyReturnResultAction(),
								)},
							},
							Action: &NexusWorkflowAction_Start{Start: &emptypb.Empty{}},
						}},
					},
					AwaitableChoice: &AwaitableChoice{Condition: &AwaitableChoice_WaitStarted{WaitStarted: &emptypb.Empty{}}},
				}),
				// Run the update and record its result by ID.
				NexusOperation(&ExecuteNexusOperation{
					Input: &NexusOperationRequest{
						Action: &NexusOperationRequest_WorkflowAction{WorkflowAction: &NexusWorkflowAction{
							WorkflowId: "nexus-sync-update-target",
							Action: &NexusWorkflowAction_Update{Update: &DoUpdate{
								Variant: &DoUpdate_DoActions{DoActions: &DoActionsUpdate{
									Variant: &DoActionsUpdate_DoActions{DoActions: SingleActionSet(
										NewTimerAction(time.Millisecond),
										NewSetWorkflowStateAction("status", "done"),
										NewReturnResultAction(ConvertToPayload("nexus-sync-update-target")),
									)},
								}},
								UpdateId: "nexus-sync-update",
							}},
						}},
					},
					ExpectedOutput: ConvertToPayload("nexus-sync-update-target"),
				}),
				// Reuse the completed update result by ID.
				NexusOperation(&ExecuteNexusOperation{
					Input: &NexusOperationRequest{
						Action: &NexusOperationRequest_WorkflowAction{WorkflowAction: &NexusWorkflowAction{
							WorkflowId: "nexus-sync-update-target",
							Action: &NexusWorkflowAction_Update{Update: &DoUpdate{
								Variant: &DoUpdate_DoActions{DoActions: &DoActionsUpdate{
									Variant: &DoActionsUpdate_DoActions{DoActions: SingleActionSet()},
								}},
								UpdateId: "nexus-sync-update",
							}},
						}},
					},
					ExpectedOutput: ConvertToPayload("nexus-sync-update-target"),
				}),
				&Action{Variant: &Action_AwaitPendingActions{AwaitPendingActions: &AwaitPendingActions{}}},
			)}},
			// The repeated Update is never written to the target's history, so its operation links
			// to the original Update's accepted event by event ID (temporalio/temporal#11925) rather
			// than by its own request ID.
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationStarted {"links":[{"workflowEvent":{"workflowId":"nexus-sync-update-target","requestIdRef":{"eventType":"EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED"}}}]}
				NexusOperationCompleted
				NexusOperationCompleted {"links":[{"workflowEvent":{"workflowId":"nexus-sync-update-target","eventRef":{"eventType":"EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED"}}}]}`),
			expectedUnsupportedErrs: nexusWorkflowActionUnsupportedSDKs,
		},
		{
			name:                       "NexusOperation/Async/Update",
			requiresNativeNexusHandler: true,
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				NexusOperation(&ExecuteNexusOperation{
					Input: &NexusOperationRequest{
						Action: &NexusOperationRequest_WorkflowAction{WorkflowAction: &NexusWorkflowAction{
							WorkflowId: "nexus-async-update-target",
							StartOptions: &NexusWorkflowStartOptions{
								WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
									NewAwaitWorkflowStateAction("status", "done"),
									NewEmptyReturnResultAction(),
								)},
							},
							Action: &NexusWorkflowAction_Start{Start: &emptypb.Empty{}},
						}},
					},
					AwaitableChoice: &AwaitableChoice{Condition: &AwaitableChoice_WaitStarted{WaitStarted: &emptypb.Empty{}}},
				}),
				NexusOperation(&ExecuteNexusOperation{
					Input: &NexusOperationRequest{
						Action: &NexusOperationRequest_WorkflowAction{WorkflowAction: &NexusWorkflowAction{
							WorkflowId: "nexus-async-update-target",
							Action: &NexusWorkflowAction_Update{Update: &DoUpdate{
								Variant: &DoUpdate_DoActions{DoActions: &DoActionsUpdate{
									Variant: &DoActionsUpdate_DoActions{DoActions: SingleActionSet(
										NewTimerAction(time.Millisecond),
										NewSetWorkflowStateAction("status", "done"),
										NewReturnResultAction(ConvertToPayload("nexus-async-update-target")),
									)},
								}},
							}},
						}},
					},
					ExpectedOutput: ConvertToPayload("nexus-async-update-target"),
				}),
				&Action{Variant: &Action_AwaitPendingActions{AwaitPendingActions: &AwaitPendingActions{}}},
			)}},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationStarted {"links":[{"workflowEvent":{"workflowId":"nexus-async-update-target","requestIdRef":{"eventType":"EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED"}}}]}
				NexusOperationCompleted`),
			expectedUnsupportedErrs: nexusWorkflowActionUnsupportedSDKs,
		},
		{
			name:                       "NexusOperation/Sync/UpdateWithStart",
			onlySDKs:                   []clioptions.Language{clioptions.LangJava, clioptions.LangDotNet},
			requiresNativeNexusHandler: true,
			testInput: &TestInput{WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
				NexusOperation(&ExecuteNexusOperation{
					Input: &NexusOperationRequest{
						Action: &NexusOperationRequest_WorkflowAction{WorkflowAction: &NexusWorkflowAction{
							WorkflowId: "java-nexus-update-with-start-target",
							StartOptions: &NexusWorkflowStartOptions{
								WorkflowInput: &WorkflowInput{InitialActions: ListActionSet(
									NewAwaitWorkflowStateAction("status", "done"),
									NewEmptyReturnResultAction(),
								)},
							},
							Action: &NexusWorkflowAction_Update{Update: &DoUpdate{
								WithStart: true,
								Variant: &DoUpdate_Custom{Custom: &HandlerInvocation{
									Name: "do_actions_update",
									Args: []*common.Payload{ConvertToPayload(&DoActionsUpdate{
										Variant: &DoActionsUpdate_DoActions{DoActions: SingleActionSet(
											NewSetWorkflowStateAction("status", "done"),
											NewReturnResultAction(ConvertToPayload("updated")),
										)},
									})},
								}},
							}},
						}},
					},
					ExpectedOutput: ConvertToPayload("updated"),
				}),
				NexusOperation(&ExecuteNexusOperation{
					Input: &NexusOperationRequest{
						Action: &NexusOperationRequest_WorkflowAction{WorkflowAction: &NexusWorkflowAction{
							WorkflowId: "java-nexus-update-with-start-target",
							Action: &NexusWorkflowAction_Query{Query: &DoQuery{
								Variant: &DoQuery_Custom{Custom: &HandlerInvocation{
									Name: "report_state",
									Args: []*common.Payload{ConvertToPayload(nil)},
								}},
							}},
						}},
					},
					ExpectedOutput: ConvertToPayload(&WorkflowState{Kvs: map[string]string{"status": "done"}}),
				}),
			)}},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationScheduled
				NexusOperationCompleted
				NexusOperationScheduled
				NexusOperationCompleted`),
		},
		{
			name: "UnsupportedAction",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(
						&Action{Variant: nil}), // unsupported action
				},
			},
			expectedUnsupportedErrs: map[clioptions.Language]string{
				clioptions.LangGo:         "unrecognized action",
				clioptions.LangJava:       "unrecognized action",
				clioptions.LangPython:     "unrecognized action",
				clioptions.LangRuby:       "unrecognized action",
				clioptions.LangRust:       "unrecognized action",
				clioptions.LangTypeScript: "unrecognized action",
				clioptions.LangDotNet:     "unrecognized action",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Ensure the workflow completes by appending a return action at the end.
			// Cases that check the workflow output supply their own return action so it can return the expected value.
			input := tc.testInput
			if input.WorkflowInput == nil {
				input.WorkflowInput = &WorkflowInput{}
			}
			if tc.expectedWorkflowOutput == nil {
				input.WorkflowInput.InitialActions = append(input.WorkflowInput.InitialActions, ListActionSet(NewEmptyReturnResultAction())...)
			}

			for _, sdk := range enabledSDKs {
				if len(tc.onlySDKs) > 0 && !slices.Contains(tc.onlySDKs, sdk) {
					continue
				}
				env := testEnvironments[sdk]
				t.Run(string(sdk), func(t *testing.T) {
					t.Parallel()
					testForSDK(t, tc, sdk, env, defaultWorkflowTimeout)
				})
			}
		})
	}
}

func workflowCancelCleanup(actions ...*Action) *ActionSet {
	return SingleActionSet(append([]*Action{
		NewTimerAction(50 * time.Millisecond),
		DefaultRemoteActivity(&ExecuteActivityAction{
			ActivityType: &ExecuteActivityAction_Noop{Noop: &emptypb.Empty{}},
		}),
	}, actions...)...)
}

func cancelWorkflowClientSequence() *ClientSequence {
	return ClientActions(
		&ClientAction{Variant: &ClientAction_DoQuery{DoQuery: &DoQuery{
			Variant: &DoQuery_ReportState{ReportState: &common.Payloads{}},
		}}},
		&ClientAction{Variant: &ClientAction_DoCancel{DoCancel: &DoCancel{Reason: "test cancellation"}}},
	)
}

func standaloneActivityOperatorCommandsTestCase(
	name string,
	commandType DoStandaloneActivityOperatorCommands_CommandType,
) testCase {
	return testCase{
		name: "ExecActivity/Client/StandaloneActivityOperatorCommands/" + name,
		testInput: &TestInput{
			WorkflowInput: &WorkflowInput{
				InitialActions: ListActionSet(
					ClientActivity(
						ClientActions(&ClientAction{
							Variant: &ClientAction_DoStandaloneActivityOperatorCommands{
								DoStandaloneActivityOperatorCommands: &DoStandaloneActivityOperatorCommands{
									CommandType: commandType,
									Activity: &ExecuteActivityAction{
										ActivityType: &ExecuteActivityAction_Heartbeat{
											Heartbeat: &ExecuteActivityAction_HeartbeatTimeoutActivity{
												SuccessDuration:   durationpb.New(5 * time.Second),
												HeartbeatInterval: durationpb.New(100 * time.Millisecond),
											},
										},
										ScheduleToCloseTimeout: durationpb.New(20 * time.Second),
										StartToCloseTimeout:    durationpb.New(10 * time.Second),
										HeartbeatTimeout:       durationpb.New(2 * time.Second),
										RetryPolicy:            &common.RetryPolicy{MaximumAttempts: 2},
									},
								},
							},
						}),
						DefaultRemoteActivity,
					),
				),
			},
		},
		historyMatcher: PartialHistoryMatcher(`
			ActivityTaskScheduled {"activityType":{"name":"client"}}
			ActivityTaskStarted
			ActivityTaskCompleted`),
		expectedUnsupportedErrs: standaloneActivityOperatorCommandsUnsupportedSDKs,
	}
}

func testForSDK(
	t *testing.T,
	tc testCase,
	sdk clioptions.Language,
	env *TestEnvironment,
	workflowTimeout time.Duration,
) {
	if (sdk == clioptions.LangRust || sdk == clioptions.LangRuby) && tc.requiresNativeNexusHandler {
		t.Skipf("this shared fixture runs Nexus callers and handlers on the same worker; "+
			"%s SDK supports callers but not native Nexus handlers", sdk)
	}

	// Use mutex to ensure only one Java test runs at a time/a Gradle limitation.
	if sdk == clioptions.LangJava {
		javaMutex.Lock()
		defer javaMutex.Unlock()
	}

	scenarioInfo := ScenarioInfo{
		ScenarioName: "kitchenSinkTest",
		RunID:        fmt.Sprintf("%s-%d", strings.ReplaceAll(t.Name(), "/", "-"), time.Now().Unix()),
		Configuration: RunConfiguration{
			Iterations: 1,
		},
	}

	// Create a nexus endpoint targeting the task queue for this test run.
	nexusEndpoint, err := env.CreateNexusEndpoint(t.Context(), scenarioInfo.RunID)
	require.NoError(t, err, "Failed to create Nexus endpoint")

	// Task queue this run's worker polls; standalone activities target it so the
	// worker picks them up.
	runTaskQueue := TaskQueueForRun(scenarioInfo.RunID)

	// PrepareTestInput fills the per-run endpoint and task queue into the input in
	// place, so work on a copy before making further per-run changes.
	testInput := proto.Clone(tc.testInput).(*TestInput)

	executor := &KitchenSinkExecutor{
		TestInput: testInput,
		PrepareTestInput: func(_ context.Context, _ ScenarioInfo, input *TestInput) error {
			if input.WorkflowInput != nil {
				for _, actionSet := range input.WorkflowInput.InitialActions {
					for _, action := range actionSet.Actions {
						if nexusOp := action.GetNexusOperation(); nexusOp != nil && nexusOp.Endpoint == "" {
							nexusOp.Endpoint = nexusEndpoint
						}
						if clientSeq := action.GetExecActivity().GetClient().GetClientSequence(); clientSeq != nil {
							for _, cas := range clientSeq.ActionSets {
								for _, ca := range cas.Actions {
									if sno := ca.GetDoStandaloneNexusOperation().GetOperation(); sno != nil && sno.Endpoint == "" {
										sno.Endpoint = nexusEndpoint
									}
									if sa := ca.GetDoStandaloneActivity(); sa.GetActivity() != nil && sa.GetActivity().TaskQueue == "" {
										sa.GetActivity().TaskQueue = runTaskQueue
									}
									if op := ca.GetDoStandaloneActivityOperatorCommands(); op.GetActivity() != nil && op.GetActivity().TaskQueue == "" {
										op.GetActivity().TaskQueue = runTaskQueue
									}
								}
							}
						}
					}
				}
			}
			return nil
		},
		UpdateWorkflowOptions: func(_ context.Context, _ *Run, opts *KitchenSinkWorkflowOptions) error {
			opts.StartOptions.ID = scenarioInfo.RunID
			if !tc.noWorkflowTimeout {
				opts.StartOptions.WorkflowExecutionTimeout = workflowTimeout
			}
			return nil
		},
	}

	if expectedErr, expectUnsupported := tc.expectedUnsupportedErrs[sdk]; expectUnsupported {
		testUnsupportedFeature(t, env, executor, scenarioInfo, sdk, expectedErr)
	} else {
		testSupportedFeature(t, env, executor, scenarioInfo, tc, sdk)
	}
}

func testUnsupportedFeature(
	t *testing.T,
	env *TestEnvironment,
	executor *KitchenSinkExecutor,
	scenarioInfo ScenarioInfo,
	sdk clioptions.Language,
	expectedErr string,
) {
	testExecutor := &kitchenSinkTestWrapper{
		executor: executor,
		sdk:      sdk,
	}
	// Run the worker in strict mode so unsupported actions fail loudly rather
	// than being skipped, which is what this test asserts.
	_, execErr := env.RunExecutorTest(t, testExecutor, scenarioInfo, sdk, WithErrOnUnimplemented())

	require.Errorf(t, execErr, "SDK %s should fail for unsupported feature", sdk)
	require.NotEmptyf(t, expectedErr, "invalid test case: expectedUnsupportedErrs must be set for SDK %s if the feature is unsupported", sdk)
	require.Containsf(t, strings.ToLower(execErr.Error()), expectedErr, "SDK %s error should contain '%s'", sdk, expectedErr)
}

func testSupportedFeature(
	t *testing.T,
	env *TestEnvironment,
	executor *KitchenSinkExecutor,
	scenarioInfo ScenarioInfo,
	tc testCase,
	sdk clioptions.Language,
) {
	testExecutor := &kitchenSinkTestWrapper{
		executor: executor,
		sdk:      sdk,
	}
	var options []RunExecutorOption
	if sdk == clioptions.LangJava || sdk == clioptions.LangTypeScript {
		options = append(options, WithErrOnUnimplemented())
	}
	_, execErr := env.RunExecutorTest(t, testExecutor, scenarioInfo, sdk, options...)

	historyEvents, historyErr := getWorkflowHistory(t, env.TemporalClient(), scenarioInfo.RunID)
	if execErr != nil {
		if len(historyEvents) > 0 {
			t.Logf("History events for debugging:")
			LogHistoryEvents(t, historyEvents)
		}
	}

	// Check if workflow failure is expected
	if tc.expectedWorkflowError != "" {
		require.Errorf(t, execErr, "SDK %s should fail with workflow error", sdk)
		require.Containsf(t, strings.ToLower(execErr.Error()), strings.ToLower(tc.expectedWorkflowError),
			"SDK %s workflow error should contain '%s'", sdk, tc.expectedWorkflowError)
		require.NoError(t, historyErr, "failed to get workflow history")

		// Verify workflow failed in history
		hasWorkflowFailed := false
		for _, event := range historyEvents {
			if event.EventType == enums.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED {
				hasWorkflowFailed = true
				break
			}
		}
		require.Truef(t, hasWorkflowFailed, "SDK %s workflow should have WorkflowExecutionFailed event in history", sdk)
	} else {
		require.NoError(t, execErr, "executor failed")
	}
	if tc.expectedWorkflowOutput != nil {
		var result converter.RawValue
		require.NoError(t, env.TemporalClient().GetWorkflow(t.Context(), scenarioInfo.RunID, "").Get(t.Context(), &result))
		require.Equal(t, tc.expectedWorkflowOutput, result.Payload())
	}

	require.NoError(t, historyErr, "failed to get workflow history")
	require.NotNilf(t, tc.historyMatcher, "Test case '%s': historyMatcher must be set", tc.name)
	require.NoErrorf(t, tc.historyMatcher.Match(t, historyEvents), "Test case '%s': history matcher failed", tc.name)
	if tc.childHistoryMatcher != nil {
		childEvent := slices.IndexFunc(historyEvents, func(event *history.HistoryEvent) bool {
			return event.GetChildWorkflowExecutionStartedEventAttributes() != nil
		})
		require.NotEqual(t, -1, childEvent, "child did not start")
		child := historyEvents[childEvent].GetChildWorkflowExecutionStartedEventAttributes().GetWorkflowExecution()
		childEvents, err := getWorkflowHistoryForRun(t, env.TemporalClient(), child.GetWorkflowId(), child.GetRunId())
		require.NoError(t, err, "failed to get child workflow history")
		require.NoError(t, tc.childHistoryMatcher.Match(t, childEvents), "child workflow history matcher failed")
	}
	if tc.firstRunHistoryMatcher != nil {
		require.NotEmpty(t, historyEvents, "latest run has no history")
		firstRunID := historyEvents[0].GetWorkflowExecutionStartedEventAttributes().GetFirstExecutionRunId()
		require.NotEmpty(t, firstRunID, "latest run has no first execution run ID")
		firstRunEvents, err := getWorkflowHistoryForRun(t, env.TemporalClient(), scenarioInfo.RunID, firstRunID)
		require.NoError(t, err, "failed to get first run history")
		require.NoError(t, tc.firstRunHistoryMatcher.Match(t, firstRunEvents), "first run history matcher failed")
	}
}

// Match the data signals themselves, excluding the zero-ID completion barrier.
// A generic count could accidentally count the barrier in place of a missing ID.
type signalIDsHistoryMatcher []int32

func (m signalIDsHistoryMatcher) Match(t *testing.T, events []*history.HistoryEvent) error {
	t.Helper()
	var actual []int32
	for _, event := range events {
		signal := event.GetWorkflowExecutionSignaledEventAttributes()
		if signal.GetSignalName() != "do_actions_signal" {
			continue
		}
		if len(signal.GetInput().GetPayloads()) != 1 {
			return fmt.Errorf("signal has %d payloads, expected one", len(signal.GetInput().GetPayloads()))
		}
		var actions DoSignal_DoSignalActions
		if err := protojson.Unmarshal(signal.Input.Payloads[0].Data, &actions); err != nil {
			return fmt.Errorf("decode signal actions: %w", err)
		}
		if actions.SignalId != 0 {
			actual = append(actual, actions.SignalId)
		}
	}
	if !slices.Equal([]int32(m), actual) {
		return fmt.Errorf("signal IDs: expected %v, got %v", m, actual)
	}
	return nil
}

type kitchenSinkTestWrapper struct {
	executor *KitchenSinkExecutor
	sdk      clioptions.Language
}

func (w *kitchenSinkTestWrapper) Run(ctx context.Context, info ScenarioInfo) error {
	return w.executor.Run(ctx, info)
}

func getWorkflowHistory(
	t *testing.T,
	temporalClient client.Client,
	workflowID string,
) ([]*history.HistoryEvent, error) {
	return getWorkflowHistoryForRun(t, temporalClient, workflowID, "")
}

func getWorkflowHistoryForRun(
	t *testing.T,
	temporalClient client.Client,
	workflowID string,
	runID string,
) ([]*history.HistoryEvent, error) {
	historyIter := temporalClient.GetWorkflowHistory(t.Context(), workflowID, runID, false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var historyEvents []*history.HistoryEvent
	for historyIter.HasNext() {
		event, err := historyIter.Next()
		if err != nil {
			return historyEvents, fmt.Errorf("failed to get next history event: %w", err)
		}
		historyEvents = append(historyEvents, event)
	}
	return historyEvents, nil
}

// TestKitchenSinkRubyNexusCaller exercises Ruby's workflow Nexus caller
// (ExecuteNexusOperation) and standalone Nexus client (DoStandaloneNexusOperation)
// against a Go worker serving the kitchen-sink Nexus handler, since Ruby SDK
// 1.13.0 supports Nexus callers but does not ship native Nexus worker handlers.
func TestKitchenSinkRubyNexusCaller(t *testing.T) {
	if os.Getenv("CI") != "" && onlySDK == "" {
		t.Skip("Skipping kitchensink test in CI without specific SDK set")
	}
	if onlySDK != "" && onlySDK != string(clioptions.LangRuby) {
		return
	}

	server := StartDevServer(t, WithDynamicConfig(map[string]any{
		"nexusoperation.enableStandalone":                  true,
		"history.enableCHASMCallbacks":                     true,
		"history.enableCHASMSignalBacklinks":               true,
		"history.enableUpdateCallbacks":                    true,
		"activity.enableStandalone":                        true,
		"activity.enableCallbacks":                         true,
		"history.enableStandaloneActivityOperatorCommands": true,
	}))
	env := SetupTestEnvironment(t,
		WithDevServer(server),
		WithNamespace("kitchensink-ruby-nexus"),
	)

	handlerRunID := fmt.Sprintf("ruby-nexus-handler-%d", time.Now().Unix())
	stopHandler := env.StartWorker(t, clioptions.LangGo, handlerRunID)
	defer stopHandler()

	nexusEndpoint, err := env.CreateNexusEndpoint(t.Context(), handlerRunID)
	require.NoError(t, err, "Failed to create Nexus endpoint")

	echoPayload := ConvertToPayload("ruby-nexus-echo")
	wrongPayload := ConvertToPayload("wrong-expected-output")

	cases := []testCase{
		{
			name: "Workflow/Sync/Echo",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(&Action{
						Variant: &Action_NexusOperation{
							NexusOperation: &ExecuteNexusOperation{
								Endpoint:       nexusEndpoint,
								Operation:      KitchenSinkNexusOperationName,
								Input:          &NexusOperationRequest{Action: &NexusOperationRequest_Echo{Echo: "ruby-nexus-echo"}},
								ExpectedOutput: echoPayload,
							},
						},
					}),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationScheduled {"operation":"execute"}
				NexusOperationCompleted`),
		},
		{
			name: "Workflow/Sync/ExpectedOutputMismatch",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(&Action{
						Variant: &Action_NexusOperation{
							NexusOperation: &ExecuteNexusOperation{
								Endpoint:       nexusEndpoint,
								Operation:      KitchenSinkNexusOperationName,
								Input:          &NexusOperationRequest{Action: &NexusOperationRequest_Echo{Echo: "ruby-nexus-echo"}},
								ExpectedOutput: wrongPayload,
							},
						},
					}),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationScheduled {"operation":"execute"}
				NexusOperationCompleted
				...
				WorkflowExecutionFailed`),
			expectedWorkflowError: "mismatch",
		},
		{
			name: "Workflow/Async/StartWorkflow",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(&Action{
						Variant: &Action_NexusOperation{
							NexusOperation: &ExecuteNexusOperation{
								Endpoint:  nexusEndpoint,
								Operation: KitchenSinkNexusOperationName,
								Input: &NexusOperationRequest{
									Action: &NexusOperationRequest_WorkflowAction{
										WorkflowAction: &NexusWorkflowAction{
											StartOptions: &NexusWorkflowStartOptions{
												WorkflowInput: &WorkflowInput{
													InitialActions: ListActionSet(NewReturnResultAction(echoPayload)),
												},
											},
											Action: &NexusWorkflowAction_Start{Start: &emptypb.Empty{}},
										},
									},
								},
								ExpectedOutput: echoPayload,
							},
						},
					}),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationScheduled {"operation":"execute"}
				NexusOperationStarted
				NexusOperationCompleted`),
		},
		{
			name: "Workflow/Async/CancelAfterStarted",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(&Action{
						Variant: &Action_NexusOperation{
							NexusOperation: &ExecuteNexusOperation{
								Endpoint:  nexusEndpoint,
								Operation: KitchenSinkNexusOperationName,
								Input: &NexusOperationRequest{
									Action: &NexusOperationRequest_WorkflowAction{
										WorkflowAction: &NexusWorkflowAction{
											StartOptions: &NexusWorkflowStartOptions{
												WorkflowInput: &WorkflowInput{
													InitialActions: ListActionSet(
														NewTimerAction(30*time.Second),
														NewEmptyReturnResultAction(),
													),
												},
											},
											Action: &NexusWorkflowAction_Start{Start: &emptypb.Empty{}},
										},
									},
								},
								AwaitableChoice: &AwaitableChoice{
									Condition: &AwaitableChoice_CancelAfterStarted{CancelAfterStarted: &emptypb.Empty{}},
								},
							},
						},
					}),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				NexusOperationScheduled {"operation":"execute"}
				NexusOperationStarted
				NexusOperationCancelRequested
				NexusOperationCanceled`),
		},
		{
			name: "Standalone/Sync/Echo",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(ClientActivity(
						ClientActions(&ClientAction{
							Variant: &ClientAction_DoStandaloneNexusOperation{
								DoStandaloneNexusOperation: &DoStandaloneNexusOperation{
									Operation: &ExecuteNexusOperation{
										Endpoint:       nexusEndpoint,
										Operation:      KitchenSinkNexusOperationName,
										Input:          &NexusOperationRequest{Action: &NexusOperationRequest_Echo{Echo: "ruby-nexus-echo"}},
										ExpectedOutput: echoPayload,
									},
								},
							},
						}),
						DefaultRemoteActivity,
					)),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"client"}}
				ActivityTaskStarted
				ActivityTaskCompleted`),
		},
		{
			name: "Standalone/Async/StartWorkflow",
			testInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: ListActionSet(ClientActivity(
						ClientActions(&ClientAction{
							Variant: &ClientAction_DoStandaloneNexusOperation{
								DoStandaloneNexusOperation: &DoStandaloneNexusOperation{
									Operation: &ExecuteNexusOperation{
										Endpoint:  nexusEndpoint,
										Operation: KitchenSinkNexusOperationName,
										Input: &NexusOperationRequest{
											Action: &NexusOperationRequest_WorkflowAction{
												WorkflowAction: &NexusWorkflowAction{
													StartOptions: &NexusWorkflowStartOptions{
														WorkflowInput: &WorkflowInput{
															InitialActions: ListActionSet(NewReturnResultAction(echoPayload)),
														},
													},
													Action: &NexusWorkflowAction_Start{Start: &emptypb.Empty{}},
												},
											},
										},
										ExpectedOutput: echoPayload,
									},
								},
							},
						}),
						DefaultRemoteActivity,
					)),
				},
			},
			historyMatcher: PartialHistoryMatcher(`
				ActivityTaskScheduled {"activityType":{"name":"client"}}
				ActivityTaskStarted
				ActivityTaskCompleted`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testInput := proto.Clone(tc.testInput).(*TestInput)
			testInput.WorkflowInput.InitialActions = append(
				testInput.WorkflowInput.InitialActions,
				SingleActionSet(NewEmptyReturnResultAction()),
			)
			scenarioInfo := ScenarioInfo{
				ScenarioName: "kitchenSinkRubyNexusTest",
				RunID:        fmt.Sprintf("%s-%d", strings.ReplaceAll(t.Name(), "/", "-"), time.Now().Unix()),
				Configuration: RunConfiguration{
					Iterations: 1,
				},
			}
			executor := &KitchenSinkExecutor{
				TestInput: testInput,
				UpdateWorkflowOptions: func(_ context.Context, _ *Run, opts *KitchenSinkWorkflowOptions) error {
					opts.StartOptions.ID = scenarioInfo.RunID
					opts.StartOptions.WorkflowExecutionTimeout = 30 * time.Second
					return nil
				},
			}
			testSupportedFeature(t, env, executor, scenarioInfo, tc, clioptions.LangRuby)
		})
	}
}
