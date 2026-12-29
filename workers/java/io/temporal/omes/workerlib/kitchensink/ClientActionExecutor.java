package io.temporal.omes.workerlib.kitchensink;

import io.temporal.api.common.v1.WorkflowExecution;
import io.temporal.api.enums.v1.ActivityExecutionStatus;
import io.temporal.api.enums.v1.HistoryEventFilterType;
import io.temporal.api.enums.v1.PendingActivityState;
import io.temporal.api.enums.v1.WorkflowIdConflictPolicy;
import io.temporal.api.history.v1.HistoryEvent;
import io.temporal.api.workflowservice.v1.DescribeWorkflowExecutionRequest;
import io.temporal.api.workflowservice.v1.GetWorkflowExecutionHistoryRequest;
import io.temporal.api.workflowservice.v1.ResetActivityExecutionRequest;
import io.temporal.client.ActivityClient;
import io.temporal.client.ActivityClientOptions;
import io.temporal.client.ActivityExecutionDescription;
import io.temporal.client.ActivityOptionsUpdate;
import io.temporal.client.NexusClient;
import io.temporal.client.NexusClientOptions;
import io.temporal.client.StartActivityOptions;
import io.temporal.client.StartNexusOperationOptions;
import io.temporal.client.UntypedActivityHandle;
import io.temporal.client.UpdateOptions;
import io.temporal.client.WorkflowClient;
import io.temporal.client.WorkflowOptions;
import io.temporal.client.WorkflowStub;
import io.temporal.client.WorkflowUpdateStage;
import io.temporal.common.converter.RawValue;
import io.temporal.failure.ApplicationFailure;
import io.temporal.internal.common.WorkflowExecutionUtils;
import io.temporal.omes.KitchenSink;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.List;
import java.util.Optional;
import java.util.UUID;
import java.util.concurrent.CompletableFuture;
import java.util.function.Predicate;

public class ClientActionExecutor {

  private final WorkflowClient client;
  private final String workflowId;
  private final String workflowType = "kitchenSink";
  private final Object workflowInput = null;
  private final String taskQueue;
  private volatile String runId;

  public ClientActionExecutor(
      WorkflowClient client, String workflowId, String runId, String taskQueue) {
    this.client = client;
    this.workflowId = workflowId;
    this.taskQueue = taskQueue;
    this.runId = runId;
  }

  public void executeClientSequence(KitchenSink.ClientSequence clientSeq) {
    for (KitchenSink.ClientActionSet actionSet : clientSeq.getActionSetsList()) {
      executeClientActionSet(actionSet);
    }
  }

  private void executeClientActionSet(KitchenSink.ClientActionSet actionSet) {
    String currentRun = runId;
    if (actionSet.getConcurrent()) {
      List<CompletableFuture<Void>> actions = new ArrayList<>();
      for (KitchenSink.ClientAction action : actionSet.getActionsList()) {
        actions.add(CompletableFuture.runAsync(() -> executeClientAction(action)));
      }
      CompletableFuture.allOf(actions.toArray(new CompletableFuture[0])).join();
    } else {
      for (KitchenSink.ClientAction action : actionSet.getActionsList()) {
        executeClientAction(action);
      }
    }
    if (actionSet.hasWaitAtEnd()) {
      sleep(KitchenSinkWorkflowImpl.toJavaDuration(actionSet.getWaitAtEnd()));
    }
    if (actionSet.getWaitForCurrentRunToFinishAtEnd()) {
      waitForRunClose(currentRun);
    }
  }

  private void waitForRunClose(String currentRun) {
    WorkflowExecution execution =
        WorkflowExecution.newBuilder().setWorkflowId(workflowId).setRunId(currentRun).build();
    GetWorkflowExecutionHistoryRequest request =
        GetWorkflowExecutionHistoryRequest.newBuilder()
            .setNamespace(client.getOptions().getNamespace())
            .setExecution(execution)
            .setHistoryEventFilterType(HistoryEventFilterType.HISTORY_EVENT_FILTER_TYPE_CLOSE_EVENT)
            .setWaitNewEvent(true)
            .build();
    while (true) {
      var response =
          client.getWorkflowServiceStubs().blockingStub().getWorkflowExecutionHistory(request);
      if (response.getHistory().getEventsCount() == 0) {
        request = request.toBuilder().setNextPageToken(response.getNextPageToken()).build();
        continue;
      }
      HistoryEvent close = response.getHistory().getEvents(0);
      if (close.hasWorkflowExecutionContinuedAsNewEventAttributes()) {
        runId = close.getWorkflowExecutionContinuedAsNewEventAttributes().getNewExecutionRunId();
      } else {
        WorkflowExecutionUtils.getResultFromCloseEvent(
            execution, Optional.of(workflowType), close, client.getOptions().getDataConverter());
      }
      return;
    }
  }

  private void executeClientAction(KitchenSink.ClientAction action) {
    if (action.hasDoSignal()) {
      executeSignalAction(action.getDoSignal());
    } else if (action.hasDoUpdate()) {
      executeUpdateAction(action.getDoUpdate());
    } else if (action.hasDoQuery()) {
      executeQueryAction(action.getDoQuery());
    } else if (action.hasDoDescribe()) {
      client
          .getWorkflowServiceStubs()
          .blockingStub()
          .describeWorkflowExecution(
              DescribeWorkflowExecutionRequest.newBuilder()
                  .setNamespace(client.getOptions().getNamespace())
                  .setExecution(WorkflowExecution.newBuilder().setWorkflowId(workflowId).build())
                  .build());
    } else if (action.hasNestedActions()) {
      executeClientActionSet(action.getNestedActions());
    } else if (action.hasDoStandaloneNexusOperation()) {
      executeStandaloneNexusOperation(action.getDoStandaloneNexusOperation());
    } else if (action.hasDoStandaloneActivity()) {
      executeStandaloneActivity(action.getDoStandaloneActivity());
    } else if (action.hasDoStandaloneActivityOperatorCommands()) {
      executeStandaloneActivityOperatorCommands(action.getDoStandaloneActivityOperatorCommands());
    } else if (action.hasDoCancel()) {
      client.newUntypedWorkflowStub(workflowId).cancel(action.getDoCancel().getReason());
    } else {
      throw new IllegalArgumentException("Client action must have a recognized variant");
    }
  }

  private void executeStandaloneNexusOperation(KitchenSink.DoStandaloneNexusOperation action) {
    if (!action.hasOperation()) {
      throw new IllegalArgumentException("standalone Nexus operation requires operation");
    }
    KitchenSink.ExecuteNexusOperation operation = action.getOperation();
    if (operation.hasAwaitableChoice() && !operation.getAwaitableChoice().hasWaitFinish()) {
      throw new IllegalArgumentException("standalone Nexus operation only supports wait_finish");
    }
    NexusClient nexusClient =
        NexusClient.newInstance(
            client.getWorkflowServiceStubs(),
            NexusClientOptions.newBuilder()
                .setNamespace(client.getOptions().getNamespace())
                .setDataConverter(client.getOptions().getDataConverter())
                .build());
    RawValue result =
        nexusClient
            .newUntypedNexusServiceClient(operation.getEndpoint(), "kitchen-sink")
            .execute(
                operation.getOperation(),
                RawValue.class,
                StartNexusOperationOptions.newBuilder()
                    .setId("standalone-nexus-" + workflowId + "-" + UUID.randomUUID())
                    .setScheduleToCloseTimeout(Duration.ofSeconds(90))
                    .build(),
                operation.getInput());
    KitchenSinkWorkflowImpl.checkNexusOutput(operation, result);
  }

  private void executeSignalAction(KitchenSink.DoSignal signal) {
    String signalName;
    Object signalArgs;

    if (signal.hasDoSignalActions()) {
      signalName = "do_actions_signal";
      signalArgs = signal.getDoSignalActions();
    } else if (signal.hasCustom()) {
      signalName = signal.getCustom().getName();
      signalArgs = signal.getCustom().getArgsList().toArray();
    } else {
      throw new IllegalArgumentException("DoSignal must have a recognizable variant");
    }

    if (signal.getWithStart()) {
      WorkflowOptions options =
          WorkflowOptions.newBuilder()
              .setWorkflowId(workflowId)
              .setTaskQueue(taskQueue)
              .setWorkflowIdConflictPolicy(
                  WorkflowIdConflictPolicy.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING)
              .build();
      WorkflowStub stub = client.newUntypedWorkflowStub(workflowType, options);
      stub.signalWithStart(signalName, new Object[] {signalArgs}, new Object[] {workflowInput});
    } else {
      WorkflowStub stub = client.newUntypedWorkflowStub(workflowId);
      stub.signal(signalName, signalArgs);
    }
  }

  private void executeUpdateAction(KitchenSink.DoUpdate update) {
    String updateName;
    Object updateArgs;

    if (update.hasDoActions()) {
      updateName = "do_actions_update";
      updateArgs = update.getDoActions();
    } else if (update.hasCustom()) {
      updateName = update.getCustom().getName();
      updateArgs = update.getCustom().getArgsList().toArray();
    } else {
      throw new IllegalArgumentException("DoUpdate must have a recognizable variant");
    }

    try {
      UpdateOptions.Builder<KitchenSink.WorkflowState> updateOptions =
          UpdateOptions.newBuilder(KitchenSink.WorkflowState.class)
              .setUpdateName(updateName)
              .setWaitForStage(WorkflowUpdateStage.COMPLETED)
              .setUpdateId(update.getUpdateId().isEmpty() ? null : update.getUpdateId());

      if (update.getWithStart()) {
        WorkflowOptions workflowOptions =
            WorkflowOptions.newBuilder()
                .setWorkflowId(workflowId)
                .setTaskQueue(taskQueue)
                .setWorkflowIdConflictPolicy(
                    WorkflowIdConflictPolicy.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING)
                .build();
        WorkflowStub stub = client.newUntypedWorkflowStub(workflowType, workflowOptions);

        stub.executeUpdateWithStart(
            updateOptions.build(), new Object[] {updateArgs}, new Object[] {workflowInput});
      } else {
        WorkflowStub stub = client.newUntypedWorkflowStub(workflowId);
        stub.startUpdate(updateOptions.build(), updateArgs).getResult();
      }
    } catch (Exception e) {
      if (!update.getFailureExpected()) {
        throw e;
      }
      return;
    }
    if (update.getFailureExpected()) {
      throw new AssertionError("update succeeded when failure was expected");
    }
  }

  private void executeStandaloneActivity(KitchenSink.DoStandaloneActivity sa) {
    if (!sa.hasActivity()) {
      throw new IllegalArgumentException("DoStandaloneActivity.activity is required");
    }
    KitchenSink.ExecuteActivityAction act = sa.getActivity();
    ActivityDispatch dispatch = ActivityDispatch.nameAndArgs(act);

    StartActivityOptions options =
        ActivityDispatch.standaloneOptions(
                act, "standalone-" + workflowId + "-" + UUID.randomUUID(), taskQueue)
            .build();
    // Ask for byte[]: the payload activity returns raw bytes, and the raw converter
    // only deserializes into a byte array. The result-less execute overload asks for
    // java.lang.Void and fails on any activity that returns something. Activities
    // that return nothing send a null payload, which converts to null for any type.
    byte[] result =
        activityClient().execute(dispatch.type, byte[].class, options, dispatch.args.toArray());
    if (act.hasPayload()
        && (result == null || result.length != act.getPayload().getBytesToReturn())) {
      throw new AssertionError("standalone payload activity returned an unexpected length");
    }
  }

  private ActivityClient activityClient() {
    return ActivityClient.newInstance(
        client.getWorkflowServiceStubs(),
        ActivityClientOptions.newBuilder()
            .setNamespace(client.getOptions().getNamespace())
            .setDataConverter(client.getOptions().getDataConverter())
            .build());
  }

  private void executeStandaloneActivityOperatorCommands(
      KitchenSink.DoStandaloneActivityOperatorCommands command) {
    if (!command.hasActivity()) {
      throw new IllegalArgumentException(
          "DoStandaloneActivityOperatorCommands.activity is required");
    }
    switch (command.getCommandType()) {
      case COMMAND_TYPE_PAUSE:
      case COMMAND_TYPE_RESET:
      case COMMAND_TYPE_UPDATE:
        break;
      default:
        throw new IllegalArgumentException(
            "Unsupported activity operator command " + command.getCommandType());
    }
    KitchenSink.ExecuteActivityAction activity = command.getActivity();
    ActivityDispatch dispatch = ActivityDispatch.nameAndArgs(activity);
    String id = "standalone-activity-operator-" + UUID.randomUUID();
    UntypedActivityHandle handle =
        activityClient()
            .start(
                dispatch.type,
                ActivityDispatch.standaloneOptions(activity, id, taskQueue).build(),
                dispatch.args.toArray());
    try {
      ActivityExecutionDescription started =
          waitForActivityState(handle, ClientActionExecutor::isStarted);
      switch (command.getCommandType()) {
        case COMMAND_TYPE_PAUSE:
          handle.pause();
          waitForActivityState(
              handle,
              state ->
                  state.getStatus() == ActivityExecutionStatus.ACTIVITY_EXECUTION_STATUS_PAUSED
                      && state.getRunState() == PendingActivityState.PENDING_ACTIVITY_STATE_PAUSED);
          handle.unpause();
          waitForActivityState(handle, ClientActionExecutor::isStarted);
          break;
        case COMMAND_TYPE_RESET:
          Instant previousStarted = started.getLastStartedTime();
          client
              .getWorkflowServiceStubs()
              .blockingStub()
              .resetActivityExecution(
                  ResetActivityExecutionRequest.newBuilder()
                      .setNamespace(client.getOptions().getNamespace())
                      .setActivityId(id)
                      .setRunId(handle.getActivityRunId())
                      .setIdentity(client.getOptions().getIdentity())
                      .setResourceId("activity:" + id)
                      .setRequestId(UUID.randomUUID().toString())
                      .setResetHeartbeat(true)
                      .build());
          waitForActivityState(
              handle,
              state ->
                  isStarted(state)
                      && state.getAttempt() == 1
                      && state.getLastStartedTime().isAfter(previousStarted));
          break;
        case COMMAND_TYPE_UPDATE:
          Duration heartbeatTimeout = Duration.ofSeconds(4);
          var options =
              handle.updateOptions(ActivityOptionsUpdate.HEARTBEAT_TIMEOUT.set(heartbeatTimeout));
          if (!heartbeatTimeout.equals(options.getHeartbeatTimeout())) {
            throw new IllegalStateException(
                "Unexpected updated activity heartbeat timeout: " + options.getHeartbeatTimeout());
          }
          break;
        default:
          throw new AssertionError(command.getCommandType());
      }
      handle.getResult(RawValue.class);
    } catch (RuntimeException e) {
      try {
        handle.terminate("omes operator sequence failed");
      } catch (RuntimeException cleanup) {
        e.addSuppressed(cleanup);
      }
      throw e;
    }
  }

  private static boolean isStarted(ActivityExecutionDescription state) {
    return state.getStatus() == ActivityExecutionStatus.ACTIVITY_EXECUTION_STATUS_RUNNING
        && state.getRunState() == PendingActivityState.PENDING_ACTIVITY_STATE_STARTED;
  }

  private static ActivityExecutionDescription waitForActivityState(
      UntypedActivityHandle handle, Predicate<ActivityExecutionDescription> expected) {
    long deadline = System.nanoTime() + Duration.ofSeconds(10).toNanos();
    ActivityExecutionDescription state;
    do {
      state = handle.describe();
      if (expected.test(state)) {
        return state;
      }
      sleep(Duration.ofMillis(100));
    } while (System.nanoTime() < deadline);
    throw ApplicationFailure.newNonRetryableFailure(
        "Standalone activity did not reach the expected state: "
            + state.getStatus()
            + "/"
            + state.getRunState(),
        "StandaloneActivityStateMismatch");
  }

  private static void sleep(Duration duration) {
    try {
      Thread.sleep(duration.toMillis());
    } catch (InterruptedException e) {
      Thread.currentThread().interrupt();
      throw new RuntimeException(e);
    }
  }

  private void executeQueryAction(KitchenSink.DoQuery query) {
    try {
      WorkflowStub stub = client.newUntypedWorkflowStub(workflowId);

      if (query.hasReportState()) {
        stub.query("report_state", KitchenSink.WorkflowState.class, (Object) null);
      } else if (query.hasCustom()) {
        String queryName = query.getCustom().getName();
        Object[] queryArgs = query.getCustom().getArgsList().toArray();
        stub.query(queryName, Object.class, queryArgs);
      } else {
        throw new IllegalArgumentException("DoQuery must have a recognizable variant");
      }
    } catch (Exception e) {
      if (!query.getFailureExpected()) {
        throw e;
      }
      return;
    }
    if (query.getFailureExpected()) {
      throw new AssertionError("query succeeded when failure was expected");
    }
  }
}
