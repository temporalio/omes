using Google.Protobuf.WellKnownTypes;
using Temporal.Omes.KitchenSink;
using Temporalio.Converters;
using Temporalio.Exceptions;

namespace Temporalio.Omes.WorkerLib.KitchenSink;

// Maps an ExecuteActivityAction to its registered activity name and args.
// Shared by the workflow-scheduled path and the standalone-activity path.
public static class ActivityDispatch
{
    public static (string, IReadOnlyCollection<object>) NameAndArgs(ExecuteActivityAction act)
    {
        if (act.Generic is { } generic)
        {
            return (generic.Type, generic.Arguments.Select(p => (object)new RawValue(p)).ToArray());
        }
        if (act.Delay is { } delay)
        {
            return ("delay", new object[] { delay });
        }
        if (act.Payload is { } payload)
        {
            var inputData = new byte[payload.BytesToReceive];
            for (int i = 0; i < inputData.Length; i++)
            {
                inputData[i] = (byte)(i % 256);
            }
            return ("payload", new object[] { inputData, payload.BytesToReturn });
        }
        if (act.Client is { } client)
        {
            return ("client", new object[] { client });
        }
        if (act.RetryableError is { } retryableError)
        {
            return ("retryable_error", new object[] { retryableError });
        }
        if (act.Timeout is { } timeout)
        {
            return ("timeout", new object[] { timeout });
        }
        if (act.Heartbeat is { } heartbeat)
        {
            return ("heartbeat", new object[] { heartbeat });
        }
        if (act.Noop != null)
        {
            return ("noop", Array.Empty<object>());
        }
        throw new ApplicationFailureException(
            $"Activity variant {act.ActivityTypeCase} is not supported",
            "UnsupportedOperation", nonRetryable: true);
    }

    public static Temporalio.Common.RetryPolicy RetryPolicyFromProto(
        Temporalio.Api.Common.V1.RetryPolicy proto)
    {
        var policy = new Temporalio.Common.RetryPolicy
        {
            MaximumInterval = proto.MaximumInterval?.ToTimeSpan(),
            MaximumAttempts = proto.MaximumAttempts,
            NonRetryableErrorTypes = proto.NonRetryableErrorTypes.Count == 0
                ? null
                : proto.NonRetryableErrorTypes
        };
        if (proto.InitialInterval != null)
        {
            policy.InitialInterval = proto.InitialInterval.ToTimeSpan();
        }
        if (proto.BackoffCoefficient != 0)
        {
            policy.BackoffCoefficient = (float)proto.BackoffCoefficient;
        }
        return policy;
    }
}
