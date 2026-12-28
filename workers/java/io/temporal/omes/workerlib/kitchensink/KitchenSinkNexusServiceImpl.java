package io.temporal.omes.workerlib.kitchensink;

import io.nexusrpc.OperationException;
import io.nexusrpc.handler.HandlerException;
import io.nexusrpc.handler.OperationHandler;
import io.nexusrpc.handler.OperationImpl;
import io.nexusrpc.handler.ServiceImpl;
import io.temporal.api.common.v1.Payload;
import io.temporal.api.common.v1.WorkflowExecution;
import io.temporal.api.enums.v1.WorkflowIdConflictPolicy;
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
    if (request.hasStartActivity()) {
      KitchenSink.ExecuteActivityAction activity = request.getStartActivity();
      ActivityDispatch dispatch = ActivityDispatch.nameAndArgs(activity);
      return nexusClient.startActivity(
          dispatch.type,
          RawValue.class,
          ActivityDispatch.standaloneOptions(
                  activity,
                  "nexus-standalone-activity-"
                      + Nexus.getOperationContext().getInfo().getRequestId(),
                  Nexus.getOperationContext().getInfo().getTaskQueue())
              .build(),
          dispatch.args.toArray());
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
        return nexusClient.startWorkflow(
            "kitchenSink",
            RawValue.class,
            workflowOptions(
                action, WorkflowIdConflictPolicy.WORKFLOW_ID_CONFLICT_POLICY_UNSPECIFIED),
            action.getStartOptions().getWorkflowInput());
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
          client
              .newUntypedWorkflowStub(
                  "kitchenSink",
                  workflowOptions(
                      action, WorkflowIdConflictPolicy.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING))
              .signalWithStart(
                  signalName,
                  signalArgs,
                  new Object[] {action.getStartOptions().getWorkflowInput()});
        } else {
          target(client, action).signal(signalName, signalArgs);
        }
        return TemporalOperationResult.sync(raw(workflowId));
      case QUERY:
        KitchenSink.DoQuery query = action.getQuery();
        if (query.hasReportState()) {
          return TemporalOperationResult.sync(
              target(client, action).query("report_state", RawValue.class, (Object) null));
        } else if (query.hasCustom()) {
          return TemporalOperationResult.sync(
              target(client, action)
                  .query(
                      query.getCustom().getName(),
                      RawValue.class,
                      KitchenSinkWorkflowImpl.rawArgs(query.getCustom().getArgsList())));
        }
        throw unsupported("Unsupported Nexus query");
      case UPDATE:
        KitchenSink.DoUpdate update = action.getUpdate();
        if (workflowId.isEmpty()) {
          throw badRequest("Nexus update requires a workflow ID");
        }
        if (!update.hasDoActions() && !update.hasCustom()) {
          throw unsupported("Unsupported Nexus update variant");
        }
        UpdateOptions.Builder<RawValue> updateOptions =
            UpdateOptions.newBuilder(RawValue.class)
                .setUpdateName(
                    update.hasCustom() ? update.getCustom().getName() : "do_actions_update")
                .setWaitForStage(WorkflowUpdateStage.ACCEPTED);
        if (!update.getUpdateId().isEmpty()) {
          updateOptions.setUpdateId(update.getUpdateId());
        }
        if (update.getWithStart() || update.hasCustom()) {
          Object[] args =
              update.hasCustom()
                  ? KitchenSinkWorkflowImpl.rawArgs(update.getCustom().getArgsList())
                  : new Object[] {update.getDoActions()};
          if (update.getUpdateId().isEmpty()) {
            updateOptions.setUpdateId(Nexus.getOperationContext().getInfo().getRequestId());
          }
          // The Nexus-aware SDK exposes only typed updates without start. The untyped
          // client can perform these variants and return their results synchronously.
          updateOptions.setWaitForStage(WorkflowUpdateStage.COMPLETED);
          if (update.getWithStart()) {
            if (!action.getRunId().isEmpty()) {
              throw badRequest("Nexus update-with-start cannot select a run ID");
            }
            WorkflowStub stub =
                client.newUntypedWorkflowStub(
                    "kitchenSink",
                    workflowOptions(
                        action, WorkflowIdConflictPolicy.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING));
            return TemporalOperationResult.sync(
                stub.executeUpdateWithStart(
                    updateOptions.build(),
                    args,
                    new Object[] {action.getStartOptions().getWorkflowInput()}));
          }
          return TemporalOperationResult.sync(
              target(client, action).startUpdate(updateOptions.build(), args).getResult());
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

  private static WorkflowOptions workflowOptions(
      KitchenSink.NexusWorkflowAction action, WorkflowIdConflictPolicy defaultPolicy) {
    KitchenSink.NexusWorkflowStartOptions start = action.getStartOptions();
    return WorkflowOptions.newBuilder()
        .setWorkflowId(
            action.getWorkflowId().isEmpty()
                ? Nexus.getOperationContext().getInfo().getRequestId()
                : action.getWorkflowId())
        .setTaskQueue(
            start.getTaskQueue().isEmpty()
                ? Nexus.getOperationContext().getInfo().getTaskQueue()
                : start.getTaskQueue())
        .setWorkflowExecutionTimeout(Duration.ofHours(1))
        .setWorkflowIdConflictPolicy(
            start.getWorkflowIdConflictPolicyValue() == 0
                ? defaultPolicy
                : start.getWorkflowIdConflictPolicy())
        .build();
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
