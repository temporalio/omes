package kitchensink

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"time"

	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/temporalio/omes/loadgen/kitchensink"
	"go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/temporalnexus"
	"go.temporal.io/sdk/workflow"
)

const KitchenSinkServiceName = "kitchen-sink"

type ClientActivities struct {
	Client client.Client
}

func (ca *ClientActivities) ExecuteClientActivity(ctx context.Context, clientActivity *kitchensink.ExecuteActivityAction_ClientActivity) error {
	info := activity.GetInfo(ctx)
	executor := &kitchensink.ClientActionsExecutor{
		Client:    ca.Client,
		Namespace: info.WorkflowNamespace,
		WorkflowOptions: client.StartWorkflowOptions{
			ID:        info.WorkflowExecution.ID,
			TaskQueue: info.TaskQueue,
			// These client actions target the workflow running this activity. The activity can
			// still be running after that workflow closes (completion, a lost run after an MCN
			// handover), and a with-start under the default ALLOW_DUPLICATE would then start a new,
			// empty run that never completes and holds the ID. REJECT_DUPLICATE leaves the running
			// case unchanged (USE_EXISTING attaches) and fails the call once the workflow closed.
			WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
		},
		WorkflowType:  "kitchenSink",
		WorkflowInput: &kitchensink.WorkflowInput{},
	}
	return executor.ExecuteClientSequence(ctx, clientActivity.ClientSequence)
}

type KSWorkflowState struct {
	workflowState  *kitchensink.WorkflowState
	pendingActions []workflow.Future
}

func KitchenSinkWorkflow(ctx workflow.Context, params *kitchensink.WorkflowInput) (converter.RawValue, error) {
	workflow.GetLogger(ctx).Debug("Started kitchen sink workflow")

	state := KSWorkflowState{
		workflowState: &kitchensink.WorkflowState{},
	}
	result, err := state.run(ctx, params)
	cancelErr := ctx.Err()
	if cancelErr == nil {
		return result, err
	}

	if onCancel := params.GetOnCancel(); onCancel != nil {
		cleanupCtx, cancel := workflow.NewDisconnectedContext(ctx)
		defer cancel()
		payload, cleanupErr := state.handleActionSet(cleanupCtx, onCancel.GetCleanupActions())
		if onCancel.GetSwallowCancel() {
			if cleanupErr != nil {
				return converter.RawValue{}, cleanupErr
			}
			if payload == nil {
				payload = kitchensink.ConvertToPayload(nil)
			}
			return converter.NewRawValue(payload), nil
		}
	}
	return converter.RawValue{}, cancelErr
}

func (state *KSWorkflowState) run(ctx workflow.Context, params *kitchensink.WorkflowInput) (converter.RawValue, error) {
	if params != nil {
		// If ExpectedSignalCount is provided but no explicit IDs, generate them
		if len(params.ExpectedSignalIds) == 0 && params.ExpectedSignalCount > 0 {
			params.ExpectedSignalIds = make([]int32, params.ExpectedSignalCount)
			for i := int32(0); i < params.ExpectedSignalCount; i++ {
				params.ExpectedSignalIds[i] = i + 1
			}
		}
	}

	// Setup query handler.
	queryErr := workflow.SetQueryHandler(ctx, "report_state",
		func(input any) (*kitchensink.WorkflowState, error) {
			return state.workflowState, nil
		})
	if queryErr != nil {
		return converter.RawValue{}, queryErr
	}

	// Setup update handler.
	updateErr := workflow.SetUpdateHandlerWithOptions(ctx, "do_actions_update",
		func(ctx workflow.Context, actions *kitchensink.DoActionsUpdate) (rval any, err error) {
			payload, err := state.handleActionSet(ctx, actions.GetDoActions())
			if payload != nil {
				return converter.NewRawValue(payload), err
			}
			return state.workflowState, err
		}, workflow.UpdateHandlerOptions{
			Validator: func(ctx workflow.Context, actions *kitchensink.DoActionsUpdate) error {
				if actions.GetRejectMe() != nil {
					return errors.New("rejected")
				}
				return nil
			},
		})
	if updateErr != nil {
		return converter.RawValue{}, updateErr
	}

	// Setup signal handler.
	signalActionsChan := workflow.GetSignalChannel(ctx, "do_actions_signal")
	retOrErrChan := workflow.NewChannel(ctx)
	activeSignalHandlers := 0
	workflow.Go(ctx, func(ctx workflow.Context) {
		for {
			var sigActions kitchensink.DoSignal_DoSignalActions
			signalActionsChan.Receive(ctx, &sigActions)
			actionSet := sigActions.GetDoActionsInMain()
			if actionSet == nil {
				actionSet = sigActions.GetDoActions()
			}

			// Handle signal deduplication if signal ID is provided
			if receivedID := sigActions.GetSignalId(); receivedID != 0 {
				if isSignalAlreadyReceived(params, receivedID) {
					workflow.GetLogger(ctx).Debug("Signal already received, skipping", "signalID", receivedID)
					continue
				}
				handleSignalDeduplication(params, receivedID)
			}

			activeSignalHandlers++
			workflow.Go(ctx, func(ctx workflow.Context) {
				defer func() { activeSignalHandlers-- }()
				ret, err := state.handleActionSet(ctx, actionSet)
				if ret != nil || err != nil {
					retOrErrChan.Send(ctx, ReturnOrErr{ret, err})
				}
			})
		}
	})

	// Handle initial set.
	var initialRetOrErr *ReturnOrErr
	if params != nil && params.InitialActions != nil {
		for _, actionSet := range params.InitialActions {
			if ret, err := state.handleActionSet(ctx, actionSet); ret != nil || err != nil {
				workflow.GetLogger(ctx).Debug("Got return/error from initial actions", "ret", ret, "err", err, "actionSet", actionSet)
				// If there's an error, return immediately without waiting for signals
				if err != nil {
					return converter.RawValue{}, err
				}
				// Otherwise, store the return value to use later
				initialRetOrErr = &ReturnOrErr{ret, err}
			}
		}
	}

	var retOrErr ReturnOrErr
	// If we got a return value from initial actions, use it
	if initialRetOrErr != nil {
		retOrErr = *initialRetOrErr
	} else {
		// Otherwise wait for return/error from signals or a workflow cancellation.
		selector := workflow.NewSelector(ctx)
		selector.AddReceive(retOrErrChan, func(c workflow.ReceiveChannel, _ bool) {
			c.Receive(ctx, &retOrErr)
			workflow.GetLogger(ctx).Info("Received return/error from signal", "return", retOrErr.retme, "error", retOrErr.err)
		})
		selector.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {})
		selector.Select(ctx)
		if err := ctx.Err(); err != nil {
			return converter.RawValue{}, err
		}
	}

	// If there's an error, return immediately without waiting for signals
	if retOrErr.err != nil {
		var continueAsNew *workflow.ContinueAsNewError
		if errors.As(retOrErr.err, &continueAsNew) {
			if err := workflow.Await(ctx, func() bool {
				return activeSignalHandlers == 0 && workflow.AllHandlersFinished(ctx)
			}); err != nil {
				return converter.RawValue{}, err
			}
		}
		return converter.RawValue{}, retOrErr.err
	}

	// Only wait for signals if we're expecting any
	if params != nil && len(params.ExpectedSignalIds) > 0 {
		// Calculate timeout - use WorkflowExecutionTimeout if set, otherwise a reasonable default
		timeout := workflow.GetInfo(ctx).WorkflowExecutionTimeout - (10 * time.Second)
		if timeout <= 0 {
			// If no WorkflowExecutionTimeout or it's too short, use a default
			timeout = 1 * time.Minute
		}

		// Wait for all signals to arrive or an error indicating early termination
		var missingSignals []int32
		ok, err := workflow.AwaitWithTimeout(
			ctx,
			timeout,
			func() bool {
				missingSignals = validateAllSignalsReceived(params)
				if len(missingSignals) > 0 {
					return false
				}
				return true
			})
		if err != nil || !ok {
			if !ok {
				err = fmt.Errorf("timeout waiting for all signals before deadline, missing signals: %v, err: %w", missingSignals, err)
			}
			return converter.RawValue{}, fmt.Errorf("failed waiting for signals, missing signals: %v, err: %w", missingSignals, err)
		}
	}

	if err := workflow.Await(ctx, func() bool {
		return activeSignalHandlers == 0 && workflow.AllHandlersFinished(ctx)
	}); err != nil {
		return converter.RawValue{}, err
	}
	return converter.NewRawValue(retOrErr.retme), nil
}

func (ws *KSWorkflowState) handleActionSet(
	ctx workflow.Context,
	set *kitchensink.ActionSet,
) (returnValue *common.Payload, err error) {
	// If these are non-concurrent, just execute and return if requested
	if !set.GetConcurrent() {
		for _, action := range set.GetActions() {
			if err = ctx.Err(); err != nil {
				return
			}
			if returnValue, err = ws.handleAction(ctx, action); returnValue != nil || err != nil {
				return
			}
		}
		return
	}
	// With a concurrent set, we'll use a coroutine for each, only updating the
	// return values if we should return, then awaiting on that or completion
	var actionsCompleted int
	for _, action := range set.Actions {
		workflow.Go(ctx, func(ctx workflow.Context) {
			if maybeReturnValue, maybeErr := ws.handleAction(ctx, action); maybeReturnValue != nil || maybeErr != nil {
				returnValue, err = maybeReturnValue, maybeErr
			}
			actionsCompleted++
		})
	}
	awaitErr := workflow.Await(ctx, func() bool {
		return (returnValue != nil || err != nil) || actionsCompleted == len(set.Actions)
	})
	if awaitErr != nil {
		return nil, fmt.Errorf("failed waiting on actions: %w", awaitErr)
	}
	return
}

// validateAllSignalsReceived checks if all expected signals have been received
// and returns the list of missing signal IDs if any are missing.
func validateAllSignalsReceived(params *kitchensink.WorkflowInput) []int32 {
	if params != nil && len(params.ExpectedSignalIds) > 0 {
		return params.ExpectedSignalIds
	}
	return nil
}

// isSignalAlreadyReceived checks if a signal has already been received (for deduplication).
func isSignalAlreadyReceived(params *kitchensink.WorkflowInput, signalID int32) bool {
	if params == nil {
		return true
	}
	// If the signal ID is not in the expected list, it means we already processed it
	return !slices.Contains(params.ExpectedSignalIds, signalID)
}

// handleSignalDeduplication removes a received signal ID from the expected list.
func handleSignalDeduplication(params *kitchensink.WorkflowInput, signalID int32) {
	if params == nil {
		return
	}
	// Remove the signal ID from the expected slice
	for i, id := range params.ExpectedSignalIds {
		if id == signalID {
			// Remove by swapping with last element and truncating
			params.ExpectedSignalIds[i] = params.ExpectedSignalIds[len(params.ExpectedSignalIds)-1]
			params.ExpectedSignalIds = params.ExpectedSignalIds[:len(params.ExpectedSignalIds)-1]
			return
		}
	}
}

func (ws *KSWorkflowState) handleAction(
	ctx workflow.Context,
	action *kitchensink.Action,
) (*common.Payload, error) {
	if rr := action.GetReturnResult(); rr != nil {
		return rr.ReturnThis, nil
	} else if re := action.GetReturnError(); re != nil {
		return nil, temporal.NewApplicationError(re.Failure.Message, "")
	} else if can := action.GetContinueAsNew(); can != nil {
		if len(can.Arguments) != 1 {
			return nil, fmt.Errorf("continue-as-new requires exactly one input, got %d", len(can.Arguments))
		}
		if len(can.Headers) > 0 || can.GetVersioningIntent() != kitchensink.VersioningIntent_UNSPECIFIED {
			return nil, fmt.Errorf("continue-as-new headers and versioning intent are not supported")
		}
		if len(can.Memo) > 0 {
			memo := make(map[string]any, len(can.Memo))
			for k, v := range can.Memo {
				memo[k] = converter.NewRawValue(v)
			}
			if err := workflow.UpsertMemo(ctx, memo); err != nil {
				return nil, err
			}
		}
		if len(can.SearchAttributes) > 0 {
			attrs := make(map[string]any, len(can.SearchAttributes))
			for k, v := range can.SearchAttributes {
				attrs[k] = converter.NewRawValue(v)
			}
			if err := workflow.UpsertSearchAttributes(ctx, attrs); err != nil {
				return nil, err
			}
		}
		if can.TaskQueue != "" {
			ctx = workflow.WithWorkflowTaskQueue(ctx, can.TaskQueue)
		}
		if can.WorkflowRunTimeout != nil {
			ctx = workflow.WithWorkflowRunTimeout(ctx, can.WorkflowRunTimeout.AsDuration())
		}
		if can.WorkflowTaskTimeout != nil {
			ctx = workflow.WithWorkflowTaskTimeout(ctx, can.WorkflowTaskTimeout.AsDuration())
		}
		workflowType := cmp.Or(can.WorkflowType, "kitchenSink")
		return nil, workflow.NewContinueAsNewErrorWithOptions(ctx, workflow.ContinueAsNewErrorOptions{
			RetryPolicy: kitchensink.ConvertFromPBRetryPolicy(can.RetryPolicy),
		}, workflowType, converter.NewRawValue(can.Arguments[0]))
	} else if timer := action.GetTimer(); timer != nil {
		return nil, withAwaitableChoice(ctx, ws, func(ctx workflow.Context) workflow.Future {
			fut, setter := workflow.NewFuture(ctx)
			workflow.Go(ctx, func(ctx workflow.Context) {
				setter.Set(struct{}{}, workflow.Sleep(ctx, time.Duration(timer.Milliseconds)*time.Millisecond))
			})
			return fut
		}, timer.AwaitableChoice)
	} else if act := action.GetExecActivity(); act != nil {
		return nil, launchActivity(ctx, ws, action.GetExecActivity())
	} else if child := action.GetExecChildWorkflow(); child != nil {
		// Use name if present, otherwise use this one
		childType := "kitchenSink"
		if child.WorkflowType != "" {
			childType = child.WorkflowType
		}
		if len(child.Input) != 1 {
			return nil, fmt.Errorf("child workflow requires exactly one input, got %d", len(child.Input))
		}
		if len(child.Headers) > 0 || child.GetVersioningIntent() != kitchensink.VersioningIntent_UNSPECIFIED {
			return nil, fmt.Errorf("child workflow headers and versioning intent are not supported")
		}
		memo := make(map[string]any, len(child.Memo))
		for k, v := range child.Memo {
			memo[k] = converter.NewRawValue(v)
		}
		searchAttributes := make(map[string]any, len(child.SearchAttributes))
		for k, v := range child.SearchAttributes {
			searchAttributes[k] = converter.NewRawValue(v)
		}
		childOptions := workflow.ChildWorkflowOptions{
			Namespace:                child.Namespace,
			WorkflowID:               child.WorkflowId,
			TaskQueue:                child.TaskQueue,
			WorkflowExecutionTimeout: child.GetWorkflowExecutionTimeout().AsDuration(),
			WorkflowRunTimeout:       child.GetWorkflowRunTimeout().AsDuration(),
			WorkflowTaskTimeout:      child.GetWorkflowTaskTimeout().AsDuration(),
			WorkflowIDReusePolicy:    child.GetWorkflowIdReusePolicy(),
			RetryPolicy:              kitchensink.ConvertFromPBRetryPolicy(child.GetRetryPolicy()),
			CronSchedule:             child.CronSchedule,
			Memo:                     memo,
			SearchAttributes:         searchAttributes,
			ParentClosePolicy:        enumspb.ParentClosePolicy(child.GetParentClosePolicy()),
			WaitForCancellation:      child.GetCancellationType() == kitchensink.ChildWorkflowCancellationType_CHILD_WF_WAIT_CANCELLATION_COMPLETED,
		}
		err := withAwaitableChoiceCustom(ctx, ws, func(ctx workflow.Context) workflow.ChildWorkflowFuture {
			return workflow.ExecuteChildWorkflow(workflow.WithChildOptions(ctx, childOptions), childType, converter.NewRawValue(child.Input[0]))
		}, child.AwaitableChoice,
			func(ctx workflow.Context, fut workflow.ChildWorkflowFuture) error {
				return fut.GetChildWorkflowExecution().Get(ctx, nil)
			},
			func(ctx workflow.Context, fut workflow.ChildWorkflowFuture) error {
				return fut.Get(ctx, nil)
			},
		)
		return nil, err
	} else if patch := action.GetSetPatchMarker(); patch != nil {
		if workflow.GetVersion(ctx, patch.GetPatchId(), workflow.DefaultVersion, 1) == 1 {
			return ws.handleAction(ctx, patch.GetInnerAction())
		}
	} else if setWfState := action.GetSetWorkflowState(); setWfState != nil {
		ws.workflowState = setWfState
	} else if awaitState := action.GetAwaitWorkflowState(); awaitState != nil {
		err := workflow.Await(ctx, func() bool {
			if val, ok := ws.workflowState.Kvs[awaitState.Key]; ok {
				return val == awaitState.Value
			}
			return false
		})
		return nil, err
	} else if upsertMemo := action.GetUpsertMemo(); upsertMemo != nil {
		convertedMap := make(map[string]any, len(upsertMemo.GetUpsertedMemo().Fields))
		for k, v := range upsertMemo.GetUpsertedMemo().Fields {
			convertedMap[k] = v
		}
		err := workflow.UpsertMemo(ctx, convertedMap)
		return nil, err
	} else if upsertSA := action.GetUpsertSearchAttributes(); upsertSA != nil {
		convertedMap := make(map[string]any, len(upsertSA.GetSearchAttributes()))
		for k, v := range upsertSA.GetSearchAttributes() {
			convertedMap[k] = v
		}
		err := workflow.UpsertSearchAttributes(ctx, convertedMap)
		return nil, err
	} else if action.GetNestedActionSet() != nil {
		return ws.handleActionSet(ctx, action.GetNestedActionSet())
	} else if nexusOp := action.GetNexusOperation(); nexusOp != nil {
		return nil, handleNexusOperation(ctx, nexusOp, ws)
	} else if action.GetAwaitPendingActions() != nil {
		return nil, handleAwaitPendingActions(ctx, ws)
	} else if sig := action.GetSendSignal(); sig != nil {
		return nil, handleSendSignal(ctx, ws, sig)
	} else if cancel := action.GetCancelWorkflow(); cancel != nil {
		return nil, workflow.RequestCancelExternalWorkflow(ctx, cancel.WorkflowId, cancel.RunId).Get(ctx, nil)
	} else {
		return nil, fmt.Errorf("unrecognized action")
	}
	return nil, nil
}

func launchActivity(ctx workflow.Context, ws *KSWorkflowState, act *kitchensink.ExecuteActivityAction) error {
	actType, args, err := kitchensink.ActivityNameAndArgs(act)
	if err != nil {
		return err
	}
	prio := act.GetPriority()
	priority := temporal.Priority{
		PriorityKey:    int(prio.GetPriorityKey()),
		FairnessKey:    cmp.Or(act.GetFairnessKey(), prio.GetFairnessKey()),
		FairnessWeight: cmp.Or(act.GetFairnessWeight(), prio.GetFairnessWeight()),
	}
	if act.GetIsLocal() != nil {
		if priority.FairnessKey != "" || priority.FairnessWeight != 0 {
			return fmt.Errorf("local activity fairness is not supported: Go SDK workflow.LocalActivityOptions has no Priority field")
		}
		opts := workflow.LocalActivityOptions{
			ScheduleToCloseTimeout: act.ScheduleToCloseTimeout.AsDuration(),
			StartToCloseTimeout:    act.StartToCloseTimeout.AsDuration(),
			RetryPolicy:            kitchensink.ConvertFromPBRetryPolicy(act.GetRetryPolicy()),
		}
		actCtx := workflow.WithLocalActivityOptions(ctx, opts)

		return withAwaitableChoice(actCtx, ws, func(ctx workflow.Context) workflow.Future {
			return workflow.ExecuteLocalActivity(ctx, actType, args...)
		}, act.GetAwaitableChoice())
	} else {
		remote := act.GetRemote()
		opts := workflow.ActivityOptions{
			TaskQueue:              act.TaskQueue,
			ScheduleToCloseTimeout: act.ScheduleToCloseTimeout.AsDuration(),
			StartToCloseTimeout:    act.StartToCloseTimeout.AsDuration(),
			ScheduleToStartTimeout: act.ScheduleToStartTimeout.AsDuration(),
			WaitForCancellation:    remote.GetCancellationType() == kitchensink.ActivityCancellationType_WAIT_CANCELLATION_COMPLETED,
			DisableEagerExecution:  remote.GetDoNotEagerlyExecute(),
			HeartbeatTimeout:       act.HeartbeatTimeout.AsDuration(),
			RetryPolicy:            kitchensink.ConvertFromPBRetryPolicy(act.GetRetryPolicy()),
			Priority:               priority,
		}
		actCtx := workflow.WithActivityOptions(ctx, opts)
		return withAwaitableChoice(actCtx, ws, func(ctx workflow.Context) workflow.Future {
			return workflow.ExecuteActivity(ctx, actType, args...)
		}, act.GetAwaitableChoice())
	}
}

func withAwaitableChoice[F workflow.Future](
	ctx workflow.Context,
	ws *KSWorkflowState,
	starter func(workflow.Context) F,
	awaitChoice *kitchensink.AwaitableChoice,
) error {
	return withAwaitableChoiceCustom(ctx, ws, starter, awaitChoice,
		func(ctx workflow.Context, fut F) error {
			return workflow.Sleep(ctx, time.Millisecond)
		},
		func(ctx workflow.Context, fut F) error {
			return fut.Get(ctx, nil)
		})
}

func withAwaitableChoiceCustom[F workflow.Future](
	ctx workflow.Context,
	ws *KSWorkflowState,
	starter func(workflow.Context) F,
	awaitChoice *kitchensink.AwaitableChoice,
	afterStartedWaiter func(workflow.Context, F) error,
	afterCompletedWaiter func(workflow.Context, F) error,
) error {
	cancelCtx, cancel := workflow.WithCancel(ctx)
	fut := starter(cancelCtx)
	var err error
	didCancel := false
	if awaitChoice.GetAbandon() != nil {
		return nil
	} else if awaitChoice.GetCancelBeforeStarted() != nil {
		cancel()
		didCancel = true
		err = fut.Get(ctx, nil)
	} else if awaitChoice.GetCancelAfterStarted() != nil {
		err = afterStartedWaiter(ctx, fut)
		if err != nil {
			return err
		}
		cancel()
		didCancel = true
		err = fut.Get(ctx, nil)
	} else if awaitChoice.GetCancelAfterCompleted() != nil {
		res := afterCompletedWaiter(ctx, fut)
		cancel()
		err = res
	} else if awaitChoice.GetWaitStarted() != nil {
		err = afterStartedWaiter(ctx, fut)
		if err == nil && ws != nil {
			ws.pendingActions = append(ws.pendingActions, fut)
		}
	} else {
		err = afterCompletedWaiter(ctx, fut)
	}

	// If we intentionally cancelled we want to swallow the cancel error to avoid bombing out the
	// whole workflow
	var canceledErr *temporal.CanceledError
	if didCancel && errors.As(err, &canceledErr) {
		err = nil
	}
	return err
}

func handleNexusOperation(ctx workflow.Context, nexusOp *kitchensink.ExecuteNexusOperation, state *KSWorkflowState) error {
	return withAwaitableChoiceCustom(ctx, state, func(ctx workflow.Context) workflow.NexusOperationFuture {
		client := workflow.NewNexusClient(nexusOp.Endpoint, KitchenSinkServiceName)
		return client.ExecuteOperation(ctx, nexusOp.Operation, nexusOp.GetInput(), workflow.NexusOperationOptions{})
	}, nexusOp.AwaitableChoice,
		func(ctx workflow.Context, fut workflow.NexusOperationFuture) error {
			return fut.GetNexusOperationExecution().Get(ctx, nil)
		},
		func(ctx workflow.Context, fut workflow.NexusOperationFuture) error {
			if expectedOutput := nexusOp.GetExpectedOutput(); expectedOutput != nil {
				var result converter.RawValue
				if err := fut.Get(ctx, &result); err != nil {
					return err
				}
				return kitchensink.CheckExpectedOutput(expectedOutput, result)
			}
			return fut.Get(ctx, nil)
		})
}

func handleSendSignal(ctx workflow.Context, ws *KSWorkflowState, action *kitchensink.SendSignalAction) error {
	return withAwaitableChoiceCustom(ctx, ws, func(ctx workflow.Context) workflow.Future {
		return workflow.SignalExternalWorkflow(ctx, action.WorkflowId, action.RunId, action.SignalName, action.Arg)
	}, action.AwaitableChoice,
		func(ctx workflow.Context, fut workflow.Future) error {
			return fut.Get(ctx, nil)
		},
		func(ctx workflow.Context, fut workflow.Future) error {
			return fut.Get(ctx, nil)
		})
}

func handleAwaitPendingActions(ctx workflow.Context, ws *KSWorkflowState) error {
	pending := ws.pendingActions
	ws.pendingActions = nil
	for i, fut := range pending {
		if err := fut.Get(ctx, nil); err != nil {
			return fmt.Errorf("pending action %d failed: %w", i, err)
		}
	}
	return nil
}

// Noop is used as a no-op activity.
func Noop(_ context.Context) error {
	return nil
}

func Payload(_ context.Context, inputData []byte, bytesToReturn int32) ([]byte, error) {
	output := make([]byte, bytesToReturn)
	//goland:noinspection GoDeprecation -- This is fine. We don't need crypto security.
	rand.Read(output)
	return output, nil
}

// Delay runs for the provided delay period.
func Delay(_ context.Context, delayFor time.Duration) error {
	time.Sleep(delayFor)
	return nil
}

// RetryableError throws retryable errors for N attempts, then succeeds
func RetryableError(ctx context.Context, config *kitchensink.ExecuteActivityAction_RetryableErrorActivity) error {
	info := activity.GetInfo(ctx)
	if info.Attempt <= config.FailAttempts {
		return temporal.NewApplicationError("retryable error", "RetryableError", nil)
	}
	return nil
}

// Timeout runs too long for N attempts (causing timeout), then completes quickly
func Timeout(ctx context.Context, config *kitchensink.ExecuteActivityAction_TimeoutActivity) error {
	info := activity.GetInfo(ctx)

	if info.Attempt <= config.FailAttempts {
		// Run until context is canceled (via StartToCloseTimeout)
		<-ctx.Done()
		return ctx.Err()
	}

	select {
	// Success case: run for configured duration
	case <-time.After(config.SuccessDuration.AsDuration()):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Heartbeat skips heartbeats for N attempts (causing heartbeat timeout), then sends them
func Heartbeat(ctx context.Context, config *kitchensink.ExecuteActivityAction_HeartbeatTimeoutActivity) error {
	info := activity.GetInfo(ctx)
	shouldSendHeartbeats := info.Attempt > config.FailAttempts
	// If we should not send heartbeats, run the activity until it is cancelled via heartbeat timeout.
	if !shouldSendHeartbeats {
		<-ctx.Done()
		return ctx.Err()
	}
	interval := config.GetHeartbeatInterval().AsDuration()
	if interval <= 0 {
		// Preserve the original timeout-test behavior when no interval is configured.
		<-time.After(config.SuccessDuration.AsDuration())
		activity.RecordHeartbeat(ctx)
		return nil
	}
	return runWithHeartbeats(ctx, config.SuccessDuration.AsDuration(), interval)
}

// runWithHeartbeats records immediately and periodically until duration elapses.
// It preserves the context's cancellation cause so callers retain the original reason.
func runWithHeartbeats(
	ctx context.Context,
	duration time.Duration,
	interval time.Duration,
) error {
	deadline := time.NewTimer(duration)
	defer deadline.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	activity.RecordHeartbeat(ctx)
	for {
		select {
		case <-deadline.C:
			return nil
		case <-ticker.C:
			activity.RecordHeartbeat(ctx)
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

type ReturnOrErr struct {
	retme *common.Payload
	err   error
}

// KitchenSinkNexusOperation dispatches kitchen sink Nexus actions.
var KitchenSinkNexusOperation = temporalnexus.MustNewTemporalOperation(
	temporalnexus.TemporalOperationOptions[*kitchensink.NexusOperationRequest, converter.RawValue]{
		Name:  kitchensink.KitchenSinkNexusOperationName,
		Start: startNexusOperation,
	},
)

func startNexusOperation(
	ctx context.Context,
	nc temporalnexus.NexusClient,
	input *kitchensink.NexusOperationRequest,
	opts temporalnexus.StartTemporalOperationOptions,
) (temporalnexus.TemporalOperationResult[converter.RawValue], error) {
	input = cmp.Or(input, &kitchensink.NexusOperationRequest{})
	switch action := input.GetAction().(type) {
	case *kitchensink.NexusOperationRequest_Echo:
		return temporalnexus.NewSyncResult(
			converter.NewRawValue(kitchensink.ConvertToPayload(action.Echo))), nil
	case *kitchensink.NexusOperationRequest_WorkflowAction:
		workflowAction := cmp.Or(action.WorkflowAction, &kitchensink.NexusWorkflowAction{})
		switch workflowAction.GetAction().(type) {
		case *kitchensink.NexusWorkflowAction_Start:
			return startWorkflowNexusOperation(ctx, nc, workflowAction, opts)
		case *kitchensink.NexusWorkflowAction_Signal:
			return signalWorkflowNexusOperation(ctx, nc, workflowAction)
		case *kitchensink.NexusWorkflowAction_Update:
			return updateWorkflowNexusOperation(ctx, nc, workflowAction)
		case *kitchensink.NexusWorkflowAction_Query:
			return queryWorkflowNexusOperation(ctx, workflowAction)
		}
	case *kitchensink.NexusOperationRequest_StartActivity:
		return startStandaloneActivityNexusOperation(ctx, nc, action.StartActivity, opts)
	}
	return temporalnexus.TemporalOperationResult[converter.RawValue]{}, nexus.HandlerErrorf(
		nexus.HandlerErrorTypeBadRequest, "Nexus operation request has no supported action set")
}

func startWorkflowNexusOperation(
	ctx context.Context,
	nc temporalnexus.NexusClient,
	input *kitchensink.NexusWorkflowAction,
	opts temporalnexus.StartTemporalOperationOptions,
) (temporalnexus.TemporalOperationResult[converter.RawValue], error) {
	startOptions := cmp.Or(input.GetStartOptions(), &kitchensink.NexusWorkflowStartOptions{})
	return temporalnexus.StartUntypedWorkflow[converter.RawValue](
		ctx,
		nc,
		client.StartWorkflowOptions{
			ID:                       cmp.Or(input.GetWorkflowId(), opts.RequestID),
			TaskQueue:                startOptions.GetTaskQueue(),
			WorkflowExecutionTimeout: 60 * time.Minute,
			WorkflowIDConflictPolicy: startOptions.GetWorkflowIdConflictPolicy(),
		},
		KitchenSinkWorkflow,
		cmp.Or(startOptions.GetWorkflowInput(), &kitchensink.WorkflowInput{}))
}

// signalWorkflowNexusOperation handles both signal and Signal-With-Start.
// nc.GetWorkflowClient reuses the Nexus request ID, so the server dedupes retried signals.
func signalWorkflowNexusOperation(
	ctx context.Context,
	nc temporalnexus.NexusClient,
	input *kitchensink.NexusWorkflowAction,
) (temporalnexus.TemporalOperationResult[converter.RawValue], error) {
	var result temporalnexus.TemporalOperationResult[converter.RawValue]
	if input.GetWorkflowId() == "" {
		return result, nexus.HandlerErrorf(
			nexus.HandlerErrorTypeBadRequest, "signal target must include a workflow ID")
	}

	signal := input.GetSignal()
	signalName, signalArg, err := kitchensink.SignalNameAndArg(signal)
	if err != nil {
		return result, nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest, "%s", err.Error())
	}

	// Signal-With-Start
	if signal.GetWithStart() {
		run, err := nc.GetWorkflowClient().SignalWithStartWorkflow(
			ctx,
			input.GetWorkflowId(),
			signalName,
			signalArg,
			client.StartWorkflowOptions{
				ID:                       input.GetWorkflowId(),
				TaskQueue:                cmp.Or(input.GetStartOptions().GetTaskQueue(), temporalnexus.GetOperationInfo(ctx).TaskQueue),
				WorkflowExecutionTimeout: 60 * time.Minute,
				WorkflowIDConflictPolicy: input.GetStartOptions().GetWorkflowIdConflictPolicy(),
			},
			KitchenSinkWorkflow,
			cmp.Or(input.GetStartOptions().GetWorkflowInput(), &kitchensink.WorkflowInput{}))
		if err != nil {
			return result, err
		}
		return temporalnexus.NewSyncResult(
			converter.NewRawValue(kitchensink.ConvertToPayload(run.GetID()))), nil
	}

	if err = nc.GetWorkflowClient().SignalWorkflow(
		ctx,
		input.GetWorkflowId(),
		input.GetRunId(),
		signalName,
		signalArg,
	); err != nil {
		return result, err
	}

	return temporalnexus.NewSyncResult(
		converter.NewRawValue(kitchensink.ConvertToPayload(input.GetWorkflowId()))), nil
}

func updateWorkflowNexusOperation(
	ctx context.Context,
	nc temporalnexus.NexusClient,
	input *kitchensink.NexusWorkflowAction,
) (temporalnexus.TemporalOperationResult[converter.RawValue], error) {
	var result temporalnexus.TemporalOperationResult[converter.RawValue]
	if input.GetWorkflowId() == "" {
		return result, nexus.HandlerErrorf(
			nexus.HandlerErrorTypeBadRequest, "update target must include a workflow ID")
	}
	updateName, args, err := kitchensink.UpdateNameAndArgs(input.GetUpdate())
	if err != nil {
		return result, nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest, "%s", err.Error())
	}

	updateOptions := client.UpdateWorkflowOptions{
		WorkflowID: input.GetWorkflowId(),
		RunID:      input.GetRunId(),
		// When UpdateID is empty, StartUpdateWorkflow uses the Nexus request ID so
		// retries attach to the same update. Setting it lets separate operations
		// reuse the same update result.
		UpdateID:   input.GetUpdate().GetUpdateId(),
		UpdateName: updateName,
		Args:       args,
		// Accepted is the only stage a Nexus-backed update supports: the operation
		// goes async once the update is accepted, and the update's result reaches
		// the caller later through the operation's completion callback.
		WaitForStage: client.WorkflowUpdateStageAccepted,
	}
	if input.GetUpdate().GetWithStart() {
		startOptions := input.GetStartOptions()
		startOperation := nc.NewWithStartWorkflowOperation(client.StartWorkflowOptions{
			ID:                       input.GetWorkflowId(),
			TaskQueue:                startOptions.GetTaskQueue(),
			WorkflowExecutionTimeout: 60 * time.Minute,
			WorkflowIDConflictPolicy: cmp.Or(startOptions.GetWorkflowIdConflictPolicy(), enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING),
		}, KitchenSinkWorkflow, cmp.Or(startOptions.GetWorkflowInput(), &kitchensink.WorkflowInput{}))
		return temporalnexus.StartUpdateWithStartWorkflow[converter.RawValue](ctx, nc, client.UpdateWithStartWorkflowOptions{
			StartWorkflowOperation: startOperation,
			UpdateOptions:          updateOptions,
		})
	}
	return temporalnexus.StartUpdateWorkflow[converter.RawValue](ctx, nc, updateOptions)
}

func queryWorkflowNexusOperation(
	ctx context.Context,
	input *kitchensink.NexusWorkflowAction,
) (temporalnexus.TemporalOperationResult[converter.RawValue], error) {
	var result temporalnexus.TemporalOperationResult[converter.RawValue]
	if input.GetWorkflowId() == "" {
		return result, nexus.NewHandlerErrorf(
			nexus.HandlerErrorTypeBadRequest,
			"query target must include a workflow ID",
		)
	}

	queryType, queryArgs, err := kitchensink.QueryNameAndArgs(input.GetQuery())
	if err != nil {
		return result, nexus.NewHandlerErrorf(
			nexus.HandlerErrorTypeBadRequest,
			"unsupported query type: %s",
			err.Error(),
		)
	}

	// Pass the Kitchen Sink-owned payloads through without serializing them again.
	args := make([]any, len(queryArgs.GetPayloads()))
	for i, payload := range queryArgs.GetPayloads() {
		args[i] = converter.NewRawValue(payload)
	}
	queryResult, err := temporalnexus.GetClient(ctx).QueryWorkflow(
		ctx,
		input.GetWorkflowId(),
		input.GetRunId(),
		queryType,
		args...,
	)
	if err != nil {
		// Treat namespace handover as retryable.
		if _, ok := errors.AsType[*serviceerror.NamespaceNotActive](err); ok {
			return result, nexus.NewHandlerErrorf(nexus.HandlerErrorTypeUnavailable, "%s", err.Error())
		}
		return result, err
	}
	queryResultPayloads := converter.GetPayloads(queryResult)
	if len(queryResultPayloads.GetPayloads()) != 1 {
		return result, &nexus.HandlerError{
			Type:          nexus.HandlerErrorTypeInternal,
			Message:       fmt.Sprintf("query response has %d payloads, expected one", len(queryResultPayloads.GetPayloads())),
			RetryBehavior: nexus.HandlerErrorRetryBehaviorNonRetryable,
		}
	}

	return temporalnexus.NewSyncResult(converter.NewRawValue(queryResultPayloads.GetPayloads()[0])), nil
}

// startStandaloneActivityNexusOperation starts the registered "noop" activity.
func startStandaloneActivityNexusOperation(
	ctx context.Context,
	nc temporalnexus.NexusClient,
	input *kitchensink.ExecuteActivityAction,
	opts temporalnexus.StartTemporalOperationOptions,
) (temporalnexus.TemporalOperationResult[converter.RawValue], error) {
	input = cmp.Or(input, &kitchensink.ExecuteActivityAction{
		ActivityType: &kitchensink.ExecuteActivityAction_Noop{},
	})
	activityOpts := client.StartActivityOptions{
		// Reuse the Nexus request ID so retries attach to the original activity.
		ID:                       "nexus-standalone-activity-" + opts.RequestID,
		TaskQueue:                input.GetTaskQueue(),
		ScheduleToCloseTimeout:   input.GetScheduleToCloseTimeout().AsDuration(),
		ScheduleToStartTimeout:   input.GetScheduleToStartTimeout().AsDuration(),
		StartToCloseTimeout:      cmp.Or(input.GetStartToCloseTimeout().AsDuration(), 30*time.Second),
		HeartbeatTimeout:         input.GetHeartbeatTimeout().AsDuration(),
		RetryPolicy:              kitchensink.ConvertFromPBRetryPolicy(input.GetRetryPolicy()),
		ActivityIDConflictPolicy: enumspb.ACTIVITY_ID_CONFLICT_POLICY_USE_EXISTING,
	}

	activityType, args, err := kitchensink.ActivityNameAndArgs(input)
	if err != nil {
		return temporalnexus.TemporalOperationResult[converter.RawValue]{},
			nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest, "%s", err.Error())
	}
	res, err := temporalnexus.StartUntypedActivity[converter.RawValue](ctx, nc, activityOpts, activityType, args...)
	if err != nil {
		// Treat namespace handover as retryable.
		var notActive *serviceerror.NamespaceNotActive
		if errors.As(err, &notActive) {
			return res, nexus.HandlerErrorf(nexus.HandlerErrorTypeUnavailable, "%s", err.Error())
		}
		// Fail fast and prevent retries when the server can't run this: standalone activities
		// disabled (Unimplemented) or activity completion callbacks disabled (InvalidArgument).
		var unimplemented *serviceerror.Unimplemented
		var invalidArg *serviceerror.InvalidArgument
		if errors.As(err, &unimplemented) || errors.As(err, &invalidArg) {
			return res, nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest,
				"cannot start standalone activity; standalone activities (activity.enableStandalone) and "+
					"activity completion callbacks (activity.enableCallbacks) must be enabled: %s", err.Error())
		}
		return res, fmt.Errorf("StartActivity failed: %w", err)
	}
	return res, nil
}
