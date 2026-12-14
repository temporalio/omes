using Temporalio.Client;
using Temporalio.Exceptions;
using Temporal.Omes.KitchenSink;
using Temporalio.Api.Enums.V1;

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
            if (_errOnUnimplemented)
            {
                throw new ApplicationFailureException(
                    "DoStandaloneNexusOperation is not supported", "UnsupportedOperation", nonRetryable: true);
            }
            // Skip standalone nexus operations when not erroring on unimplemented
            Console.WriteLine("Skipping standalone nexus operation (not implemented)");
        }
        else if (action.DoStandaloneActivity != null)
        {
            await ExecuteStandaloneActivity(action.DoStandaloneActivity);
        }
        else if (action.DoStandaloneActivityOperatorCommands != null)
        {
            if (_errOnUnimplemented)
            {
                throw new ApplicationFailureException(
                    "DoStandaloneActivityOperatorCommands is not supported", "UnsupportedOperation", nonRetryable: true);
            }
            Console.WriteLine("Skipping standalone activity operator commands (not implemented)");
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
                taskQueue: act.TaskQueue)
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
