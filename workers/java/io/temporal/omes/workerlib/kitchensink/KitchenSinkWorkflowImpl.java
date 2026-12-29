package io.temporal.omes.workerlib.kitchensink;

import com.google.protobuf.util.Durations;
import io.temporal.activity.ActivityCancellationType;
import io.temporal.activity.ActivityOptions;
import io.temporal.activity.LocalActivityOptions;
import io.temporal.api.common.v1.Payload;
import io.temporal.api.common.v1.WorkflowExecution;
import io.temporal.api.enums.v1.ParentClosePolicy;
import io.temporal.common.Priority;
import io.temporal.common.RetryOptions;
import io.temporal.common.VersioningIntent;
import io.temporal.common.converter.DefaultDataConverter;
import io.temporal.common.converter.RawValue;
import io.temporal.failure.ActivityFailure;
import io.temporal.failure.ApplicationFailure;
import io.temporal.failure.CanceledFailure;
import io.temporal.failure.ChildWorkflowFailure;
import io.temporal.failure.TemporalFailure;
import io.temporal.internal.common.SearchAttributesUtil;
import io.temporal.omes.KitchenSink;
import io.temporal.workflow.*;
import java.time.Duration;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import javax.annotation.Nonnull;
import org.slf4j.Logger;

public class KitchenSinkWorkflowImpl implements KitchenSinkWorkflow {
  public static final Logger log = Workflow.getLogger(KitchenSinkWorkflowImpl.class);
  KitchenSink.WorkflowState state = KitchenSink.WorkflowState.getDefaultInstance();
  WorkflowQueue<KitchenSink.ActionSet> signalActionQueue = Workflow.newWorkflowQueue(1_000);
  private final Set<Integer> expectedSignalIds = new HashSet<>();
  private final Set<Integer> receivedSignalIds = new HashSet<>();
  private final List<PendingNexusOperation> pendingNexusOperations = new ArrayList<>();
  private final List<CancellationScope> activeHandlers = new ArrayList<>();
  private final KitchenSink.WorkflowCancelBehavior onCancel;
  private boolean workflowCancelRequested;

  @WorkflowInit
  public KitchenSinkWorkflowImpl(KitchenSink.WorkflowInput input) {
    onCancel = input != null && input.hasOnCancel() ? input.getOnCancel() : null;
    if (onCancel != null) {
      CancellationScope.current()
          .getCancellationRequest()
          .thenApply(
              reason -> {
                workflowCancelRequested = true;
                activeHandlers.forEach(scope -> scope.cancel(reason));
                return null;
              });
    }
  }

  private static final class PendingNexusOperation {
    final KitchenSink.ExecuteNexusOperation operation;
    final Promise<RawValue> result;

    PendingNexusOperation(KitchenSink.ExecuteNexusOperation operation, Promise<RawValue> result) {
      this.operation = operation;
      this.result = result;
    }
  }

  @Override
  public RawValue execute(KitchenSink.WorkflowInput input) {
    try {
      return executeActions(input);
    } catch (TemporalFailure failure) {
      if (onCancel == null || !workflowCancelRequested || !hasCanceledCause(failure)) {
        throw failure;
      }
      Payload[] cleanupResult = new Payload[1];
      try {
        Workflow.newDetachedCancellationScope(
                () -> cleanupResult[0] = handleActionSet(onCancel.getCleanupActions()))
            .run();
      } catch (TemporalFailure cleanupFailure) {
        if (onCancel.getSwallowCancel()) {
          throw cleanupFailure;
        }
      }
      if (!onCancel.getSwallowCancel()) {
        throw failure;
      }
      return cleanupResult[0] == null ? null : new RawValue(cleanupResult[0]);
    }
  }

  private static boolean hasCanceledCause(Throwable failure) {
    for (Throwable cause = failure; cause != null; cause = cause.getCause()) {
      if (cause instanceof CanceledFailure) {
        return true;
      }
    }
    return false;
  }

  private RawValue executeActions(KitchenSink.WorkflowInput input) {
    if (input != null) {
      expectedSignalIds.addAll(input.getExpectedSignalIdsList());
      if (expectedSignalIds.isEmpty()) {
        for (int id = 1; id <= input.getExpectedSignalCount(); id++) {
          expectedSignalIds.add(id);
        }
      }
      receivedSignalIds.addAll(input.getReceivedSignalIdsList());
      expectedSignalIds.removeAll(receivedSignalIds);
    }
    // Run all initial input actions
    Payload initialReturnValue = null;
    if (input != null) {
      for (KitchenSink.ActionSet actionSet : input.getInitialActionsList()) {
        Payload result = handleActionSet(actionSet);
        if (result != null) {
          // Store return value but continue to check signal deduplication
          initialReturnValue = result;
          break;
        }
      }
    }

    // If initial actions returned a value, return it now
    if (initialReturnValue != null) {
      waitForExpectedSignals();
      return new RawValue(initialReturnValue);
    }

    // Run all actions from signals
    while (true) {
      KitchenSink.ActionSet actionSet = signalActionQueue.cancellableTake();
      Payload result = handleActionSet(actionSet);
      if (result != null) {
        waitForExpectedSignals();
        return new RawValue(result);
      }
    }
  }

  @Override
  public void doActionsSignal(KitchenSink.DoSignal.DoSignalActions signalActions) {
    int signalId = signalActions.getSignalId();
    if (signalId != 0 && !receivedSignalIds.add(signalId)) {
      return;
    }
    expectedSignalIds.remove(signalId);
    if (signalActions.hasDoActionsInMain()) {
      signalActionQueue.put(signalActions.getDoActionsInMain());
    } else if (signalActions.hasDoActions()) {
      try {
        handleHandlerActions(signalActions.getDoActions());
      } catch (TemporalFailure failure) {
        if (onCancel == null || !workflowCancelRequested || !hasCanceledCause(failure)) {
          throw failure;
        }
      }
    } else {
      throw ApplicationFailure.newNonRetryableFailure(
          "Signal actions must have a recognizable variant", "");
    }
  }

  private void waitForExpectedSignals() {
    Duration executionTimeout = Workflow.getInfo().getWorkflowExecutionTimeout();
    Duration waitTimeout =
        executionTimeout == null
            ? Duration.ofSeconds(60)
            : Duration.ofSeconds(Math.max(executionTimeout.getSeconds() - 10, 1));
    boolean ready =
        Workflow.await(
            waitTimeout, () -> expectedSignalIds.isEmpty() && Workflow.isEveryHandlerFinished());
    if (onCancel != null) {
      CancellationScope.throwCanceled();
    }
    if (!ready) {
      throw ApplicationFailure.newNonRetryableFailure(
          "missing signals: " + expectedSignalIds, "MissingSignals");
    }
  }

  @Override
  public RawValue doActionsUpdate(KitchenSink.DoActionsUpdate updateInput) {
    Payload result = handleHandlerActions(updateInput.getDoActions());
    if (result != null) {
      return new RawValue(result);
    }
    return new RawValue(DefaultDataConverter.STANDARD_INSTANCE.toPayload(this.state).orElseThrow());
  }

  private Payload handleHandlerActions(KitchenSink.ActionSet actions) {
    if (onCancel == null) {
      return handleActionSet(actions);
    }
    if (workflowCancelRequested) {
      throw new CanceledFailure("Workflow cancellation requested");
    }
    Payload[] result = new Payload[1];
    CancellationScope scope =
        Workflow.newCancellationScope(() -> result[0] = handleActionSet(actions));
    activeHandlers.add(scope);
    try {
      scope.run();
      return result[0];
    } finally {
      activeHandlers.remove(scope);
    }
  }

  @Override
  public void doActionsUpdateValidator(KitchenSink.DoActionsUpdate updateInput) {
    if (updateInput.hasRejectMe()) {
      throw new RuntimeException("Rejected");
    }
  }

  @Override
  public KitchenSink.WorkflowState reportState(Object queryInput) {
    return state;
  }

  private Payload handleActionSet(KitchenSink.ActionSet actionSet) {
    if (actionSet == null) {
      return null;
    }
    // If these are non-concurrent, just execute and return if requested
    if (!actionSet.getConcurrent()) {
      for (KitchenSink.Action action : actionSet.getActionsList()) {
        Payload actionResult = handleAction(action);
        if (actionResult != null) {
          return actionResult;
        }
      }
      return null;
    }

    CompletablePromise<Payload> returnResult = Workflow.newPromise();
    List<Promise<Void>> results = new ArrayList<>(actionSet.getActionsList().size());
    for (KitchenSink.Action action : actionSet.getActionsList()) {
      results.add(
          Async.procedure(
              () -> {
                try {
                  Payload actionResult = handleAction(action);
                  if (actionResult != null) {
                    returnResult.complete(actionResult);
                  }
                } catch (Exception e) {
                  returnResult.completeExceptionally(
                      e instanceof RuntimeException
                          ? (RuntimeException) e
                          : new RuntimeException(e));
                }
              }));
    }
    Promise.anyOf(
            Promise.allOf(results),
            returnResult,
            CancellationScope.current().getCancellationRequest())
        .get();
    CancellationScope.throwCanceled();

    if (returnResult.isCompleted()) {
      return returnResult.get();
    } else {
      return null;
    }
  }

  @SuppressWarnings("deprecation")
  private Payload handleAction(KitchenSink.Action action) {
    if (action.hasReturnResult()) {
      KitchenSink.ReturnResultAction result = action.getReturnResult();
      return result.getReturnThis();
    } else if (action.hasReturnError()) {
      KitchenSink.ReturnErrorAction error = action.getReturnError();
      throw ApplicationFailure.newFailure(error.getFailure().getMessage(), "");
    } else if (action.hasContinueAsNew()) {
      KitchenSink.ContinueAsNewAction continueAsNew = action.getContinueAsNew();
      Workflow.await(Workflow::isEveryHandlerFinished);

      // Preserve search attributes across continue-as-new
      io.temporal.common.SearchAttributes currentSearchAttributes =
          Workflow.getTypedSearchAttributes();

      ContinueAsNewOptions options =
          currentSearchAttributes != null && currentSearchAttributes.size() > 0
              ? ContinueAsNewOptions.newBuilder()
                  .setTypedSearchAttributes(currentSearchAttributes)
                  .build()
              : null;
      Workflow.continueAsNew(options, rawArgs(continueAsNew.getArgumentsList()));
    } else if (action.hasTimer()) {
      KitchenSink.TimerAction timer = action.getTimer();
      CancellationScope scope =
          Workflow.newCancellationScope(
              () -> {
                Promise<Void> timerPromise =
                    Workflow.newTimer(Duration.ofMillis(timer.getMilliseconds()));
                handlePromise(timerPromise, timer.getAwaitableChoice());
              });
      scope.run();
    } else if (action.hasExecActivity()) {
      KitchenSink.ExecuteActivityAction activity = action.getExecActivity();
      launchActivity(activity);
    } else if (action.hasExecChildWorkflow()) {
      KitchenSink.ExecuteChildWorkflowAction childWorkflow = action.getExecChildWorkflow();
      launchChildWorkflow(childWorkflow);
    } else if (action.hasSetWorkflowState()) {
      KitchenSink.WorkflowState workflowState = action.getSetWorkflowState();
      state = workflowState;
    } else if (action.hasAwaitWorkflowState()) {
      KitchenSink.AwaitWorkflowState awaitWorkflowState = action.getAwaitWorkflowState();
      Workflow.await(
          () -> {
            if (onCancel != null) {
              CancellationScope.throwCanceled();
            }
            return awaitWorkflowState
                .getValue()
                .equals(state.getKvsOrDefault(awaitWorkflowState.getKey(), ""));
          });
    } else if (action.hasNestedActionSet()) {
      KitchenSink.ActionSet nestedActionSet = action.getNestedActionSet();
      return handleActionSet(nestedActionSet);
    } else if (action.hasSendSignal()) {
      KitchenSink.SendSignalAction sendSignal = action.getSendSignal();
      ExternalWorkflowStub stub =
          Workflow.newUntypedExternalWorkflowStub(
              WorkflowExecution.newBuilder()
                  .setWorkflowId(sendSignal.getWorkflowId())
                  .setRunId(sendSignal.getRunId())
                  .build());
      CancellationScope scope =
          Workflow.newCancellationScope(
              () -> {
                Promise<Void> promise =
                    Async.procedure(
                        stub::signal,
                        sendSignal.getSignalName(),
                        new RawValue(sendSignal.getArg()));
                handlePromise(promise, sendSignal.getAwaitableChoice());
              });
      scope.run();
    } else if (action.hasCancelWorkflow()) {
      KitchenSink.CancelWorkflowAction cancel = action.getCancelWorkflow();
      Workflow.newUntypedExternalWorkflowStub(
              WorkflowExecution.newBuilder()
                  .setWorkflowId(cancel.getWorkflowId())
                  .setRunId(cancel.getRunId())
                  .build())
          .cancel();
    } else if (action.hasUpsertSearchAttributes()) {
      KitchenSink.UpsertSearchAttributesAction upsertSearchAttributes =
          action.getUpsertSearchAttributes();
      Workflow.upsertSearchAttributes(upsertSearchAttributes.getSearchAttributes());
    } else if (action.hasSetPatchMarker()) {
      KitchenSink.SetPatchMarkerAction patchMarker = action.getSetPatchMarker();
      if (Workflow.getVersion(patchMarker.getPatchId(), -1, 1) == 1) {
        handleAction(patchMarker.getInnerAction());
      }
    } else if (action.hasUpsertMemo()) {
      KitchenSink.UpsertMemoAction upsertMemoAction = action.getUpsertMemo();
      Map<String, Object> memo = new HashMap();
      upsertMemoAction.getUpsertedMemo().getFieldsMap().forEach(memo::put);
      Workflow.upsertMemo(memo);
    } else if (action.hasNexusOperation()) {
      executeNexusOperation(action.getNexusOperation());
    } else if (action.hasAwaitPendingActions()) {
      List<PendingNexusOperation> pending = new ArrayList<>(pendingNexusOperations);
      pendingNexusOperations.clear();
      for (PendingNexusOperation operation : pending) {
        checkNexusOutput(operation.operation, operation.result.get());
      }
    } else {
      throw ApplicationFailure.newNonRetryableFailure("Unrecognized action", "");
    }
    return null;
  }

  private void executeNexusOperation(KitchenSink.ExecuteNexusOperation operation) {
    NexusServiceStub service =
        Workflow.newUntypedNexusServiceStub(
            "kitchen-sink",
            NexusServiceOptions.newBuilder().setEndpoint(operation.getEndpoint()).build());
    List<Promise<RawValue>> canceled = new ArrayList<>(1);
    CancellationScope scope =
        Workflow.newCancellationScope(
            () -> {
              NexusOperationHandle<RawValue> handle =
                  service.start(operation.getOperation(), RawValue.class, operation.getInput());
              Promise<RawValue> result = handle.getResult();
              // Abandoned and canceled operations can fail after their action has moved on.
              // Observe both futures so those intentional outcomes are not reported as leaks.
              handle.getExecution().handle((ignored, failure) -> null);
              result.handle((ignored, failure) -> null);
              switch (operation.getAwaitableChoice().getConditionCase()) {
                case ABANDON:
                  return;
                case CANCEL_BEFORE_STARTED:
                  CancellationScope.current().cancel();
                  return;
                case CANCEL_AFTER_STARTED:
                  handle.getExecution().get();
                  CancellationScope.current().cancel();
                  canceled.add(result);
                  return;
                case WAIT_STARTED:
                  handle.getExecution().get();
                  pendingNexusOperations.add(new PendingNexusOperation(operation, result));
                  return;
                case CANCEL_AFTER_COMPLETED:
                  checkNexusOutput(operation, result.get());
                  CancellationScope.current().cancel();
                  return;
                case WAIT_FINISH:
                case CONDITION_NOT_SET:
                  checkNexusOutput(operation, result.get());
                  return;
                default:
                  throw ApplicationFailure.newNonRetryableFailure(
                      "Unsupported Nexus await condition", "UnsupportedOperation");
              }
            });
    scope.run();
    for (Promise<RawValue> result : canceled) {
      if (!Workflow.await(Duration.ofSeconds(15), result::isCompleted)) {
        throw ApplicationFailure.newNonRetryableFailure(
            "Nexus cancellation did not complete", "NexusCancellationTimeout");
      }
    }
  }

  static void checkNexusOutput(KitchenSink.ExecuteNexusOperation operation, RawValue actual) {
    if (!operation.hasExpectedOutput()) {
      return;
    }
    Payload expected = operation.getExpectedOutput();
    if (actual == null || !nexusPayloadsEqual(expected, actual.getPayload())) {
      throw ApplicationFailure.newNonRetryableFailure(
          "Nexus operation output does not match expected output: "
              + expected.getData().toStringUtf8(),
          "NexusOutputMismatch");
    }
  }

  private static boolean nexusPayloadsEqual(Payload expected, Payload actual) {
    if (expected.equals(actual)) {
      return true;
    }
    String stateType = "temporal.omes.kitchen_sink.WorkflowState";
    if (!expected
            .getMetadataOrDefault("messageType", com.google.protobuf.ByteString.EMPTY)
            .toStringUtf8()
            .equals(stateType)
        || !actual
            .getMetadataOrDefault("messageType", com.google.protobuf.ByteString.EMPTY)
            .toStringUtf8()
            .equals(stateType)) {
      return false;
    }
    try {
      KitchenSink.WorkflowState expectedState =
          DefaultDataConverter.STANDARD_INSTANCE.fromPayload(
              expected, KitchenSink.WorkflowState.class, KitchenSink.WorkflowState.class);
      KitchenSink.WorkflowState actualState =
          DefaultDataConverter.STANDARD_INSTANCE.fromPayload(
              actual, KitchenSink.WorkflowState.class, KitchenSink.WorkflowState.class);
      return expectedState.equals(actualState);
    } catch (RuntimeException e) {
      return false;
    }
  }

  private void launchChildWorkflow(KitchenSink.ExecuteChildWorkflowAction executeChildWorkflow) {
    String childWorkflowType =
        executeChildWorkflow.getWorkflowType().isEmpty()
            ? "kitchenSink"
            : executeChildWorkflow.getWorkflowType();

    CancellationScope scope =
        Workflow.newCancellationScope(
            () -> {
              ChildWorkflowOptions.Builder optionsBuilder =
                  ChildWorkflowOptions.newBuilder()
                      .setWorkflowId(
                          executeChildWorkflow.getWorkflowId().isEmpty()
                              ? Workflow.randomUUID().toString()
                              : executeChildWorkflow.getWorkflowId());

              // Add typed search attributes if present
              if (!executeChildWorkflow.getSearchAttributesMap().isEmpty()) {
                io.temporal.api.common.v1.SearchAttributes protoSearchAttributes =
                    io.temporal.api.common.v1.SearchAttributes.newBuilder()
                        .putAllIndexedFields(executeChildWorkflow.getSearchAttributesMap())
                        .build();
                optionsBuilder.setTypedSearchAttributes(
                    SearchAttributesUtil.decodeTyped(protoSearchAttributes));
              }

              ChildWorkflowStub stub =
                  Workflow.newUntypedChildWorkflowStub(childWorkflowType, optionsBuilder.build());
              Promise<RawValue> result =
                  stub.executeAsync(RawValue.class, rawArgs(executeChildWorkflow.getInputList()));
              boolean expectCancelled = false;
              switch (executeChildWorkflow.getAwaitableChoice().getConditionCase()) {
                case ABANDON:
                  return;
                case CANCEL_BEFORE_STARTED:
                  CancellationScope.current().cancel();
                  expectCancelled = true;
                  break;
                case CANCEL_AFTER_STARTED:
                  stub.getExecution().get();
                  CancellationScope.current().cancel();
                  expectCancelled = true;
                  break;
                case CANCEL_AFTER_COMPLETED:
                  result.get();
                  CancellationScope.current().cancel();
                  expectCancelled = true;
                  break;
                case WAIT_FINISH:
                case CONDITION_NOT_SET:
                  result.get();
                  break;
              }

              if (expectCancelled) {
                try {
                  result.get();
                } catch (ChildWorkflowFailure e) {
                  if (!(e.getCause() instanceof CanceledFailure)) {
                    throw e;
                  }
                }
              }
            });
    scope.run();
  }

  private void launchActivity(KitchenSink.ExecuteActivityAction executeActivity) {
    ActivityDispatch dispatch = ActivityDispatch.nameAndArgs(executeActivity);
    String activityType = dispatch.type;
    List<Object> args = dispatch.args;

    RetryOptions retryOptions = buildRetryOptions(executeActivity.getRetryPolicy());

    if (executeActivity.hasIsLocal()) {
      LocalActivityOptions.Builder builder =
          LocalActivityOptions.newBuilder()
              .setStartToCloseTimeout(toJavaDuration(executeActivity.getStartToCloseTimeout()))
              .setRetryOptions(retryOptions);

      if (executeActivity.hasScheduleToCloseTimeout()) {
        builder.setScheduleToCloseTimeout(
            toJavaDuration(executeActivity.getScheduleToCloseTimeout()));
      }
      if (executeActivity.hasScheduleToStartTimeout()) {
        builder.setScheduleToStartTimeout(
            toJavaDuration(executeActivity.getScheduleToStartTimeout()));
      }

      CancellationScope scope =
          Workflow.newCancellationScope(
              () -> {
                Promise<byte[]> activityResult =
                    Workflow.newUntypedLocalActivityStub(builder.build())
                        .executeAsync(activityType, byte[].class, args.toArray());
                handlePromise(activityResult, executeActivity.getAwaitableChoice());
                assertPayloadResult(executeActivity, activityResult);
              });
      scope.run();
    } else {
      KitchenSink.RemoteActivityOptions remoteOptions = executeActivity.getRemote();
      ActivityOptions.Builder builder =
          ActivityOptions.newBuilder()
              .setScheduleToStartTimeout(
                  toJavaDuration(executeActivity.getScheduleToStartTimeout()))
              .setStartToCloseTimeout(toJavaDuration(executeActivity.getStartToCloseTimeout()))
              .setHeartbeatTimeout(toJavaDuration(executeActivity.getHeartbeatTimeout()))
              .setDisableEagerExecution(remoteOptions.getDoNotEagerlyExecute())
              .setVersioningIntent(getVersioningIntent(remoteOptions.getVersioningIntent()))
              .setCancellationType(getActivityCancellationType(remoteOptions.getCancellationType()))
              .setRetryOptions(retryOptions)
              .setPriority(activityPriority(executeActivity));

      if (executeActivity.hasScheduleToCloseTimeout()) {
        builder.setScheduleToCloseTimeout(
            toJavaDuration(executeActivity.getScheduleToCloseTimeout()));
      }

      String taskQueue = executeActivity.getTaskQueue();
      if (taskQueue != null && !taskQueue.isEmpty()) {
        builder.setTaskQueue(taskQueue);
      }

      CancellationScope scope =
          Workflow.newCancellationScope(
              () -> {
                Promise<byte[]> activityResult =
                    Workflow.newUntypedActivityStub(builder.build())
                        .executeAsync(activityType, byte[].class, args.toArray());
                handlePromise(activityResult, executeActivity.getAwaitableChoice());
                assertPayloadResult(executeActivity, activityResult);
              });
      scope.run();
    }
  }

  static Object[] rawArgs(List<Payload> args) {
    return args.stream().map(RawValue::new).toArray();
  }

  static Priority activityPriority(KitchenSink.ExecuteActivityAction activity) {
    io.temporal.api.common.v1.Priority priority = activity.getPriority();
    return Priority.newBuilder()
        .setPriorityKey(priority.getPriorityKey())
        .setFairnessKey(
            activity.getFairnessKey().isEmpty()
                ? priority.getFairnessKey()
                : activity.getFairnessKey())
        .setFairnessWeight(
            activity.getFairnessWeight() == 0
                ? priority.getFairnessWeight()
                : activity.getFairnessWeight())
        .build();
  }

  private void assertPayloadResult(
      KitchenSink.ExecuteActivityAction activity, Promise<byte[]> result) {
    if (!activity.hasPayload()) {
      return;
    }
    switch (activity.getAwaitableChoice().getConditionCase()) {
      case CONDITION_NOT_SET:
      case WAIT_FINISH:
      case CANCEL_AFTER_COMPLETED:
        byte[] output = result.get();
        if (output == null || output.length != activity.getPayload().getBytesToReturn()) {
          throw ApplicationFailure.newNonRetryableFailure(
              "payload activity returned an unexpected length", "PayloadResultMismatch");
        }
        break;
      default:
        break;
    }
  }

  private <V> void handlePromise(Promise<V> promise, KitchenSink.AwaitableChoice condition) {
    boolean expectCancelled = false;
    switch (condition.getConditionCase()) {
      case ABANDON:
        return;
      case CANCEL_BEFORE_STARTED:
        CancellationScope.current().cancel();
        expectCancelled = true;
        break;
      case CANCEL_AFTER_STARTED:
        // Wait a workflow task
        Workflow.sleep(Duration.ofMillis(1));
        CancellationScope.current().cancel();
        expectCancelled = true;
        break;
      case CANCEL_AFTER_COMPLETED:
        promise.get();
        CancellationScope.current().cancel();
        break;
      case WAIT_FINISH:
      case CONDITION_NOT_SET:
        promise.get();
        break;
      default:
        throw ApplicationFailure.newNonRetryableFailure(
            "Unsupported await condition: " + condition.getConditionCase(), "UnsupportedOperation");
    }

    if (expectCancelled) {
      try {
        promise.get();
      } catch (CanceledFailure e) {
      } catch (ActivityFailure e) {
        if (!(e.getCause() instanceof CanceledFailure)) {
          throw e;
        }
      }
    }
  }

  public static VersioningIntent getVersioningIntent(KitchenSink.VersioningIntent intent) {
    if (intent == null) {
      return null;
    }

    switch (intent) {
      case UNSPECIFIED:
        return VersioningIntent.VERSIONING_INTENT_UNSPECIFIED;
      case DEFAULT:
        return VersioningIntent.VERSIONING_INTENT_DEFAULT;
      case COMPATIBLE:
        return VersioningIntent.VERSIONING_INTENT_COMPATIBLE;
    }
    return null;
  }

  public static ActivityCancellationType getActivityCancellationType(
      KitchenSink.ActivityCancellationType cancellationType) {
    if (cancellationType == null) {
      return null;
    }

    switch (cancellationType) {
      case WAIT_CANCELLATION_COMPLETED:
        return ActivityCancellationType.WAIT_CANCELLATION_COMPLETED;
      case TRY_CANCEL:
        return ActivityCancellationType.TRY_CANCEL;
      case ABANDON:
        return ActivityCancellationType.ABANDON;
    }
    return null;
  }

  public static ParentClosePolicy getParentClosePolicy(
      KitchenSink.ParentClosePolicy parentClosePolicy) {
    if (parentClosePolicy == null) {
      return null;
    }

    switch (parentClosePolicy) {
      case PARENT_CLOSE_POLICY_UNSPECIFIED:
        return ParentClosePolicy.PARENT_CLOSE_POLICY_UNSPECIFIED;
      case PARENT_CLOSE_POLICY_ABANDON:
        return ParentClosePolicy.PARENT_CLOSE_POLICY_ABANDON;
      case PARENT_CLOSE_POLICY_TERMINATE:
        return ParentClosePolicy.PARENT_CLOSE_POLICY_TERMINATE;
      case PARENT_CLOSE_POLICY_REQUEST_CANCEL:
        return ParentClosePolicy.PARENT_CLOSE_POLICY_REQUEST_CANCEL;
    }
    return null;
  }

  @Nonnull
  public static Duration toJavaDuration(com.google.protobuf.Duration d) {
    if (d == null) {
      return Duration.ZERO;
    }
    return Duration.ofMillis(Durations.toMillis(d));
  }

  public static RetryOptions buildRetryOptions(io.temporal.api.common.v1.RetryPolicy proto) {
    RetryOptions.Builder builder =
        RetryOptions.newBuilder()
            .setDoNotRetry(proto.getNonRetryableErrorTypesList().toArray(new String[0]))
            .setMaximumAttempts(proto.getMaximumAttempts());
    Duration initialInterval = toJavaDuration(proto.getInitialInterval());
    if (initialInterval != Duration.ZERO) {
      builder.setInitialInterval(initialInterval);
    }
    Duration maximumInterval = toJavaDuration(proto.getMaximumInterval());
    if (maximumInterval != Duration.ZERO) {
      builder.setMaximumInterval(maximumInterval);
    }
    double backoff = proto.getBackoffCoefficient();
    if (backoff != 0.0) {
      builder.setBackoffCoefficient(backoff);
    }
    return builder.build();
  }

  public static com.google.protobuf.Duration toProtoDuration(Duration d) {
    if (d == null) {
      return Durations.ZERO;
    }
    return Durations.fromMillis(d.toMillis());
  }
}
