package trafficprofile

import (
	"github.com/temporalio/omes/workers/go/harness"
	"go.temporal.io/sdk/activity"
	sdkclient "go.temporal.io/sdk/client"
	sdkworker "go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

var App = harness.App{
	Worker:        buildWorker,
	ClientFactory: harness.DefaultClientFactory,
	Project:       &harness.ProjectHandlers{Init: projectDriver.init, Execute: projectDriver.execute},
}

func buildWorker(client sdkclient.Client, wc harness.WorkerContext) sdkworker.Worker {
	w := sdkworker.New(client, wc.TaskQueue, wc.WorkerOptions)
	for _, r := range registrations {
		w.RegisterWorkflowWithOptions(r.fn, workflow.RegisterOptions{Name: r.name})
	}
	w.RegisterActivityWithOptions(trafficActivity, activity.RegisterOptions{Name: activityName})
	return w
}
