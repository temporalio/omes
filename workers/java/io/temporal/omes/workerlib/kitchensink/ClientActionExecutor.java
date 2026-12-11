package io.temporal.omes.workerlib.kitchensink;

import io.temporal.api.common.v1.WorkflowExecution;
import io.temporal.api.enums.v1.WorkflowIdConflictPolicy;
import io.temporal.api.workflowservice.v1.DescribeWorkflowExecutionRequest;
import io.temporal.client.ActivityClient;
import io.temporal.client.ActivityClientOptions;
import io.temporal.client.StartActivityOptions;
import io.temporal.client.UpdateOptions;
import io.temporal.client.WorkflowClient;
import io.temporal.client.WorkflowOptions;
import io.temporal.client.WorkflowStub;
import io.temporal.client.WorkflowUpdateStage;
import io.temporal.failure.ApplicationFailure;
import io.temporal.omes.KitchenSink;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.CompletableFuture;

public class ClientActionExecutor {

  private final WorkflowClient client;
  private final String workflowId;
  private final String workflowType = "kitchenSink";
  private final Object workflowInput = null;
  private final String taskQueue;
  private final boolean errOnUnimplemented;

  public ClientActionExecutor(WorkflowClient client, String workflowId, String taskQueue) {
    this(client, workflowId, taskQueue, false);
  }

  public ClientActionExecutor(
      WorkflowClient client, String workflowId, String taskQueue, boolean errOnUnimplemented) {
    this.client = client;
    this.workflowId = workflowId;
    this.taskQueue = taskQueue;
    this.errOnUnimplemented = errOnUnimplemented;
  }

  public void executeClientSequence(KitchenSink.ClientSequence clientSeq) {
    for (KitchenSink.ClientActionSet actionSet : clientSeq.getActionSetsList()) {
      executeClientActionSet(actionSet);
    }
  }

  private void executeClientActionSet(KitchenSink.ClientActionSet actionSet) {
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
      try {
        Thread.sleep(KitchenSinkWorkflowImpl.toJavaDuration(actionSet.getWaitAtEnd()).toMillis());
      } catch (InterruptedException e) {
        Thread.currentThread().interrupt();
        throw new RuntimeException(e);
      }
    }
    if (actionSet.getWaitForCurrentRunToFinishAtEnd()) {
      throw ApplicationFailure.newNonRetryableFailure(
          "wait_for_current_run_to_finish_at_end is not supported", "UnsupportedOperation");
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
      if (errOnUnimplemented) {
        throw ApplicationFailure.newNonRetryableFailure(
            "DoStandaloneNexusOperation is not supported", "UnsupportedOperation");
      }
      // Skip standalone nexus operations when not erroring on unimplemented
      System.out.println("Skipping standalone nexus operation (not implemented)");
    } else if (action.hasDoStandaloneActivity()) {
      executeStandaloneActivity(action.getDoStandaloneActivity());
    } else if (action.hasDoStandaloneActivityOperatorCommands()) {
      if (errOnUnimplemented) {
        throw ApplicationFailure.newNonRetryableFailure(
            "DoStandaloneActivityOperatorCommands is not supported", "UnsupportedOperation");
      }
      System.out.println("Skipping standalone activity operator commands (not implemented)");
    } else {
      throw new IllegalArgumentException("Client action must have a recognized variant");
    }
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

    StartActivityOptions.Builder options =
        StartActivityOptions.newBuilder()
            .setId("standalone-" + workflowId + "-" + System.nanoTime())
            .setTaskQueue(act.getTaskQueue())
            .setStartToCloseTimeout(
                KitchenSinkWorkflowImpl.toJavaDuration(act.getStartToCloseTimeout()))
            .setRetryOptions(KitchenSinkWorkflowImpl.buildRetryOptions(act.getRetryPolicy()));
    if (act.hasScheduleToCloseTimeout()) {
      options.setScheduleToCloseTimeout(
          KitchenSinkWorkflowImpl.toJavaDuration(act.getScheduleToCloseTimeout()));
    }
    if (act.hasScheduleToStartTimeout()) {
      options.setScheduleToStartTimeout(
          KitchenSinkWorkflowImpl.toJavaDuration(act.getScheduleToStartTimeout()));
    }
    if (act.hasHeartbeatTimeout()) {
      options.setHeartbeatTimeout(
          KitchenSinkWorkflowImpl.toJavaDuration(act.getHeartbeatTimeout()));
    }

    ActivityClient activityClient =
        ActivityClient.newInstance(
            client.getWorkflowServiceStubs(),
            ActivityClientOptions.newBuilder()
                .setNamespace(client.getOptions().getNamespace())
                .build());
    // Ask for byte[]: the payload activity returns raw bytes, and the raw converter
    // only deserializes into a byte array. The result-less execute overload asks for
    // java.lang.Void and fails on any activity that returns something. Activities
    // that return nothing send a null payload, which converts to null for any type.
    byte[] result =
        activityClient.execute(
            dispatch.type, byte[].class, options.build(), dispatch.args.toArray());
    if (act.hasPayload()
        && (result == null || result.length != act.getPayload().getBytesToReturn())) {
      throw new AssertionError("standalone payload activity returned an unexpected length");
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
