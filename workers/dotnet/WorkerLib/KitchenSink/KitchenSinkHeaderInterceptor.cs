using Temporalio.Api.Common.V1;
using Temporalio.Worker.Interceptors;
using Temporalio.Workflows;

namespace Temporalio.Omes.WorkerLib.KitchenSink;

public sealed class KitchenSinkHeaderInterceptor : IWorkerInterceptor
{
    private static readonly AsyncLocal<IDictionary<string, Payload>?> OutboundHeaders = new();

    public static IDisposable PushHeaders(IDictionary<string, Payload>? headers)
    {
        if (headers == null || headers.Count == 0)
        {
            return NoopDisposable.Instance;
        }
        var previous = OutboundHeaders.Value;
        OutboundHeaders.Value = new Dictionary<string, Payload>(headers);
        return new RestoreScope(previous);
    }

    public WorkflowInboundInterceptor InterceptWorkflow(WorkflowInboundInterceptor nextInterceptor) =>
        new WorkflowInbound(nextInterceptor);

    private sealed class WorkflowInbound : WorkflowInboundInterceptor
    {
        internal WorkflowInbound(WorkflowInboundInterceptor next)
            : base(next)
        {
        }

        public override void Init(WorkflowOutboundInterceptor outbound) =>
            base.Init(new WorkflowOutbound(outbound));
    }

    private sealed class WorkflowOutbound : WorkflowOutboundInterceptor
    {
        internal WorkflowOutbound(WorkflowOutboundInterceptor next)
            : base(next)
        {
        }

        public override ContinueAsNewException CreateContinueAsNewException(
            CreateContinueAsNewExceptionInput input) =>
            base.CreateContinueAsNewException(
                OutboundHeaders.Value is { } headers
                    ? input with { Headers = MergeHeaders(input.Headers, headers) }
                    : input);

        public override Task<TResult> ScheduleActivityAsync<TResult>(ScheduleActivityInput input) =>
            base.ScheduleActivityAsync<TResult>(
                OutboundHeaders.Value is { } headers
                    ? input with { Headers = MergeHeaders(input.Headers, headers) }
                    : input);

        public override Task<TResult> ScheduleLocalActivityAsync<TResult>(ScheduleLocalActivityInput input) =>
            base.ScheduleLocalActivityAsync<TResult>(
                OutboundHeaders.Value is { } headers
                    ? input with { Headers = MergeHeaders(input.Headers, headers) }
                    : input);

        public override Task SignalExternalWorkflowAsync(SignalExternalWorkflowInput input) =>
            base.SignalExternalWorkflowAsync(
                OutboundHeaders.Value is { } headers
                    ? input with { Headers = MergeHeaders(input.Headers, headers) }
                    : input);

        public override Task<ChildWorkflowHandle<TWorkflow, TResult>> StartChildWorkflowAsync<TWorkflow, TResult>(
            StartChildWorkflowInput input) =>
            base.StartChildWorkflowAsync<TWorkflow, TResult>(
                OutboundHeaders.Value is { } headers
                    ? input with { Headers = MergeHeaders(input.Headers, headers) }
                    : input);

        private static IDictionary<string, Payload> MergeHeaders(
            IDictionary<string, Payload>? existing,
            IDictionary<string, Payload> added)
        {
            var merged = existing == null
                ? new Dictionary<string, Payload>(added.Count)
                : new Dictionary<string, Payload>(existing);
            foreach (var kv in added)
            {
                merged[kv.Key] = kv.Value;
            }
            return merged;
        }
    }

    private sealed class RestoreScope : IDisposable
    {
        private readonly IDictionary<string, Payload>? previous;

        internal RestoreScope(IDictionary<string, Payload>? previous) => this.previous = previous;

        public void Dispose() => OutboundHeaders.Value = previous;
    }

    private sealed class NoopDisposable : IDisposable
    {
        internal static readonly NoopDisposable Instance = new();

        public void Dispose()
        {
        }
    }
}
