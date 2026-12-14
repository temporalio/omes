package io.temporal.omes.workerlib.kitchensink;

import io.nexusrpc.OperationException;
import io.nexusrpc.handler.HandlerException;
import io.nexusrpc.handler.OperationHandler;
import io.nexusrpc.handler.OperationImpl;
import io.nexusrpc.handler.ServiceImpl;
import io.temporal.api.common.v1.Payload;
import io.temporal.api.common.v1.WorkflowExecution;
import io.temporal.client.UpdateOptions;
import io.temporal.client.WorkflowClient;
import io.temporal.client.WorkflowOptions;
import io.temporal.client.WorkflowStub;
import io.temporal.client.WorkflowUpdateStage;
import io.temporal.common.converter.DefaultDataConverter;
import io.temporal.common.converter.RawValue;
import io.temporal.nexus.Nexus;
import io.temporal.nexus.TemporalNexusClient;
import io.temporal.nexus.TemporalOperationHandler;
import io.temporal.nexus.TemporalOperationResult;
import io.temporal.omes.KitchenSink;
import java.time.Duration;

@ServiceImpl(service = KitchenSinkNexusService.class)
public class KitchenSinkNexusServiceImpl {
  @OperationImpl
  public OperationHandler<KitchenSink.NexusOperationRequest, RawValue> execute() {
    return TemporalOperationHandler.create(this::start);
  }

  private TemporalOperationResult<RawValue> start(
      TemporalNexusClient nexusClient, KitchenSink.NexusOperationRequest request)
      throws OperationException {
    if (request.hasEcho()) {
      return TemporalOperationResult.sync(raw(request.getEcho()));
    }
    if (!request.hasWorkflowAction()) {
      throw unsupported("Unsupported Nexus request: " + request.getActionCase());
    }

    KitchenSink.NexusWorkflowAction action = request.getWorkflowAction();
    WorkflowClient client = nexusClient.getWorkflowClient();
    String workflowId = action.getWorkflowId();
    switch (action.getActionCase()) {
      case START:
        if (!action.getRunId().isEmpty()) {
          throw badRequest("Nexus workflow start cannot select a run ID");
        }
        KitchenSink.NexusWorkflowStartOptions startOptions = action.getStartOptions();
        WorkflowOptions.Builder options =
            WorkflowOptions.newBuilder()
                .setWorkflowId(
                    workflowId.isEmpty()
                        ? Nexus.getOperationContext().getInfo().getRequestId()
                        : workflowId)
                .setTaskQueue(
                    startOptions.getTaskQueue().isEmpty()
                        ? Nexus.getOperationContext().getInfo().getTaskQueue()
                        : startOptions.getTaskQueue())
                .setWorkflowExecutionTimeout(Duration.ofHours(1));
        if (startOptions.getWorkflowIdConflictPolicyValue() != 0) {
          options.setWorkflowIdConflictPolicy(startOptions.getWorkflowIdConflictPolicy());
        }
        return nexusClient.startWorkflow(
            "kitchenSink", RawValue.class, options.build(), startOptions.getWorkflowInput());
      case SIGNAL:
        if (workflowId.isEmpty()) {
          throw badRequest("Nexus signal requires a workflow ID");
        }
        KitchenSink.DoSignal signal = action.getSignal();
        String signalName;
        Object[] signalArgs;
        if (signal.hasDoSignalActions()) {
          signalName = "do_actions_signal";
          signalArgs = new Object[] {signal.getDoSignalActions()};
        } else if (signal.hasCustom()) {
          signalName = signal.getCustom().getName();
          signalArgs = signal.getCustom().getArgsList().stream().map(RawValue::new).toArray();
        } else {
          throw unsupported("Unsupported Nexus signal");
        }
        if (signal.getWithStart()) {
          if (!action.getRunId().isEmpty()) {
            throw badRequest("Nexus signal-with-start cannot select a run ID");
          }
          io.temporal.api.enums.v1.WorkflowIdConflictPolicy conflictPolicy =
              action.getStartOptions().getWorkflowIdConflictPolicyValue() == 0
                  ? io.temporal.api.enums.v1.WorkflowIdConflictPolicy
                      .WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING
                  : action.getStartOptions().getWorkflowIdConflictPolicy();
          WorkflowOptions optionsForStart =
              WorkflowOptions.newBuilder()
                  .setWorkflowId(workflowId)
                  .setTaskQueue(
                      action.getStartOptions().getTaskQueue().isEmpty()
                          ? Nexus.getOperationContext().getInfo().getTaskQueue()
                          : action.getStartOptions().getTaskQueue())
                  .setWorkflowExecutionTimeout(Duration.ofHours(1))
                  .setWorkflowIdConflictPolicy(conflictPolicy)
                  .build();
          client
              .newUntypedWorkflowStub("kitchenSink", optionsForStart)
              .signalWithStart(
                  signalName,
                  signalArgs,
                  new Object[] {action.getStartOptions().getWorkflowInput()});
        } else {
          target(client, action).signal(signalName, signalArgs);
        }
        return TemporalOperationResult.sync(raw(workflowId));
      case QUERY:
        if (!action.getQuery().hasReportState()) {
          throw unsupported("Unsupported Nexus query");
        }
        return TemporalOperationResult.sync(
            target(client, action).query("report_state", RawValue.class, (Object) null));
      case UPDATE:
        KitchenSink.DoUpdate update = action.getUpdate();
        if (!update.hasDoActions() || update.getWithStart()) {
          throw unsupported("Unsupported Nexus update variant");
        }
        UpdateOptions.Builder<RawValue> updateOptions =
            UpdateOptions.newBuilder(RawValue.class)
                .setUpdateName("do_actions_update")
                .setWaitForStage(WorkflowUpdateStage.ACCEPTED);
        if (!update.getUpdateId().isEmpty()) {
          updateOptions.setUpdateId(update.getUpdateId());
        }
        if (action.getRunId().isEmpty()) {
          return nexusClient.startWorkflowUpdate(
              KitchenSinkWorkflow.class,
              workflowId,
              KitchenSinkWorkflow::doActionsUpdate,
              update.getDoActions(),
              updateOptions.build());
        }
        return nexusClient.startWorkflowUpdate(
            KitchenSinkWorkflow.class,
            WorkflowExecution.newBuilder()
                .setWorkflowId(workflowId)
                .setRunId(action.getRunId())
                .build(),
            KitchenSinkWorkflow::doActionsUpdate,
            update.getDoActions(),
            updateOptions.build());
      default:
        throw unsupported("Unsupported Nexus workflow action: " + action.getActionCase());
    }
  }

  private static HandlerException unsupported(String message) {
    return new HandlerException(
        HandlerException.ErrorType.NOT_IMPLEMENTED,
        message,
        HandlerException.RetryBehavior.NON_RETRYABLE);
  }

  private static HandlerException badRequest(String message) {
    return new HandlerException(
        HandlerException.ErrorType.BAD_REQUEST,
        message,
        HandlerException.RetryBehavior.NON_RETRYABLE);
  }

  private WorkflowStub target(WorkflowClient client, KitchenSink.NexusWorkflowAction action) {
    return client.newUntypedWorkflowStub(
        action.getWorkflowId(),
        java.util.Optional.ofNullable(action.getRunId().isEmpty() ? null : action.getRunId()),
        java.util.Optional.empty());
  }

  private RawValue raw(String value) {
    Payload payload = DefaultDataConverter.STANDARD_INSTANCE.toPayload(value).orElseThrow();
    return new RawValue(payload);
  }
}
