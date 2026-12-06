package scenarios

import (
	"context"
	"fmt"
	"time"

	"github.com/temporalio/omes/scenarios/collectionpb"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/client"
	"google.golang.org/protobuf/types/known/durationpb"
)

type activityCollectionIterationError struct {
	error
	succeeded int64
	failed    int64
}

func (e *activityCollectionIterationError) Unwrap() error {
	return e.error
}

func executeActivityCollection(
	ctx context.Context,
	service collectionpb.ActivityCollectionServiceClient,
	namespace string,
	activityType string,
	input *commonpb.Payloads,
	options client.StartActivityOptions,
	batchSize int,
) (int64, int64, error) {
	items := make([]*collectionpb.ActivityCollectionItem, batchSize)
	for i := range items {
		items[i] = &collectionpb.ActivityCollectionItem{
			ActivityId: fmt.Sprintf("%s-%d", options.ID, i+1),
			Input:      input,
		}
	}
	startCtx, cancelStart := context.WithTimeout(ctx, standaloneActivityRPCTimeout)
	started, err := service.StartActivityCollection(startCtx, &collectionpb.StartActivityCollectionRequest{
		Namespace:              namespace,
		CollectionId:           options.ID,
		RequestId:              options.ID,
		ActivityType:           activityType,
		TaskQueue:              options.TaskQueue,
		ScheduleToCloseTimeout: durationpb.New(options.ScheduleToCloseTimeout),
		StartToCloseTimeout:    durationpb.New(options.StartToCloseTimeout),
		RetryPolicy:            &commonpb.RetryPolicy{MaximumAttempts: options.RetryPolicy.MaximumAttempts},
		Items:                  items,
	})
	cancelStart()
	if err != nil {
		return 0, 0, fmt.Errorf("start activity collection %q: %w", options.ID, err)
	}
	if started.GetRunId() == "" {
		return 0, 0, fmt.Errorf("activity collection %q is missing a run ID", options.ID)
	}
	pollCtx, cancelPoll := context.WithTimeout(ctx, options.ScheduleToCloseTimeout+standaloneActivityRPCTimeout)
	defer cancelPoll()
	request := &collectionpb.PollActivityCollectionRequest{
		Namespace:    namespace,
		CollectionId: options.ID,
		RunId:        started.GetRunId(),
	}
	for {
		response, err := service.PollActivityCollection(pollCtx, request)
		if err != nil {
			return 0, 0, fmt.Errorf("poll activity collection %q (run %q): %w", options.ID, request.GetRunId(), err)
		}
		if response.GetClosed() {
			successful, failed, err := countCollectionOutcomes(items, response.GetOutcomes())
			if err != nil {
				return successful, failed, fmt.Errorf("activity collection %q: %w", options.ID, err)
			}
			return successful, failed, nil
		}
		// History can return an empty response immediately inside its deadline
		// buffer. Pace repolls so a slow batch cannot turn that into a hot loop.
		select {
		case <-pollCtx.Done():
			return 0, 0, fmt.Errorf("poll activity collection %q (run %q): %w", options.ID, request.GetRunId(), pollCtx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func countCollectionOutcomes(items []*collectionpb.ActivityCollectionItem, outcomes []*collectionpb.ActivityCollectionOutcome) (int64, int64, error) {
	pending := make(map[string]struct{}, len(items))
	for _, item := range items {
		pending[item.GetActivityId()] = struct{}{}
	}

	var successful, failed int64
	var firstFailure error
	for _, outcome := range outcomes {
		id := outcome.GetActivityId()
		if _, ok := pending[id]; !ok {
			return successful, failed, fmt.Errorf("unexpected or duplicate outcome for item %q", id)
		}
		delete(pending, id)
		switch outcome.GetOutcome().(type) {
		case *collectionpb.ActivityCollectionOutcome_Result:
			successful++
		case *collectionpb.ActivityCollectionOutcome_Failure:
			failed++
			if firstFailure == nil {
				firstFailure = fmt.Errorf("item %q failed: %s", id, outcome.GetFailure().GetMessage())
			}
		default:
			return successful, failed, fmt.Errorf("item %q is missing a terminal outcome", id)
		}
	}
	if len(pending) != 0 {
		return successful, failed, fmt.Errorf("missing outcomes for %d items", len(pending))
	}
	return successful, failed, firstFailure
}
