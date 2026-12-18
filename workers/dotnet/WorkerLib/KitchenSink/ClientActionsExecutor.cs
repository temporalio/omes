using Google.Protobuf;
using Google.Protobuf.WellKnownTypes;
using Temporalio.Activities;
using Temporalio.Api.Activity.V1;
using Temporalio.Api.Enums.V1;
using Temporalio.Api.WorkflowService.V1;
using Temporalio.Client;
using Temporalio.Exceptions;
using Temporal.Omes.KitchenSink;

namespace Temporalio.Omes.WorkerLib.KitchenSink;

public class ClientActionsExecutor
{
    private readonly ITemporalClient _client;
    private readonly string _workflowType = "kitchenSink";
    private readonly string _taskQueue;
    private object? _workflowInput = null;
    private string _runId = "";
    private readonly bool _errOnUnimplemented;

    public string? WorkflowId { get; set; }

    public ClientActionsExecutor(ITemporalClient client, string? workflowId, string taskQueue, bool errOnUnimplemented = false)
    {
        _client = client;
        WorkflowId = workflowId;
        _taskQueue = taskQueue;
        _errOnUnimplemented = errOnUnimplemented;
    }

    public async Task ExecuteClientSequence(ClientSequence clientSeq)
    {
        foreach (var actionSet in clientSeq.ActionSets)
        {
            await ExecuteClientActionSet(actionSet);
        }
    }

    private async Task ExecuteClientActionSet(ClientActionSet actionSet)
    {
        if (actionSet.Concurrent)
        {
            await Task.WhenAll(actionSet.Actions.Select(ExecuteClientAction));
        }
        else
        {
            foreach (var action in actionSet.Actions)
            {
                await ExecuteClientAction(action);
            }
        }

        if (actionSet.WaitAtEnd != null)
        {
            await Task.Delay(actionSet.WaitAtEnd.ToTimeSpan());
        }
    }

    private async Task ExecuteClientAction(ClientAction action)
    {
        if (action.DoSignal != null)
        {
            await ExecuteSignalAction(action.DoSignal);
        }
        else if (action.DoUpdate != null)
        {
            await ExecuteUpdateAction(action.DoUpdate);
        }
        else if (action.DoQuery != null)
        {
            await ExecuteQueryAction(action.DoQuery);
        }
        else if (action.DoDescribe != null)
        {
            var handle = _client.GetWorkflowHandle(WorkflowId!);
            await handle.DescribeAsync();
        }
        else if (action.NestedActions != null)
        {
            await ExecuteClientActionSet(action.NestedActions);
        }
        else if (action.DoStandaloneNexusOperation != null)
        {
            await ExecuteStandaloneNexusOperation(action.DoStandaloneNexusOperation);
        }
        else if (action.DoStandaloneActivity != null)
        {
            await ExecuteStandaloneActivity(action.DoStandaloneActivity);
        }
        else if (action.DoStandaloneActivityOperatorCommands != null)
        {
            await ExecuteStandaloneActivityOperatorCommands(action.DoStandaloneActivityOperatorCommands);
        }
        else
        {
            throw new ArgumentException("Client action must have a recognized variant");
        }
    }

    private async Task ExecuteSignalAction(DoSignal signal)
    {
        string signalName;
        object? signalArgs = null;

        if (signal.DoSignalActions != null)
        {
            signalName = "do_actions_signal";
            signalArgs = signal.DoSignalActions;
        }
        else if (signal.Custom != null)
        {
            signalName = signal.Custom.Name;
            signalArgs = signal.Custom.Args?.ToArray();
        }
        else
        {
            throw new ArgumentException("DoSignal must have a recognizable variant");
        }

        var args = NormalizeArgsToArray(signalArgs);
        if (signal.WithStart)
        {
            var options = new WorkflowOptions(id: WorkflowId!, taskQueue: _taskQueue);
            options.SignalWithStart(signalName, args);

            var handle = await _client.StartWorkflowAsync(
                _workflowType,
                NormalizeArgsToArray(_workflowInput),
                options);

            WorkflowId = handle.Id;
            _runId = handle.RunId ?? "";
        }
        else
        {
            var handle = _client.GetWorkflowHandle(WorkflowId!);
            await handle.SignalAsync(signalName, args);
        }
    }

    private async Task ExecuteUpdateAction(DoUpdate update)
    {
        string updateName;
        object? updateArgs;
        if (update.DoActions != null)
        {
            updateName = "do_actions_update";
            updateArgs = update.DoActions;
        }
        else if (update.Custom != null)
        {
            updateName = update.Custom.Name;
            updateArgs = update.Custom.Args.Count > 0 ? update.Custom.Args : null;
        }
        else
        {
            throw new ArgumentException("DoUpdate must have a recognizable variant");
        }

        var failed = false;
        try
        {
            var args = NormalizeArgsToArray(updateArgs);
            if (update.WithStart)
            {
                var startOperation = WithStartWorkflowOperation.Create(
                    _workflowType,
                    NormalizeArgsToArray(_workflowInput),
                    new(id: WorkflowId!, taskQueue: _taskQueue)
                    {
                        IdConflictPolicy = WorkflowIdConflictPolicy.UseExisting
                    });

                await _client.ExecuteUpdateWithStartWorkflowAsync(
                    updateName,
                    args,
                    string.IsNullOrEmpty(update.UpdateId) ?
                        new WorkflowUpdateWithStartOptions(startOperation) :
                        new WorkflowUpdateWithStartOptions(update.UpdateId, startOperation));

                var handle = await startOperation.GetHandleAsync();
                WorkflowId = handle.Id;
                _runId = handle.RunId ?? "";
            }
            else
            {
                var handle = _client.GetWorkflowHandle(WorkflowId!);
                await handle.ExecuteUpdateAsync(
                    updateName,
                    args,
                    string.IsNullOrEmpty(update.UpdateId) ?
                        new WorkflowUpdateOptions() :
                        new WorkflowUpdateOptions(update.UpdateId));
            }
        }
        catch (Exception)
        {
            if (!update.FailureExpected)
            {
                throw;
            }
            failed = true;
        }
        if (update.FailureExpected && !failed)
        {
            throw new InvalidOperationException("Update succeeded when a failure was expected");
        }
    }

    private async Task ExecuteStandaloneNexusOperation(DoStandaloneNexusOperation action)
    {
        var op = action.Operation
            ?? throw new ArgumentException("DoStandaloneNexusOperation.operation is required");
        if (op.AwaitableChoice is { } choice &&
            choice.ConditionCase != AwaitableChoice.ConditionOneofCase.None &&
            choice.ConditionCase != AwaitableChoice.ConditionOneofCase.WaitFinish)
        {
            throw new ApplicationFailureException(
                "Standalone Nexus operation only supports the wait_finish awaitable choice",
                "UnsupportedOperation",
                nonRetryable: true);
        }
        if (string.IsNullOrEmpty(op.Endpoint))
        {
            throw new ArgumentException("DoStandaloneNexusOperation.operation.endpoint is required");
        }

        var cancellationToken = ActivityExecutionContext.HasCurrent
            ? ActivityExecutionContext.Current.CancellationToken
            : CancellationToken.None;
        var ns = _client.Options.Namespace;
        var operationId = $"standalone-nexus-{WorkflowId}-{Guid.NewGuid():N}";
        var inputPayload = _client.Options.DataConverter.PayloadConverter.ToPayload(
            op.Input ?? new NexusOperationRequest());

        var startResp = await _client.Connection.WorkflowService.StartNexusOperationExecutionAsync(
            new StartNexusOperationExecutionRequest
            {
                Namespace = ns,
                Identity = _client.Connection.Options.Identity,
                RequestId = Guid.NewGuid().ToString(),
                OperationId = operationId,
                Endpoint = op.Endpoint,
                Service = "kitchen-sink",
                Operation = string.IsNullOrEmpty(op.Operation) ? "execute" : op.Operation,
                Input = inputPayload,
                ScheduleToCloseTimeout = Duration.FromTimeSpan(TimeSpan.FromSeconds(90)),
            },
            new RpcOptions { CancellationToken = cancellationToken });

        var pollReq = new PollNexusOperationExecutionRequest
        {
            Namespace = ns,
            OperationId = operationId,
            RunId = startResp.RunId,
            WaitStage = NexusOperationWaitStage.Closed,
        };
        while (true)
        {
            var pollResp = await _client.Connection.WorkflowService.PollNexusOperationExecutionAsync(
                pollReq,
                new RpcOptions
                {
                    Timeout = TimeSpan.FromSeconds(60),
                    CancellationToken = cancellationToken,
                });
            switch (pollResp.OutcomeCase)
            {
                case PollNexusOperationExecutionResponse.OutcomeOneofCase.Result:
                    if (op.ExpectedOutput is { } expected &&
                        !KitchenSinkWorkflow.NexusPayloadsMatch(expected, pollResp.Result))
                    {
                        throw new ApplicationFailureException(
                            $"Standalone Nexus output mismatch: expected {System.Text.Encoding.UTF8.GetString(expected.Data.Span)}, " +
                            $"got {System.Text.Encoding.UTF8.GetString(pollResp.Result.Data.Span)}",
                            nonRetryable: true);
                    }
                    return;
                case PollNexusOperationExecutionResponse.OutcomeOneofCase.Failure:
                    var cause = _client.Options.DataConverter.FailureConverter.ToException(
                        pollResp.Failure,
                        _client.Options.DataConverter.PayloadConverter);
                    throw new ApplicationFailureException(
                        $"Standalone Nexus operation failed: {cause.Message}",
                        cause);
                case PollNexusOperationExecutionResponse.OutcomeOneofCase.None:
                    continue;
            }
        }
    }

    private async Task ExecuteStandaloneActivity(DoStandaloneActivity sa)
    {
        var act = sa.Activity;
        if (act == null)
        {
            throw new ArgumentException("DoStandaloneActivity.activity is required");
        }
        var (actType, args) = ActivityDispatch.NameAndArgs(act);
        await _client.ExecuteActivityAsync(
            actType,
            args,
            new StartActivityOptions(
                id: $"standalone-{WorkflowId}-{Guid.NewGuid():N}",
                taskQueue: string.IsNullOrEmpty(act.TaskQueue) ? _taskQueue : act.TaskQueue)
            {
                ScheduleToCloseTimeout = act.ScheduleToCloseTimeout?.ToTimeSpan(),
                ScheduleToStartTimeout = act.ScheduleToStartTimeout?.ToTimeSpan(),
                StartToCloseTimeout = act.StartToCloseTimeout?.ToTimeSpan(),
                HeartbeatTimeout = act.HeartbeatTimeout?.ToTimeSpan(),
                RetryPolicy = act.RetryPolicy != null
                    ? ActivityDispatch.RetryPolicyFromProto(act.RetryPolicy)
                    : null,
            });
    }

    private async Task ExecuteStandaloneActivityOperatorCommands(DoStandaloneActivityOperatorCommands cmd)
    {
        const string operatorIdentity = "omes";
        const string operatorReason = "omes standalone activity operator command workload";

        var act = cmd.Activity
            ?? throw new ArgumentException("DoStandaloneActivityOperatorCommands.activity is required");
        if (cmd.CommandType == DoStandaloneActivityOperatorCommands.Types.CommandType.Unspecified)
        {
            throw new ArgumentException(
                $"Unsupported standalone activity operator command type {cmd.CommandType}");
        }

        var cancellationToken = ActivityExecutionContext.HasCurrent
            ? ActivityExecutionContext.Current.CancellationToken
            : CancellationToken.None;
        var (actType, args) = ActivityDispatch.NameAndArgs(act);
        var activityId = $"standalone-activity-operator-{Guid.NewGuid():N}";
        var handle = await _client.StartActivityAsync(
            actType,
            args,
            new StartActivityOptions(
                id: activityId,
                taskQueue: string.IsNullOrEmpty(act.TaskQueue) ? _taskQueue : act.TaskQueue)
            {
                ScheduleToCloseTimeout = act.ScheduleToCloseTimeout?.ToTimeSpan(),
                ScheduleToStartTimeout = act.ScheduleToStartTimeout?.ToTimeSpan(),
                StartToCloseTimeout = act.StartToCloseTimeout?.ToTimeSpan(),
                HeartbeatTimeout = act.HeartbeatTimeout?.ToTimeSpan(),
                RetryPolicy = act.RetryPolicy != null
                    ? ActivityDispatch.RetryPolicyFromProto(act.RetryPolicy)
                    : null,
            });
        var runId = handle.RunId
            ?? throw new ApplicationFailureException("Standalone activity start returned no run ID");
        var ns = _client.Options.Namespace;
        var resourceId = $"activity:{handle.Id}";

        static bool IsRunning(ActivityExecutionInfo info) =>
            info.Status == ActivityExecutionStatus.Running &&
            info.RunState == PendingActivityState.Started;

        var started = await WaitForActivityStateAsync(
            ns, handle.Id, runId, IsRunning, cancellationToken);

        switch (cmd.CommandType)
        {
            case DoStandaloneActivityOperatorCommands.Types.CommandType.Pause:
                await _client.Connection.WorkflowService.PauseActivityExecutionAsync(
                    new PauseActivityExecutionRequest
                    {
                        Namespace = ns,
                        ActivityId = handle.Id,
                        RunId = runId,
                        Identity = operatorIdentity,
                        Reason = operatorReason,
                        ResourceId = resourceId,
                        RequestId = Guid.NewGuid().ToString(),
                    },
                    new RpcOptions { CancellationToken = cancellationToken });
                await WaitForActivityStateAsync(
                    ns,
                    handle.Id,
                    runId,
                    info => info.Status == ActivityExecutionStatus.Paused &&
                            info.RunState == PendingActivityState.Paused,
                    cancellationToken);
                await _client.Connection.WorkflowService.UnpauseActivityExecutionAsync(
                    new UnpauseActivityExecutionRequest
                    {
                        Namespace = ns,
                        ActivityId = handle.Id,
                        RunId = runId,
                        Identity = operatorIdentity,
                        Reason = operatorReason,
                        ResourceId = resourceId,
                        RequestId = Guid.NewGuid().ToString(),
                    },
                    new RpcOptions { CancellationToken = cancellationToken });
                await WaitForActivityStateAsync(
                    ns, handle.Id, runId, IsRunning, cancellationToken);
                break;

            case DoStandaloneActivityOperatorCommands.Types.CommandType.Reset:
                var previous = started.LastStartedTime
                    ?? throw new ApplicationFailureException(
                        "Reset standalone activity: started activity is missing last started time");
                await _client.Connection.WorkflowService.ResetActivityExecutionAsync(
                    new ResetActivityExecutionRequest
                    {
                        Namespace = ns,
                        ActivityId = handle.Id,
                        RunId = runId,
                        Identity = operatorIdentity,
                        ResourceId = resourceId,
                        RequestId = Guid.NewGuid().ToString(),
                        ResetHeartbeat = true,
                    },
                    new RpcOptions { CancellationToken = cancellationToken });
                await WaitForActivityStateAsync(
                    ns,
                    handle.Id,
                    runId,
                    info => IsRunning(info) &&
                            info.Attempt == 1 &&
                            info.LastStartedTime != null &&
                            info.LastStartedTime.CompareTo(previous) > 0,
                    cancellationToken);
                break;

            case DoStandaloneActivityOperatorCommands.Types.CommandType.Update:
                var updatedHeartbeat = Duration.FromTimeSpan(TimeSpan.FromSeconds(4));
                var updateResp = await _client.Connection.WorkflowService.UpdateActivityExecutionOptionsAsync(
                    new UpdateActivityExecutionOptionsRequest
                    {
                        Namespace = ns,
                        ActivityId = handle.Id,
                        RunId = runId,
                        Identity = operatorIdentity,
                        ResourceId = resourceId,
                        RequestId = Guid.NewGuid().ToString(),
                        ActivityOptions = new ActivityOptions
                        {
                            HeartbeatTimeout = updatedHeartbeat,
                        },
                        UpdateMask = new FieldMask
                        {
                            Paths = { "heartbeat_timeout" },
                        },
                    },
                    new RpcOptions { CancellationToken = cancellationToken });
                var actual = updateResp.ActivityOptions?.HeartbeatTimeout;
                if (actual == null || !actual.Equals(updatedHeartbeat))
                {
                    throw new ApplicationFailureException(
                        $"Update standalone activity options returned heartbeat timeout {actual}, want 4s");
                }
                break;

            default:
                throw new ArgumentException(
                    $"Unsupported standalone activity operator command type {cmd.CommandType}");
        }

        await handle.GetResultAsync(new RpcOptions { CancellationToken = cancellationToken });
    }

    private async Task<ActivityExecutionInfo> WaitForActivityStateAsync(
        string ns,
        string activityId,
        string runId,
        Func<ActivityExecutionInfo, bool> matches,
        CancellationToken cancellationToken)
    {
        var deadline = DateTime.UtcNow + TimeSpan.FromSeconds(60);
        var token = ByteString.Empty;
        ActivityExecutionInfo? lastObserved = null;
        while (true)
        {
            var remaining = deadline - DateTime.UtcNow;
            if (remaining <= TimeSpan.Zero)
            {
                throw new ApplicationFailureException(
                    $"Timed out waiting for standalone activity {activityId}/{runId}, last observed {lastObserved}");
            }
            var resp = await _client.Connection.WorkflowService.DescribeActivityExecutionAsync(
                new DescribeActivityExecutionRequest
                {
                    Namespace = ns,
                    ActivityId = activityId,
                    RunId = runId,
                    LongPollToken = token,
                },
                new RpcOptions
                {
                    Timeout = remaining,
                    CancellationToken = cancellationToken,
                });
            var info = resp.Info
                ?? throw new ApplicationFailureException(
                    $"DescribeActivityExecution returned no activity info for {activityId}/{runId}");
            if (matches(info))
            {
                return info;
            }
            token = resp.LongPollToken;
            if (token.IsEmpty)
            {
                throw new ApplicationFailureException(
                    $"Standalone activity {activityId}/{runId} reached terminal state before expected state: {info}");
            }
            lastObserved = info;
        }
    }

    private async Task ExecuteQueryAction(DoQuery query)
    {
        var failed = false;
        try
        {
            if (query.ReportState != null)
            {
                var handle = _client.GetWorkflowHandle(WorkflowId!);
                await handle.QueryAsync<WorkflowState>("report_state", new object[] { query.ReportState });
            }
            else if (query.Custom != null)
            {
                var handle = _client.GetWorkflowHandle(WorkflowId!);
                var queryArgs = query.Custom.Args.Count > 0 ? query.Custom.Args.ToArray() : null;
                await handle.QueryAsync<object>(query.Custom.Name, queryArgs ?? Array.Empty<object>());
            }
            else
            {
                throw new ArgumentException("DoQuery must have a recognizable variant");
            }
        }
        catch (Exception)
        {
            if (!query.FailureExpected)
            {
                throw;
            }
            failed = true;
        }
        if (query.FailureExpected && !failed)
        {
            throw new InvalidOperationException("Query succeeded when a failure was expected");
        }
    }

    private static object[] NormalizeArgsToArray(object? args)
    {
        return args switch
        {
            null => Array.Empty<object>(),
            object[] array => array,
            _ => new[] { args }
        };
    }
}
