using NexusRpc;
using NexusRpc.Handlers;
using Temporal.Omes.KitchenSink;
using Temporalio.Client;
using Temporalio.Converters;
using Temporalio.Nexus;

namespace Temporalio.Omes.WorkerLib.KitchenSink;

[NexusService("kitchen-sink")]
public interface IKitchenSinkNexusService
{
    [NexusOperation("execute")]
    RawValue Execute(NexusOperationRequest input);
}

[NexusServiceHandler(typeof(IKitchenSinkNexusService))]
public class KitchenSinkNexusService
{
    [TemporalOperation]
    public async Task<TemporalOperationResult<RawValue>> ExecuteAsync(
#if !TEMPORAL_NEXUS_NO_START_CONTEXT
        TemporalOperationStartContext context,
#endif
        ITemporalNexusClient client,
        NexusOperationRequest input)
    {
#if TEMPORAL_NEXUS_NO_START_CONTEXT
        var requestId = NexusOperationExecutionContext.Current.Info.RequestId
            ?? throw new InvalidOperationException("Missing Nexus start operation request ID");
#else
        var requestId = context.RequestId;
#endif
        if (input.HasEcho)
        {
            return TemporalOperationResult<RawValue>.SyncResult(
                new RawValue(new DefaultPayloadConverter().ToPayload(input.Echo)));
        }

        if (input.WorkflowAction is { } action)
        {
            var start = action.StartOptions ?? new NexusWorkflowStartOptions();
            var workflowId = string.IsNullOrEmpty(action.WorkflowId) ? requestId : action.WorkflowId;
            var taskQueue = string.IsNullOrEmpty(start.TaskQueue)
                ? NexusOperationExecutionContext.Current.Info.TaskQueue : start.TaskQueue;
            var startOptions = new WorkflowOptions(id: workflowId, taskQueue: taskQueue)
            {
                IdConflictPolicy = start.WorkflowIdConflictPolicy,
            };
            if (action.Start != null)
            {
                return await client.StartWorkflowAsync<RawValue>(
                    "kitchenSink", new object[] { start.WorkflowInput ?? new WorkflowInput() }, startOptions);
            }

            if (action.Signal is { } signal)
            {
                string signalName;
                object[] signalArgs;
                if (signal.DoSignalActions is { } signalActions)
                {
                    signalName = "do_actions_signal";
                    signalArgs = new object[] { signalActions };
                }
                else if (signal.Custom is { } custom)
                {
                    signalName = custom.Name;
                    signalArgs = custom.Args.Select(p => (object)new RawValue(p)).ToArray();
                }
                else
                {
                    throw new HandlerException(HandlerErrorType.BadRequest, "Nexus signal requires a variant");
                }

                if (signal.WithStart)
                {
                    startOptions.SignalWithStart(signalName, signalArgs);
                    await client.TemporalClient.StartWorkflowAsync(
                        "kitchenSink", new object[] { start.WorkflowInput ?? new WorkflowInput() }, startOptions);
                }
                else
                {
                    await client.TemporalClient.GetWorkflowHandle(workflowId, action.RunId)
                        .SignalAsync(signalName, signalArgs);
                }
                return TemporalOperationResult<RawValue>.SyncResult(JsonResult(workflowId));
            }

            if (action.Query is { } query)
            {
                string queryName;
                object[] queryArgs;
                if (query.ReportState is { } reportState)
                {
                    queryName = "report_state";
                    queryArgs = new object[] { reportState };
                }
                else if (query.Custom is { } custom)
                {
                    queryName = custom.Name;
                    queryArgs = custom.Args.Select(p => (object)new RawValue(p)).ToArray();
                }
                else
                {
                    throw new HandlerException(HandlerErrorType.BadRequest, "Nexus query requires a variant");
                }
                var result = await client.TemporalClient.GetWorkflowHandle(workflowId, action.RunId)
                    .QueryAsync<RawValue>(queryName, queryArgs);
                return TemporalOperationResult<RawValue>.SyncResult(result);
            }

            if (action.Update is { } update)
            {
                string updateName;
                object[] updateArgs;
                if (update.DoActions is { } doActions)
                {
                    updateName = "do_actions_update";
                    updateArgs = new object[] { doActions };
                }
                else if (update.Custom is { } custom)
                {
                    updateName = custom.Name;
                    updateArgs = custom.Args.Select(p => (object)new RawValue(p)).ToArray();
                }
                else
                {
                    throw new HandlerException(HandlerErrorType.BadRequest, "Nexus update requires a variant");
                }
                if (update.WithStart)
                {
                    var withStartOptions = new WorkflowOptions(id: workflowId, taskQueue: taskQueue)
                    {
                        IdConflictPolicy = start.WorkflowIdConflictPolicy == Temporalio.Api.Enums.V1.WorkflowIdConflictPolicy.Unspecified
                            ? Temporalio.Api.Enums.V1.WorkflowIdConflictPolicy.UseExisting
                            : start.WorkflowIdConflictPolicy,
                    };
                    var startOperation = WithStartWorkflowOperation.Create(
                        "kitchenSink",
                        new object[] { start.WorkflowInput ?? new WorkflowInput() },
                        withStartOptions);
                    var updateId = string.IsNullOrEmpty(update.UpdateId)
                        ? requestId
                        : update.UpdateId;
                    var withStartUpdateOptions = new WorkflowUpdateWithStartOptions(updateId, startOperation);
                    var result = await client.TemporalClient.ExecuteUpdateWithStartWorkflowAsync<RawValue>(
                        updateName, updateArgs, withStartUpdateOptions);
                    return TemporalOperationResult<RawValue>.SyncResult(result);
                }
                var updateOptions = string.IsNullOrEmpty(update.UpdateId)
                    ? new WorkflowUpdateStartOptions(WorkflowUpdateStage.Accepted)
                    : new WorkflowUpdateStartOptions(update.UpdateId, WorkflowUpdateStage.Accepted);
                return await client.StartWorkflowUpdateAsync<RawValue>(
                    workflowId, updateName, updateArgs, updateOptions, action.RunId);
            }
        }

        if (input.StartActivity is { } activity)
        {
            var (activityType, args) = ActivityDispatch.NameAndArgs(activity);
            return await client.StartActivityAsync<RawValue>(
                activityType,
                args,
                new StartActivityOptions(
                    id: $"nexus-activity-{requestId}",
                    taskQueue: string.IsNullOrEmpty(activity.TaskQueue)
                        ? NexusOperationExecutionContext.Current.Info.TaskQueue : activity.TaskQueue)
                {
                    StartToCloseTimeout = activity.StartToCloseTimeout?.ToTimeSpan() ?? TimeSpan.FromSeconds(30),
                    ScheduleToCloseTimeout = activity.ScheduleToCloseTimeout?.ToTimeSpan(),
                    RetryPolicy = activity.RetryPolicy == null
                        ? null : ActivityDispatch.RetryPolicyFromProto(activity.RetryPolicy),
                });
        }

        throw new HandlerException(HandlerErrorType.BadRequest, "Unsupported Kitchen Sink Nexus request");
    }

    private static RawValue JsonResult(string value) =>
        new(new DefaultPayloadConverter().ToPayload(value));
}
