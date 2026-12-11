import { temporal } from '../protos/root';
import {
  ActivityCancellationType as WFActivityCancellationType,
  ApplicationFailure,
  CancellationScope,
  ChildWorkflowHandle,
  allHandlersFinished,
  condition,
  continueAsNew,
  createNexusServiceClient,
  defineQuery,
  defineSignal,
  defineUpdate,
  deprecatePatch,
  isCancellation,
  patched,
  scheduleActivity,
  scheduleLocalActivity,
  setHandler,
  sleep,
  startChild,
  upsertMemo,
  upsertSearchAttributes,
  workflowInfo,
  Workflow,
} from '@temporalio/workflow';
import {
  ActivityOptions,
  decodePriority,
  LocalActivityOptions,
  RawValue,
  SearchAttributes,
} from '@temporalio/common';
import { decodeTypedSearchAttributes } from '@temporalio/common/lib/converter/payload-search-attributes';
import {
  activityNameAndArgs,
  durationConvert,
  durationConvertMaybeUndefined,
  numify,
  retryPolicyFromProto,
} from '../proto_help';
import WorkflowInput = temporal.omes.kitchen_sink.WorkflowInput;
import WorkflowState = temporal.omes.kitchen_sink.WorkflowState;
import Payload = temporal.api.common.v1.Payload;
import DoSignalActions = temporal.omes.kitchen_sink.DoSignal.DoSignalActions;
import IActionSet = temporal.omes.kitchen_sink.IActionSet;
import DoActionsUpdate = temporal.omes.kitchen_sink.DoActionsUpdate;
import IAction = temporal.omes.kitchen_sink.IAction;
import IPayload = temporal.api.common.v1.IPayload;
import IAwaitableChoice = temporal.omes.kitchen_sink.IAwaitableChoice;
import IExecuteActivityAction = temporal.omes.kitchen_sink.IExecuteActivityAction;
import ActivityCancellationType = temporal.omes.kitchen_sink.ActivityCancellationType;
import IWorkflowState = temporal.omes.kitchen_sink.IWorkflowState;
import NexusOperationRequest = temporal.omes.kitchen_sink.NexusOperationRequest;
import { kitchenSinkNexusService } from '../nexus-definition';

const reportStateQuery = defineQuery<IWorkflowState, [Payload]>('report_state');
const actionsSignal = defineSignal<[DoSignalActions]>('do_actions_signal');
const actionsUpdate = defineUpdate<RawValue | IWorkflowState, [DoActionsUpdate]>(
  'do_actions_update',
);

// Actions sent through Go client updates can arrive as JSON. JSON.stringify
// turns Uint8Array into an object with numeric keys, which protobufjs does not
// accept as bytes when building a Payload for a child or workflow result.
function payloadBytes(value: unknown): Uint8Array {
  if (value == null) return new Uint8Array();
  if (value instanceof Uint8Array) return value;
  if (Array.isArray(value)) return Uint8Array.from(value);
  if (typeof value === 'object') {
    const entries = Object.entries(value);
    if (entries.every(([key, byte]) => /^\d+$/.test(key) && Number.isInteger(byte))) {
      return Uint8Array.from(
        entries.sort(([a], [b]) => Number(a) - Number(b)).map(([, byte]) => byte as number),
      );
    }
  }
  throw ApplicationFailure.nonRetryable('Invalid protobuf payload bytes');
}

function rawPayload(value: IPayload): RawValue {
  const metadata: Record<string, Uint8Array> = {};
  for (const [key, bytes] of Object.entries(value.metadata ?? {})) {
    metadata[key] = payloadBytes(bytes);
  }
  return RawValue.fromPayload(Payload.create({ metadata, data: payloadBytes(value.data) }));
}

function payloadsMatch(expected: IPayload, actual: IPayload): boolean {
  const messageType = 'temporal.omes.kitchen_sink.WorkflowState';
  const decoder = new TextDecoder();
  if (
    decoder.decode(payloadBytes(expected.metadata?.messageType)) === messageType &&
    decoder.decode(payloadBytes(actual.metadata?.messageType)) === messageType
  ) {
    const decodeState = (payload: IPayload): IWorkflowState => {
      const encoding = decoder.decode(payloadBytes(payload.metadata?.encoding));
      if (encoding === 'binary/protobuf') return WorkflowState.decode(payloadBytes(payload.data));
      if (encoding === 'json/protobuf') {
        return WorkflowState.fromObject(JSON.parse(decoder.decode(payloadBytes(payload.data))));
      }
      throw ApplicationFailure.nonRetryable(`Unsupported WorkflowState encoding ${encoding}`);
    };
    const expectedState = decodeState(expected).kvs ?? {};
    const actualState = decodeState(actual).kvs ?? {};
    const sortedEntries = (state: Record<string, string>) =>
      Object.entries(state).sort(([a], [b]) => a.localeCompare(b));
    return (
      JSON.stringify(sortedEntries(expectedState)) === JSON.stringify(sortedEntries(actualState))
    );
  }
  const expectedMetadata = expected.metadata ?? {};
  const actualMetadata = actual.metadata ?? {};
  const keys = Object.keys(expectedMetadata).sort();
  if (JSON.stringify(keys) !== JSON.stringify(Object.keys(actualMetadata).sort())) return false;
  for (const key of keys) {
    if (
      JSON.stringify(Array.from(payloadBytes(expectedMetadata[key]))) !==
      JSON.stringify(Array.from(payloadBytes(actualMetadata[key])))
    )
      return false;
  }
  return (
    JSON.stringify(Array.from(payloadBytes(expected.data))) ===
    JSON.stringify(Array.from(payloadBytes(actual.data)))
  );
}

function describePayload(payload: IPayload): string {
  const encoding = new TextDecoder().decode(payloadBytes(payload.metadata?.encoding));
  const data = payloadBytes(payload.data);
  return encoding === 'json/plain'
    ? new TextDecoder().decode(data)
    : `${encoding} bytes [${Array.from(data).join(',')}]`;
}

export async function kitchenSink(input: WorkflowInput | undefined): Promise<RawValue | undefined> {
  let workflowState: IWorkflowState = WorkflowState.create();
  const actionsQueue = new Array<IActionSet>();
  const pendingActions: Promise<{ error?: unknown }>[] = [];
  const expectedSignalIds = new Set<number>(
    input?.expectedSignalIds?.length
      ? input.expectedSignalIds
      : Array.from({ length: input?.expectedSignalCount ?? 0 }, (_, index) => index + 1),
  );
  const receivedSignalIds = new Set<number>(input?.receivedSignalIds ?? []);
  const signalWaitTimeout = Math.max((workflowInfo().executionTimeoutMs ?? 70_000) - 10_000, 1000);
  const signalDeadline = Date.now() + signalWaitTimeout;

  async function waitForExpectedSignals(): Promise<void> {
    if (
      expectedSignalIds.size > 0 &&
      !(await condition(
        () => expectedSignalIds.size === 0,
        Math.max(signalDeadline - Date.now(), 1),
      ))
    ) {
      throw ApplicationFailure.nonRetryable(
        `missing signals: ${Array.from(expectedSignalIds)
          .sort((a, b) => a - b)
          .join(', ')}`,
      );
    }
  }

  async function handleActionSet(actions: IActionSet): Promise<IPayload | undefined> {
    let rval: IPayload | undefined;

    if (!actions.concurrent) {
      for (const action of actions.actions ?? []) {
        const actionRval = await handleAction(action);
        if (actionRval) {
          return actionRval;
        }
      }
      return rval;
    }

    // Concurrent actions run concurrently but we return early if any return a value
    const promises = new Array<Promise<void>>();
    for (const action of actions.actions ?? []) {
      promises.push(
        handleAction(action).then((actionRval) => {
          if (actionRval) {
            rval = actionRval;
          }
        }),
      );
    }
    const allComplete = Promise.all(promises);
    await Promise.race([allComplete, condition(() => rval !== undefined)]);

    return rval;
  }

  async function handleAction(action: IAction): Promise<IPayload | null | undefined> {
    async function handleAwaitableChoice<PR extends Promise<PRR>, PRR>(
      promise: () => PR,
      choice: IAwaitableChoice | null | undefined,
      afterStarted: (_: Promise<PRR | void>) => Promise<void> = async (_) => {
        await sleep(1);
      },
      afterCompleted: (_: Promise<PRR | void>) => Promise<void> = async (task) => {
        await task;
      },
    ) {
      const cancelScope = new CancellationScope();
      let didCancel = false;

      const cancellablePromise = cancelScope
        .run(() => promise())
        .catch((err) => {
          if (didCancel && isCancellation(err)) {
            return;
          }
          throw err;
        });

      if (choice?.abandon) {
        // Do nothing
      } else if (choice?.waitStarted) {
        await afterStarted(cancellablePromise);
        pendingActions.push(
          cancellablePromise.then(
            () => ({}),
            (error: unknown) => ({ error }),
          ),
        );
      } else if (choice?.cancelBeforeStarted) {
        cancelScope.cancel();
        didCancel = true;
        await cancellablePromise;
      } else if (choice?.cancelAfterStarted) {
        await afterStarted(cancellablePromise);
        cancelScope.cancel();
        didCancel = true;
        await cancellablePromise;
      } else if (choice?.cancelAfterCompleted) {
        await afterCompleted(cancellablePromise);
        cancelScope.cancel();
      } else {
        await afterCompleted(cancellablePromise);
      }
    }

    if (action.returnResult) {
      return action.returnResult.returnThis;
    } else if (action.returnError) {
      throw new ApplicationFailure(action.returnError.failure?.message);
    } else if (action.continueAsNew) {
      await condition(allHandlersFinished);
      await continueAsNew(...(action.continueAsNew.arguments ?? []).map(rawPayload));
    } else if (action.timer) {
      const ms = numify(action.timer.milliseconds);
      const sleeper = () => sleep(ms);
      await handleAwaitableChoice(sleeper, action.timer.awaitableChoice);
    } else if (action.execActivity) {
      const execAct = action.execActivity;
      await handleAwaitableChoice(
        () => launchActivity(execAct),
        action.execActivity.awaitableChoice,
      );
    } else if (action.execChildWorkflow) {
      const execChild = action.execChildWorkflow;
      await handleAwaitableChoice(
        () => {
          return startChild(execChild.workflowType || 'kitchenSink', {
            args: (execChild.input ?? []).map(rawPayload),
            // Do not set workflowId field if not supplied
            ...(execChild.workflowId && { workflowId: execChild.workflowId }),
            typedSearchAttributes: decodeTypedSearchAttributes(
              action?.execChildWorkflow?.searchAttributes,
            ),
          });
        },
        action.execChildWorkflow.awaitableChoice,
        async (task) => {
          await task;
        },
        async (task: Promise<ChildWorkflowHandle<Workflow> | void>) => {
          const handle = await task;
          if (handle) {
            await handle.result();
          }
        },
      );
    } else if (action.setPatchMarker) {
      let wasPatched: boolean;
      if (action.setPatchMarker.deprecated) {
        deprecatePatch(action.setPatchMarker.patchId!);
        wasPatched = true;
      } else {
        wasPatched = patched(action.setPatchMarker.patchId!);
      }

      if (wasPatched && action.setPatchMarker.innerAction) {
        return await handleAction(action.setPatchMarker.innerAction);
      }
    } else if (action.setWorkflowState) {
      workflowState = WorkflowState.fromObject(action.setWorkflowState);
    } else if (action.awaitWorkflowState) {
      const key = action.awaitWorkflowState.key!;
      const value = action.awaitWorkflowState.value!;
      await condition(() => {
        return workflowState.kvs?.[key] === value;
      });
    } else if (action.upsertMemo) {
      const fields: Record<string, RawValue | null> = {};
      for (const [key, value] of Object.entries(action.upsertMemo.upsertedMemo?.fields ?? {})) {
        const data = payloadBytes(value.data);
        fields[key] =
          data.length || Object.keys(value.metadata ?? {}).length ? rawPayload(value) : null;
      }
      upsertMemo(fields);
    } else if (action.upsertSearchAttributes) {
      // eslint-disable-next-line @typescript-eslint/no-deprecated
      const searchAttributes: SearchAttributes = {};
      for (const [key, value] of Object.entries(
        action.upsertSearchAttributes.searchAttributes ?? {},
      )) {
        const decoded = JSON.parse(new TextDecoder().decode(payloadBytes(value.data)));
        if (key === 'KS_Keyword' && typeof decoded === 'string') {
          searchAttributes[key] = [decoded];
        } else if (key === 'KS_Int' && typeof decoded === 'number') {
          searchAttributes[key] = [decoded];
        } else {
          throw ApplicationFailure.nonRetryable(`Invalid search attribute ${key}`);
        }
      }
      upsertSearchAttributes(searchAttributes);
    } else if (action.nestedActionSet) {
      return await handleActionSet(action.nestedActionSet);
    } else if (action.nexusOperation) {
      const operation = action.nexusOperation;
      const client = createNexusServiceClient({
        endpoint: operation.endpoint ?? '',
        service: kitchenSinkNexusService,
      });
      let started = false;
      await handleAwaitableChoice(
        async () => {
          const handle = await client.startOperation(
            'execute',
            NexusOperationRequest.create(operation.input ?? {}),
          );
          started = true;
          const result = await handle.result();
          if (
            operation.expectedOutput &&
            !payloadsMatch(operation.expectedOutput, result.payload)
          ) {
            throw ApplicationFailure.nonRetryable(
              `Nexus output mismatch: expected ${describePayload(operation.expectedOutput)}, got ${describePayload(result.payload)}`,
            );
          }
        },
        operation.awaitableChoice,
        async () => {
          await condition(() => started);
        },
      );
    } else if (action.awaitPendingActions) {
      const results = await Promise.all(pendingActions.splice(0));
      const failure = results.find((result) => result.error !== undefined);
      if (failure) throw failure.error;
    } else {
      throw new ApplicationFailure('unrecognized action ' + JSON.stringify(action));
    }
  }

  setHandler(reportStateQuery, (_) => workflowState);
  setHandler(actionsSignal, async (actions) => {
    if (actions.signalId) {
      if (receivedSignalIds.has(actions.signalId)) {
        return;
      }
      receivedSignalIds.add(actions.signalId);
      expectedSignalIds.delete(actions.signalId);
    }
    if (actions.doActionsInMain) {
      actionsQueue.unshift(actions.doActionsInMain);
    } else if (actions.doActions) {
      await handleActionSet(actions.doActions);
    } else {
      throw new ApplicationFailure('Actions signal received with no actions!');
    }
  });
  setHandler(
    actionsUpdate,
    async (actions) => {
      const rval = await handleActionSet(actions.doActions!);
      return rval ? rawPayload(rval) : workflowState;
    },
    {
      validator: (actions) => {
        if (actions.rejectMe) {
          throw new ApplicationFailure('Rejected');
        }
      },
    },
  );

  // Run all initial input actions
  let initialReturnValue: IPayload | undefined;
  if (input?.initialActions) {
    for (const actionSet of input.initialActions) {
      const rval = await handleActionSet(actionSet);
      if (rval) {
        // Store return value but continue to check signal deduplication
        initialReturnValue = rval;
        break;
      }
    }
  }

  // If initial actions returned a value, return it now
  if (initialReturnValue) {
    await waitForExpectedSignals();
    await condition(allHandlersFinished);
    return rawPayload(initialReturnValue);
  }

  // Run all actions from signals
  for (;;) {
    if (expectedSignalIds.size > 0) {
      if (
        !(await condition(() => actionsQueue.length > 0, Math.max(signalDeadline - Date.now(), 1)))
      ) {
        await waitForExpectedSignals();
        continue;
      }
    } else {
      await condition(() => actionsQueue.length > 0);
    }
    const actions = actionsQueue.pop()!;
    const rval = await handleActionSet(actions);
    if (rval) {
      await waitForExpectedSignals();
      await condition(allHandlersFinished);
      return rawPayload(rval);
    }
  }
}

function launchActivity(execActivity: IExecuteActivityAction): Promise<unknown> {
  const [actType, args] = activityNameAndArgs(execActivity);

  const actArgs: ActivityOptions | LocalActivityOptions = {
    scheduleToCloseTimeout: durationConvertMaybeUndefined(execActivity.scheduleToCloseTimeout),
    startToCloseTimeout: durationConvertMaybeUndefined(execActivity.startToCloseTimeout),
    scheduleToStartTimeout: durationConvertMaybeUndefined(execActivity.scheduleToStartTimeout),
    retry: retryPolicyFromProto(execActivity.retryPolicy),
    priority: decodePriority(execActivity.priority),
  };

  if (execActivity.isLocal) {
    return scheduleLocalActivity(actType, args, actArgs);
  } else {
    const remoteArgs = actArgs as ActivityOptions;
    remoteArgs.taskQueue = execActivity.taskQueue ?? undefined;
    remoteArgs.cancellationType = convertCancelType(execActivity.remote?.cancellationType);
    remoteArgs.heartbeatTimeout = durationConvert(execActivity.heartbeatTimeout);
    return scheduleActivity(actType, args, remoteArgs);
  }
}

function convertCancelType(
  ct: ActivityCancellationType | null | undefined,
): WFActivityCancellationType | undefined {
  switch (ct) {
    case temporal.omes.kitchen_sink.ActivityCancellationType.TRY_CANCEL:
      return WFActivityCancellationType.TRY_CANCEL;
    case temporal.omes.kitchen_sink.ActivityCancellationType.WAIT_CANCELLATION_COMPLETED:
      return WFActivityCancellationType.WAIT_CANCELLATION_COMPLETED;
    case temporal.omes.kitchen_sink.ActivityCancellationType.ABANDON:
      return WFActivityCancellationType.ABANDON;
    default:
      return undefined;
  }
}
