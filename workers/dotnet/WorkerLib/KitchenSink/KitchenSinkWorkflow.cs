using System.Text.Json;
using System.Text.Json.Nodes;
using Temporal.Omes.KitchenSink;
using Temporalio.Activities;
using Temporalio.Api.Common.V1;
using Temporalio.Client;
using Temporalio.Common;
using Temporalio.Converters;
using Temporalio.Exceptions;
using Temporalio.Workflows;
using Priority = Temporalio.Api.Common.V1.Priority;

namespace Temporalio.Omes.WorkerLib.KitchenSink;

[Workflow("kitchenSink")]
public class KitchenSinkWorkflow
{
    private readonly Queue<ActionSet> actionSetQueue = new();
    private readonly List<Task> pendingActions = new();
    private readonly HashSet<int> expectedSignalIds = new();
    private readonly HashSet<int> receivedSignalIds = new();
    private bool signalTrackingReady;
    private bool cancelBehaviorEnabled;

    [WorkflowSignal("do_actions_signal")]
    public async Task DoActionsSignalAsync(DoSignal.Types.DoSignalActions doSignals)
    {
        await Workflow.WaitConditionAsync(() => signalTrackingReady);
        if (doSignals.SignalId != 0)
        {
            if (!receivedSignalIds.Add(doSignals.SignalId))
            {
                return;
            }
            expectedSignalIds.Remove(doSignals.SignalId);
        }

        if (doSignals.DoActionsInMain is { } inMain)
        {
            actionSetQueue.Enqueue(inMain);
        }
        else
        {
            try
            {
                await HandleActionSetAsync(doSignals.DoActions, Workflow.CancellationToken);
            }
            catch (Exception e) when (cancelBehaviorEnabled && IsWorkflowCancellation(e))
            {
                // The run method owns cancellation and cleanup.
            }
        }
    }

    [WorkflowUpdate("do_actions_update")]
    public async Task<object> DoActionsUpdateAsync(DoActionsUpdate actionsUpdate)
    {
        var retval = await HandleActionSetAsync(actionsUpdate.DoActions, Workflow.CancellationToken);
        if (retval != null)
        {
            return new RawValue(retval);
        }

        return CurrentWorkflowState;
    }

    [WorkflowUpdateValidator(nameof(DoActionsUpdateAsync))]
    public void DoActionsUpdateValidator(DoActionsUpdate actionsUpdate)
    {
        if (actionsUpdate.RejectMe != null)
        {
            throw new ApplicationFailureException("Rejected");
        }
    }

    [WorkflowQuery("report_state")]
    public WorkflowState CurrentWorkflowState { get; private set; } = new();

    [WorkflowRun]
    public async Task<RawValue?> RunAsync(WorkflowInput? workflowInput)
    {
        var onCancel = workflowInput?.OnCancel;
        cancelBehaviorEnabled = onCancel != null;
        try
        {
            var result = await RunActionsAsync(workflowInput);
            if (onCancel != null)
            {
                Workflow.CancellationToken.ThrowIfCancellationRequested();
            }
            return result;
        }
        catch (Exception e) when (onCancel != null && IsWorkflowCancellation(e))
        {
            await Workflow.WaitConditionAsync(() => Workflow.AllHandlersFinished, CancellationToken.None);
            Payload? result = null;
            try
            {
                if (onCancel.CleanupActions is { } cleanupActions)
                {
                    result = await HandleActionSetAsync(cleanupActions, CancellationToken.None);
                }
            }
            catch (FailureException cleanupFailure) when (!onCancel.SwallowCancel)
            {
                Workflow.Logger.LogWarning(cleanupFailure, "Cancellation cleanup failed");
            }

            if (onCancel.SwallowCancel)
            {
                return result == null ? null : new RawValue(result);
            }
            throw;
        }
    }

    private static bool IsWorkflowCancellation(Exception exception) =>
        Workflow.CancellationToken.IsCancellationRequested && TemporalException.IsCanceledException(exception);

    private async Task<RawValue?> RunActionsAsync(WorkflowInput? workflowInput)
    {
        if (workflowInput != null)
        {
            expectedSignalIds.UnionWith(workflowInput.ExpectedSignalIds);
            if (expectedSignalIds.Count == 0)
            {
                expectedSignalIds.UnionWith(Enumerable.Range(1, workflowInput.ExpectedSignalCount));
            }
            receivedSignalIds.UnionWith(workflowInput.ReceivedSignalIds);
            expectedSignalIds.ExceptWith(receivedSignalIds);
        }
        signalTrackingReady = true;

        // Run all initial input actions
        Payload? initialReturnValue = null;
        if (workflowInput?.InitialActions is { } actions)
        {
            foreach (var actionSet in actions)
            {
                var returnMe = await HandleMainActionSetAsync(actionSet);
                if (returnMe != null)
                {
                    // Store return value but continue to check signal deduplication
                    initialReturnValue = returnMe;
                    break;
                }
            }
        }

        // If initial actions returned a value, return it now
        if (initialReturnValue != null)
        {
            await WaitForExpectedSignalsAsync();
            return new RawValue(initialReturnValue);
        }

        // Run all actions from signals
        while (true)
        {
            if (expectedSignalIds.Count > 0)
            {
                if (!await Workflow.WaitConditionAsync(
                    () => actionSetQueue.Count > 0, SignalWaitTimeout()))
                {
                    throw MissingSignals();
                }
            }
            else
            {
                await Workflow.WaitConditionAsync(() => actionSetQueue.Count > 0);
            }
            var actionSet = actionSetQueue.Dequeue();
            var returnMe = await HandleMainActionSetAsync(actionSet);
            if (returnMe != null)
            {
                await WaitForExpectedSignalsAsync();
                return new RawValue(returnMe);
            }
        }
    }

    private async Task<Payload?> HandleMainActionSetAsync(ActionSet actionSet)
    {
        try
        {
            return await HandleActionSetAsync(actionSet, Workflow.CancellationToken);
        }
        catch (ContinueAsNewException)
        {
            // Signal handlers may still be executing actions when a signal queued a
            // continue-as-new action for the main workflow. Preserve their work before
            // ending this run.
            await Workflow.WaitConditionAsync(() => Workflow.AllHandlersFinished);
            throw;
        }
    }

    private async Task WaitForExpectedSignalsAsync()
    {
        if (!await Workflow.WaitConditionAsync(
            () => expectedSignalIds.Count == 0 && Workflow.AllHandlersFinished,
            SignalWaitTimeout()))
        {
            throw MissingSignals();
        }
    }

    private static TimeSpan SignalWaitTimeout() =>
        Workflow.Info.ExecutionTimeout is { } timeout && timeout > TimeSpan.Zero
            ? TimeSpan.FromSeconds(Math.Max(1, timeout.TotalSeconds - 10))
            : TimeSpan.FromSeconds(60);

    private ApplicationFailureException MissingSignals() => new(
        $"missing signals: {string.Join(", ", expectedSignalIds.Order())}");

    private async Task<Payload?> HandleActionSetAsync(ActionSet actionSet, CancellationToken cancellationToken)
    {
        if (cancelBehaviorEnabled)
        {
            cancellationToken.ThrowIfCancellationRequested();
        }
        Payload? returnMe = null;
        // If actions are non-concurrent, just execute and return if requested
        if (!actionSet.Concurrent)
        {
            foreach (var action in actionSet.Actions)
            {
                returnMe = await HandleActionAsync(action, cancellationToken);
                if (returnMe != null)
                {
                    return returnMe;
                }
            }

            return returnMe;
        }

        // If actions are concurrent, run them all, returning early if any action wishes to return
        var tasks = new List<Task>();

        // Local async function to process each action
        async Task ProcessActionAsync(Temporal.Omes.KitchenSink.Action action)
        {
            var result = await HandleActionAsync(action, cancellationToken);
            if (result != null)
            {
                returnMe = result;
            }
        }

        foreach (var action in actionSet.Actions)
        {
            tasks.Add(ProcessActionAsync(action));
        }

        var waitReturnSet = Workflow.WaitConditionAsync(() => returnMe != null, cancellationToken);
        var allTasksDone = Task.WhenAll(tasks);
        await Workflow.WhenAnyAsync(waitReturnSet, allTasksDone);

        if (allTasksDone.IsCompleted || waitReturnSet.IsCanceled)
        {
            await allTasksDone;
        }

        return returnMe;
    }

    private async Task<Payload?> HandleActionAsync(Temporal.Omes.KitchenSink.Action action, CancellationToken cancellationToken)
    {
        if (cancelBehaviorEnabled)
        {
            cancellationToken.ThrowIfCancellationRequested();
        }
        var tokenSrc = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        if (action.ReturnResult is { } rr)
        {
            return rr.ReturnThis;
        }
        else if (action.ReturnError is { } re)
        {
            throw new ApplicationFailureException(re.Failure.Message);
        }
        else if (action.ContinueAsNew is { } can)
        {
            if (can.Headers.Count > 0 ||
                can.VersioningIntent != Temporal.Omes.KitchenSink.VersioningIntent.Unspecified)
            {
                throw new ApplicationFailureException(
                    "Continue-as-new headers or versioning intent are not supported",
                    "UnsupportedOperation", nonRetryable: true);
            }
            var args = can.Arguments.Select(p => new RawValue(p)).ToArray();
            var options = new ContinueAsNewOptions
            {
                TaskQueue = string.IsNullOrEmpty(can.TaskQueue) ? null : can.TaskQueue,
                RunTimeout = can.WorkflowRunTimeout?.ToTimeSpan(),
                TaskTimeout = can.WorkflowTaskTimeout?.ToTimeSpan(),
                RetryPolicy = can.RetryPolicy == null
                    ? null : ActivityDispatch.RetryPolicyFromProto(can.RetryPolicy),
                Memo = can.Memo.Count == 0
                    ? null : can.Memo.ToDictionary(kv => kv.Key, kv => (object)new RawValue(kv.Value)),
                TypedSearchAttributes = can.SearchAttributes.Count == 0
                    ? null : SearchAttributeCollection.FromProto(
                        new SearchAttributes { IndexedFields = { can.SearchAttributes } }),
            };
            throw Workflow.CreateContinueAsNewException(
                string.IsNullOrEmpty(can.WorkflowType) ? "kitchenSink" : can.WorkflowType,
                args, options);
        }
        else if (action.Timer is { } timer)
        {
            await HandleAwaitableChoiceAsync(
                ToBool(Workflow.DelayAsync((int)timer.Milliseconds, tokenSrc.Token)),
                tokenSrc,
                timer.AwaitableChoice);
        }
        else if (action.ExecActivity is { } execActivity)
        {
            await HandleAwaitableChoiceAsync(
                ToBool(LaunchActivity(execActivity, tokenSrc)),
                tokenSrc,
                execActivity.AwaitableChoice
            );
        }
        else if (action.ExecChildWorkflow is { } execChild)
        {
            if (execChild.Headers.Count > 0 ||
                execChild.VersioningIntent != Temporal.Omes.KitchenSink.VersioningIntent.Unspecified ||
                !string.IsNullOrEmpty(execChild.Namespace) ||
                !string.IsNullOrEmpty(execChild.CronSchedule) ||
                (int)execChild.ParentClosePolicy != 0 ||
                (int)execChild.WorkflowIdReusePolicy != 0)
            {
                throw new ApplicationFailureException(
                    "Child workflow option is not supported", "UnsupportedOperation", nonRetryable: true);
            }
            var childType = string.IsNullOrEmpty(execChild.WorkflowType) ? "kitchenSink" : execChild.WorkflowType;
            var childId = string.IsNullOrEmpty(execChild.WorkflowId) ? null : execChild.WorkflowId;
            var tq = string.IsNullOrEmpty(execChild.TaskQueue) ? null : execChild.TaskQueue;
            var args = execChild.Input.Select(p => new RawValue(p)).ToArray();
            var options = new ChildWorkflowOptions
            {
                CancellationToken = tokenSrc.Token,
                CancellationType = execChild.CancellationType switch
                {
                    Temporal.Omes.KitchenSink.ChildWorkflowCancellationType.ChildWfTryCancel =>
                        Temporalio.Workflows.ChildWorkflowCancellationType.TryCancel,
                    Temporal.Omes.KitchenSink.ChildWorkflowCancellationType.ChildWfWaitCancellationRequested =>
                        Temporalio.Workflows.ChildWorkflowCancellationType.WaitCancellationRequested,
                    Temporal.Omes.KitchenSink.ChildWorkflowCancellationType.ChildWfWaitCancellationCompleted =>
                        Temporalio.Workflows.ChildWorkflowCancellationType.WaitCancellationCompleted,
                    _ => Temporalio.Workflows.ChildWorkflowCancellationType.WaitCancellationCompleted,
                },
                Id = childId,
                TaskQueue = tq,
                ExecutionTimeout = execChild.WorkflowExecutionTimeout?.ToTimeSpan(),
                TaskTimeout = execChild.WorkflowTaskTimeout?.ToTimeSpan(),
                RunTimeout = execChild.WorkflowRunTimeout?.ToTimeSpan(),
                RetryPolicy = execChild.RetryPolicy == null
                    ? null : ActivityDispatch.RetryPolicyFromProto(execChild.RetryPolicy),
                Memo = execChild.Memo.Count == 0
                    ? null : execChild.Memo.ToDictionary(kv => kv.Key, kv => (object)new RawValue(kv.Value)),
                TypedSearchAttributes = execChild.SearchAttributes.Count == 0
                    ? SearchAttributeCollection.Empty
                    : SearchAttributeCollection.FromProto(new SearchAttributes { IndexedFields = { execChild.SearchAttributes } }),
            };
            var childTask = Workflow.StartChildWorkflowAsync(childType, args, options);
            await HandleAwaitableChoiceAsync(childTask, tokenSrc, execChild.AwaitableChoice,
                afterStartedFn: async t => await t,
                afterCompletedFn: async t =>
                {
                    var childHandle = await t;
                    await childHandle.GetResultAsync<RawValue>();
                },
                awaitCompletionAfterCancel: execChild.CancellationType ==
                    Temporal.Omes.KitchenSink.ChildWorkflowCancellationType.ChildWfWaitCancellationCompleted);
        }
        else if (action.SetPatchMarker is { } setPatchMarker)
        {
            bool wasPatched;
            if (setPatchMarker.Deprecated)
            {
                Workflow.DeprecatePatch(setPatchMarker.PatchId);
                wasPatched = true;
            }
            else
            {
                wasPatched = Workflow.Patched(setPatchMarker.PatchId);
            }

            if (wasPatched)
            {
                return await HandleActionAsync(setPatchMarker.InnerAction, cancellationToken);
            }
        }
        else if (action.SetWorkflowState is { } setWorkflowState)
        {
            CurrentWorkflowState = setWorkflowState;
        }
        else if (action.AwaitWorkflowState is { } awaitWorkflowState)
        {
            await Workflow.WaitConditionAsync(() =>
            {
                if (!CurrentWorkflowState.Kvs.TryGetValue(awaitWorkflowState.Key, out string value))
                {
                    return false;
                }

                return value == awaitWorkflowState.Value;
            }, cancellationToken);
        }
        else if (action.UpsertMemo is { } upsertMemo)
        {
            var memoUpdates = new List<MemoUpdate>();
            foreach (var keyval in upsertMemo.UpsertedMemo.Fields)
            {
                memoUpdates.Add(MemoUpdate.ValueSet(keyval.Key, keyval.Value));
            }

            Workflow.UpsertMemo(memoUpdates.ToArray());
        }
        else if (action.UpsertSearchAttributes is { } upsertSearchAttributes)
        {
            var saUpdates = new List<SearchAttributeUpdate>();
            foreach (var keyval in upsertSearchAttributes.SearchAttributes)
            {
                if (keyval.Key == "KS_Keyword")
                {
                    saUpdates.Add(SearchAttributeUpdate.ValueSet(
                        SearchAttributeKey.CreateKeyword(keyval.Key),
                        JsonSerializer.Deserialize<string>(keyval.Value.Data.Span)!));
                }
                else if (keyval.Key == "KS_Int")
                {
                    saUpdates.Add(SearchAttributeUpdate.ValueSet(
                        SearchAttributeKey.CreateLong(keyval.Key),
                        JsonSerializer.Deserialize<long>(keyval.Value.Data.Span)));
                }
                else
                {
                    throw new ApplicationFailureException(
                        $"Search attribute {keyval.Key} is not supported",
                        "UnsupportedOperation", nonRetryable: true);
                }
            }

            Workflow.UpsertTypedSearchAttributes(saUpdates.ToArray());
        }
        else if (action.NestedActionSet is { } nestedActionSet)
        {
            return await HandleActionSetAsync(nestedActionSet, cancellationToken);
        }
        else if (action.AwaitPendingActions is { })
        {
            var pending = pendingActions.ToArray();
            pendingActions.Clear();
            await Task.WhenAll(pending);
        }
        else if (action.NexusOperation is { } nexusOperation)
        {
            var canceller = tokenSrc;
            var started = false;
            var nexusClient = Workflow.CreateNexusWorkflowClient("kitchen-sink", nexusOperation.Endpoint);

            async Task<RawValue> StartAndCompleteAsync()
            {
                var handle = await nexusClient.StartNexusOperationAsync<RawValue>(
                    nexusOperation.Operation,
                    nexusOperation.Input,
                    new NexusWorkflowOperationOptions { CancellationToken = canceller.Token });
                started = true;
                var result = await handle.GetResultAsync();
                if (nexusOperation.ExpectedOutput is { } expected && !NexusPayloadsMatch(expected, result.Payload))
                {
                    throw new ApplicationFailureException(
                        $"Nexus output mismatch: expected {System.Text.Encoding.UTF8.GetString(expected.Data.Span)}, " +
                        $"got {System.Text.Encoding.UTF8.GetString(result.Payload.Data.Span)}",
                        nonRetryable: true);
                }
                return result;
            }

            var operationTask = StartAndCompleteAsync();
            if (nexusOperation.AwaitableChoice?.WaitStarted is { })
            {
                await Workflow.WaitConditionAsync(() => started || operationTask.IsCompleted, cancellationToken);
                if (operationTask.IsCompleted)
                {
                    await operationTask;
                }
                else
                {
                    pendingActions.Add(operationTask);
                }
            }
            else
            {
                await HandleAwaitableChoiceAsync(
                    operationTask,
                    canceller,
                    nexusOperation.AwaitableChoice,
                    afterStartedFn: _ => Workflow.WaitConditionAsync(() => started, cancellationToken));
            }
        }
        else if (action.SendSignal is { } sendSignal)
        {
            if (sendSignal.Headers.Count > 0)
            {
                throw new ApplicationFailureException(
                    "External signal headers are not supported",
                    "UnsupportedOperation", nonRetryable: true);
            }
            var handle = Workflow.GetExternalWorkflowHandle(
                sendSignal.WorkflowId,
                string.IsNullOrEmpty(sendSignal.RunId) ? null : sendSignal.RunId);
            object[] args = sendSignal.Arg != null
                ? new object[] { new RawValue(sendSignal.Arg) }
                : Array.Empty<object>();
            var options = new ExternalWorkflowSignalOptions
            {
                CancellationToken = tokenSrc.Token,
            };
            var signalTask = handle.SignalAsync(sendSignal.SignalName, args, options);
            await HandleAwaitableChoiceAsync(
                ToBool(signalTask),
                tokenSrc,
                sendSignal.AwaitableChoice);
        }
        else if (action.CancelWorkflow is { } cancelWorkflow)
        {
            var handle = Workflow.GetExternalWorkflowHandle(
                cancelWorkflow.WorkflowId,
                string.IsNullOrEmpty(cancelWorkflow.RunId) ? null : cancelWorkflow.RunId);
            await handle.CancelAsync();
        }
        else
        {
            throw new ApplicationFailureException("Unrecognized action");
        }

        return null;
    }

    internal static bool NexusPayloadsMatch(Payload expected, Payload actual)
    {
        if (expected.Equals(actual))
        {
            return true;
        }
        if (expected.Metadata.TryGetValue("messageType", out var expectedType) &&
            actual.Metadata.TryGetValue("messageType", out var actualType) &&
            expectedType.Equals(actualType))
        {
            var descriptor = KitchenSinkReflection.Descriptor.MessageTypes
                .FirstOrDefault(m => m.FullName == expectedType.ToStringUtf8());
            if (descriptor != null)
            {
                var converter = new DefaultPayloadConverter();
                var expectedMsg = converter.ToValue(expected, descriptor.ClrType);
                var actualMsg = converter.ToValue(actual, descriptor.ClrType);
                return Equals(expectedMsg, actualMsg);
            }
        }
        if (!expected.Metadata.TryGetValue("encoding", out var expectedEncoding) ||
            !actual.Metadata.TryGetValue("encoding", out var actualEncoding) ||
            !expectedEncoding.ToStringUtf8().StartsWith("json/") ||
            !actualEncoding.ToStringUtf8().StartsWith("json/"))
        {
            return false;
        }
        return JsonNode.DeepEquals(
            JsonNode.Parse(expected.Data.Span), JsonNode.Parse(actual.Data.Span));
    }

    private async Task HandleAwaitableChoiceAsync<T>(
        Task<T> awaitableTask,
        CancellationTokenSource canceller,
        AwaitableChoice? choice,
        Func<Task<T>, Task>? afterStartedFn = null,
        Func<Task<T>, Task>? afterCompletedFn = null,
        bool awaitCompletionAfterCancel = false
    )
    {
        afterStartedFn ??= _ => Workflow.DelayAsync(1, canceller.Token);
        afterCompletedFn ??= t => t;
        choice ??= new AwaitableChoice { WaitFinish = new() };

        var didCancel = false;
        try
        {
            if (choice.Abandon != null)
            {
                // Do nothing
            }
            else if (choice.CancelBeforeStarted != null)
            {
                canceller.Cancel();
                didCancel = true;
                await awaitableTask;
            }
            else if (choice.CancelAfterStarted != null)
            {
                await afterStartedFn(awaitableTask);
                canceller.Cancel();
                didCancel = true;
                await (awaitCompletionAfterCancel ? afterCompletedFn(awaitableTask) : awaitableTask);
            }
            else if (choice.CancelAfterCompleted != null)
            {
                await afterCompletedFn(awaitableTask);
                canceller.Cancel();
                didCancel = true;
                await awaitableTask;
            }
            else
            {
                await afterCompletedFn(awaitableTask);
            }
        }
        catch (Exception e) when (TemporalException.IsCanceledException(e))
        {
            if (didCancel)
            {
                return;
            }
            throw;
        }
    }

    private Task LaunchActivity(ExecuteActivityAction eaa, CancellationTokenSource tokenSrc)
    {
        var (actType, args) = ActivityDispatch.NameAndArgs(eaa);

        if (eaa.IsLocal != null)
        {
            LocalActivityOptions opts = new()
            {
                ScheduleToCloseTimeout = eaa.ScheduleToCloseTimeout?.ToTimeSpan(),
                ScheduleToStartTimeout = eaa.ScheduleToStartTimeout?.ToTimeSpan(),
                StartToCloseTimeout = eaa.StartToCloseTimeout?.ToTimeSpan(),
                CancellationToken = tokenSrc.Token,
                RetryPolicy =
                    eaa.RetryPolicy != null ? ActivityDispatch.RetryPolicyFromProto(eaa.RetryPolicy) : null
            };
            return Workflow.ExecuteLocalActivityAsync(actType, args, opts);
        }
        else
        {
            ActivityOptions opts = new()
            {
                TaskQueue = eaa.TaskQueue == "" ? null : eaa.TaskQueue,
                ScheduleToCloseTimeout = eaa.ScheduleToCloseTimeout?.ToTimeSpan(),
                ScheduleToStartTimeout = eaa.ScheduleToStartTimeout?.ToTimeSpan(),
                StartToCloseTimeout = eaa.StartToCloseTimeout?.ToTimeSpan(),
                HeartbeatTimeout = eaa.HeartbeatTimeout?.ToTimeSpan(),
                CancellationToken = tokenSrc.Token,
                DisableEagerActivityExecution = eaa.Remote?.DoNotEagerlyExecute ?? false,
                Priority =
                    eaa.Priority != null ? PriorityFromProto(eaa) : null,
                RetryPolicy =
                    eaa.RetryPolicy != null ? ActivityDispatch.RetryPolicyFromProto(eaa.RetryPolicy) : null
            };
            return Workflow.ExecuteActivityAsync(actType, args, opts);
        }
    }

    private static async Task<bool> ToBool(Task task)
    {
        await task;
        return true;
    }

    private static Temporalio.Common.Priority PriorityFromProto(ExecuteActivityAction eaa)
    {
        return new()
        {
            PriorityKey = eaa.Priority.PriorityKey,
            FairnessKey = eaa.FairnessKey,
            FairnessWeight = eaa.FairnessWeight
        };
    }

    [Activity("noop")]
    public static void Noop()
    {
    }

    [Activity("delay")]
    public static async Task Delay(Google.Protobuf.WellKnownTypes.Duration delayFor)
    {
        await Task.Delay(delayFor.ToTimeSpan());
    }

    [Activity("payload")]
    public static byte[] Payload(byte[] inputData, int bytesToReturn)
    {
        var output = new byte[bytesToReturn];
        new Random().NextBytes(output);
        return output;
    }

    [Activity("retryable_error")]
    public static void RetryableError(ExecuteActivityAction.Types.RetryableErrorActivity config)
    {
        var info = ActivityExecutionContext.Current.Info;
        if (info.Attempt <= config.FailAttempts)
        {
            throw new ApplicationFailureException("retryable error");
        }
    }

    [Activity("timeout")]
    public static async Task Timeout(ExecuteActivityAction.Types.TimeoutActivity config)
    {
        var info = ActivityExecutionContext.Current.Info;
        var duration = config.SuccessDuration;
        // Failure case: run failure duration (exceeds activity timeout)
        if (info.Attempt <= config.FailAttempts)
        {
            duration = config.FailureDuration;
        }

        // Sleep for failure/success timeout duration.
        // In failure case, this will throw a TaskCancelledException.
        await Task.Delay(duration.ToTimeSpan(), ActivityExecutionContext.Current.CancellationToken);
    }

    [Activity("heartbeat")]
    public static async Task Heartbeat(ExecuteActivityAction.Types.HeartbeatTimeoutActivity config)
    {
        var info = ActivityExecutionContext.Current.Info;
        var shouldSendHeartbeats = info.Attempt > config.FailAttempts;
        if (!shouldSendHeartbeats)
        {
            // Failure case: run failure duration (exceeds heartbeat timeout)
            await Task.Delay(
                config.FailureDuration.ToTimeSpan(),
                ActivityExecutionContext.Current.CancellationToken);
            return;
        }

        var duration = config.SuccessDuration.ToTimeSpan();
        var interval = config.HeartbeatInterval?.ToTimeSpan() ?? TimeSpan.Zero;
        if (interval <= TimeSpan.Zero)
        {
            await Task.Delay(duration, ActivityExecutionContext.Current.CancellationToken);
            ActivityExecutionContext.Current.Heartbeat();
            return;
        }

        await RunWithHeartbeats(duration, interval);
    }

    private static async Task RunWithHeartbeats(TimeSpan duration, TimeSpan interval)
    {
        ActivityExecutionContext.Current.Heartbeat();
        var remaining = duration;
        while (remaining > TimeSpan.Zero)
        {
            var delay = interval < remaining ? interval : remaining;
            await Task.Delay(delay, ActivityExecutionContext.Current.CancellationToken);
            remaining -= delay;
            if (remaining > TimeSpan.Zero)
            {
                ActivityExecutionContext.Current.Heartbeat();
            }
        }
    }
}

public class ClientActivitiesImpl
{
    private readonly ITemporalClient _client;
    private readonly bool _errOnUnimplemented;

    public ClientActivitiesImpl(ITemporalClient client, bool errOnUnimplemented = false)
    {
        _client = client;
        _errOnUnimplemented = errOnUnimplemented;
    }

    [Activity("client")]
    public async Task Client(ExecuteActivityAction.Types.ClientActivity clientActivity)
    {
        var activityInfo = ActivityExecutionContext.Current.Info;
        var workflowId = activityInfo.WorkflowId;
        var taskQueue = activityInfo.TaskQueue;

        var executor = new ClientActionsExecutor(_client, workflowId, taskQueue, _errOnUnimplemented);
        await executor.ExecuteClientSequence(clientActivity.ClientSequence);
    }
}
