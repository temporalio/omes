using Temporalio.Client;
using Temporalio.Omes.WorkerLib.KitchenSink;
using Temporalio.Omes.Projects.Harness;
using Temporalio.Worker;
using Temporalio.Worker.Interceptors;

namespace Temporalio.Omes.Apps.Worker;

public static class WorkerApp
{
    public static Temporalio.Omes.Projects.Harness.App Create() =>
        new(
            Worker: CreateWorker,
            ClientFactory: ClientHelpers.DefaultClientFactory);

    private static TemporalWorker CreateWorker(ITemporalClient client, WorkerContext context)
    {
        var workerOptions = context.WorkerOptions;
        workerOptions.Interceptors = (workerOptions.Interceptors ?? Array.Empty<IWorkerInterceptor>())
            .Append(new KitchenSinkHeaderInterceptor())
            .ToArray();
        workerOptions.AddWorkflow<KitchenSinkWorkflow>();
        workerOptions.AddNexusService(new KitchenSinkNexusService());
        workerOptions.AddActivity(KitchenSinkWorkflow.Noop);
        workerOptions.AddActivity(KitchenSinkWorkflow.Delay);
        workerOptions.AddActivity(KitchenSinkWorkflow.Payload);
        workerOptions.AddActivity(KitchenSinkWorkflow.RetryableError);
        workerOptions.AddActivity(KitchenSinkWorkflow.Timeout);
        workerOptions.AddActivity(KitchenSinkWorkflow.Heartbeat);

        var clientActivities = new ClientActivitiesImpl(client, context.ErrOnUnimplemented);
        workerOptions.AddActivity(clientActivities.Client);
        return new TemporalWorker(client, workerOptions);
    }
}
