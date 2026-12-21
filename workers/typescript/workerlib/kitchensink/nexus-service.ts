import {
  HandlerError,
  HandlerErrorType,
  serviceHandler,
  type StartOperationContext,
} from 'nexus-rpc';
import { RawValue, WorkflowIdConflictPolicy } from '@temporalio/common';
import { WithStartWorkflowOperation, WorkflowUpdateStage } from '@temporalio/client';
import {
  operationInfo,
  TemporalOperationHandler,
  TemporalOperationResult,
  type TemporalNexusClient,
} from '@temporalio/nexus';
import { getHandlerContext } from '@temporalio/nexus/lib/context';
import { convertWorkflowEventLinkToNexusLink } from '@temporalio/nexus/lib/link-converter';
import { temporal } from './protos/root';
import { kitchenSinkNexusService } from './nexus-definition';
import {
  activityNameAndArgs,
  durationConvertMaybeUndefined,
  retryPolicyFromProto,
} from './proto_help';

import Payload = temporal.api.common.v1.Payload;
import WorkflowInput = temporal.omes.kitchen_sink.WorkflowInput;
import WorkflowState = temporal.omes.kitchen_sink.WorkflowState;
import DoSignalActions = temporal.omes.kitchen_sink.DoSignal.DoSignalActions;
import DoActionsUpdate = temporal.omes.kitchen_sink.DoActionsUpdate;
import INexusOperationRequest = temporal.omes.kitchen_sink.INexusOperationRequest;
import INexusWorkflowAction = temporal.omes.kitchen_sink.INexusWorkflowAction;

function jsonResult(value: string): RawValue {
  return RawValue.fromPayload(
    Payload.create({
      metadata: { encoding: new TextEncoder().encode('json/plain') },
      data: new TextEncoder().encode(JSON.stringify(value)),
    }),
  );
}

function workflowStateResult(state: temporal.omes.kitchen_sink.IWorkflowState): RawValue {
  return RawValue.fromPayload(
    Payload.create({
      metadata: {
        encoding: new TextEncoder().encode('binary/protobuf'),
        messageType: new TextEncoder().encode('temporal.omes.kitchen_sink.WorkflowState'),
      },
      data: WorkflowState.encode(state).finish(),
    }),
  );
}

function resultAsRawValue(result: unknown): RawValue {
  if (result instanceof RawValue) return result;
  if (typeof result === 'string') return jsonResult(result);
  if (result == null) {
    return RawValue.fromPayload(
      Payload.create({ metadata: { encoding: new TextEncoder().encode('binary/null') } }),
    );
  }
  if (result && typeof result === 'object' && 'kvs' in result) {
    return workflowStateResult(result as temporal.omes.kitchen_sink.IWorkflowState);
  }
  throw new HandlerError(HandlerErrorType.INTERNAL, 'Unsupported completed update result');
}

async function linkCompletedUpdate(
  ctx: StartOperationContext | undefined,
  client: TemporalNexusClient,
  workflowId: string,
  runId: string,
  updateId: string,
): Promise<void> {
  const startCtx =
    ctx ??
    (getHandlerContext() as { nexusStartOperationContext?: StartOperationContext })
      .nexusStartOperationContext;
  if (!startCtx) {
    throw new HandlerError(HandlerErrorType.INTERNAL, 'Missing Nexus start operation context');
  }
  const namespace = client.client.options.namespace;
  let nextPageToken: Uint8Array | undefined;
  for (let page = 0; page < 20; page++) {
    const response = await client.client.workflowService.getWorkflowExecutionHistory({
      namespace,
      execution: { workflowId, runId },
      nextPageToken,
      maximumPageSize: 1000,
    });
    for (const event of response.history?.events ?? []) {
      if (event.workflowExecutionUpdateAcceptedEventAttributes?.protocolInstanceId === updateId) {
        startCtx.outboundLinks.push(
          convertWorkflowEventLinkToNexusLink({
            namespace,
            workflowId,
            runId,
            eventRef: { eventId: event.eventId, eventType: event.eventType },
          }),
        );
        return;
      }
    }
    nextPageToken = response.nextPageToken ?? undefined;
    if (!nextPageToken?.length) break;
  }
  throw new HandlerError(HandlerErrorType.INTERNAL, `Update ${updateId} had no accepted event`);
}

function workflowIdConflictPolicy(value: number | null | undefined) {
  if (value === 2) return WorkflowIdConflictPolicy.USE_EXISTING;
  if (value === 3) return WorkflowIdConflictPolicy.TERMINATE_EXISTING;
  return WorkflowIdConflictPolicy.FAIL;
}

function signalNameAndArgs(signal: temporal.omes.kitchen_sink.IDoSignal): [string, unknown[]] {
  if (signal.doSignalActions) {
    return ['do_actions_signal', [DoSignalActions.create(signal.doSignalActions)]];
  }
  if (signal.custom) {
    return [
      signal.custom.name ?? '',
      (signal.custom.args ?? []).map((arg) => RawValue.fromPayload(Payload.create(arg))),
    ];
  }
  throw new HandlerError(HandlerErrorType.BAD_REQUEST, 'Nexus signal has no variant');
}

function updateNameAndArgs(update: temporal.omes.kitchen_sink.IDoUpdate): [string, unknown[]] {
  if (update.doActions) {
    return ['do_actions_update', [DoActionsUpdate.create(update.doActions)]];
  }
  if (update.custom) {
    return [
      update.custom.name ?? '',
      (update.custom.args ?? []).map((arg) => RawValue.fromPayload(Payload.create(arg))),
    ];
  }
  throw new HandlerError(HandlerErrorType.BAD_REQUEST, 'Nexus update has no variant');
}

async function workflowAction(
  ctx: StartOperationContext | undefined,
  requestId: string,
  client: TemporalNexusClient,
  action: INexusWorkflowAction,
): Promise<TemporalOperationResult<RawValue>> {
  const workflowId = action.workflowId || requestId;
  const start = action.startOptions;
  const taskQueue = start?.taskQueue || operationInfo().taskQueue;
  const workflowInput = WorkflowInput.create(start?.workflowInput ?? {});
  const conflictPolicy = workflowIdConflictPolicy(start?.workflowIdConflictPolicy);
  if (action.start) {
    return await client.startWorkflow('kitchenSink', {
      workflowId,
      taskQueue,
      args: [workflowInput],
      workflowExecutionTimeout: '1h',
      workflowIdConflictPolicy: conflictPolicy,
    });
  }
  if (action.signal) {
    const [name, args] = signalNameAndArgs(action.signal);
    if (action.signal.withStart) {
      const signalWithStart = client.signalWithStartWorkflow as (
        name: string,
        options: Record<string, unknown>,
      ) => Promise<void>;
      await signalWithStart.call(client, 'kitchenSink', {
        workflowId,
        taskQueue,
        args: [workflowInput],
        signal: name,
        signalArgs: args,
        workflowIdConflictPolicy: start?.workflowIdConflictPolicy
          ? conflictPolicy
          : WorkflowIdConflictPolicy.USE_EXISTING,
      });
    } else {
      await client.getWorkflowHandle(workflowId, action.runId || undefined).signal(name, ...args);
    }
    return TemporalOperationResult.sync(jsonResult(workflowId));
  }
  if (action.update) {
    const [name, args] = updateNameAndArgs(action.update);
    if (action.update.withStart) {
      const startOperation = new WithStartWorkflowOperation('kitchenSink', {
        workflowId,
        taskQueue,
        args: [workflowInput],
        workflowIdConflictPolicy: start?.workflowIdConflictPolicy
          ? conflictPolicy
          : WorkflowIdConflictPolicy.USE_EXISTING,
      });
      const executeUpdateWithStart = client.client.workflow.executeUpdateWithStart as unknown as (
        name: string,
        options: {
          args: unknown[];
          updateId?: string;
          startWorkflowOperation: typeof startOperation;
        },
      ) => Promise<unknown>;
      const result = await executeUpdateWithStart.call(client.client.workflow, name, {
        args,
        updateId: action.update.updateId || undefined,
        startWorkflowOperation: startOperation,
      });
      return TemporalOperationResult.sync(resultAsRawValue(result));
    }
    let runId = action.runId || undefined;
    if (action.update.updateId && !runId) {
      const response = await client.client.workflowService.describeWorkflowExecution({
        namespace: client.client.options.namespace,
        execution: { workflowId },
      });
      if (response.workflowExecutionInfo?.status !== 1) {
        runId = response.workflowExecutionInfo?.execution?.runId || undefined;
        if (!runId) {
          throw new HandlerError(HandlerErrorType.INTERNAL, 'Closed workflow has no run ID');
        }
        const result = await client.client.workflow
          .getHandle(workflowId, runId)
          .getUpdateHandle(action.update.updateId)
          .result();
        await linkCompletedUpdate(ctx, client, workflowId, runId, action.update.updateId);
        return TemporalOperationResult.sync(resultAsRawValue(result));
      }
    }
    const handle = client.getWorkflowHandle(workflowId, runId);
    const update = handle.update as (
      name: string,
      options: {
        args: unknown[];
        updateId?: string;
        waitForStage: typeof WorkflowUpdateStage.ACCEPTED;
      },
    ) => Promise<TemporalOperationResult<RawValue>>;
    return await update.call(handle, name, {
      args,
      updateId: action.update.updateId || undefined,
      waitForStage: WorkflowUpdateStage.ACCEPTED,
    });
  }
  if (action.query) {
    const handle = client.getWorkflowHandle(workflowId, action.runId || undefined);
    if (action.query.reportState) {
      const state = await handle.query<temporal.omes.kitchen_sink.IWorkflowState>('report_state');
      return TemporalOperationResult.sync(workflowStateResult(state));
    }
    if (action.query.custom) {
      const query = handle.query as (name: string, ...args: unknown[]) => Promise<RawValue>;
      const result = await query.call(
        handle,
        action.query.custom.name ?? '',
        ...(action.query.custom.args ?? []).map((arg) => RawValue.fromPayload(Payload.create(arg))),
      );
      return TemporalOperationResult.sync(result);
    }
    throw new HandlerError(HandlerErrorType.BAD_REQUEST, 'Nexus query has no variant');
  }
  throw new HandlerError(HandlerErrorType.BAD_REQUEST, 'Nexus workflow action has no variant');
}

function isStartOperationContext(
  value: StartOperationContext | TemporalNexusClient,
): value is StartOperationContext {
  return 'requestId' in value && 'outboundLinks' in value;
}

export const kitchenSinkNexusHandler = serviceHandler(kitchenSinkNexusService, {
  execute: new TemporalOperationHandler<INexusOperationRequest, RawValue>({
    start: async (
      arg0: StartOperationContext | TemporalNexusClient,
      arg1: TemporalNexusClient | INexusOperationRequest,
      arg2?: INexusOperationRequest,
    ): Promise<TemporalOperationResult<RawValue>> => {
      // @temporalio/nexus <= 1.28 passes (ctx, client, input); newer versions pass (client, input)
      // and expose requestId via operationInfo() while storing StartOperationContext on the handler context.
      let ctx: StartOperationContext | undefined;
      let client: TemporalNexusClient;
      let input: INexusOperationRequest;
      let requestId: string;
      if (isStartOperationContext(arg0)) {
        ctx = arg0;
        client = arg1 as TemporalNexusClient;
        input = arg2 as INexusOperationRequest;
        requestId = ctx.requestId;
      } else {
        client = arg0;
        input = arg1 as INexusOperationRequest;
        const infoRequestId = (operationInfo() as { requestId?: string }).requestId;
        if (!infoRequestId) {
          throw new HandlerError(
            HandlerErrorType.INTERNAL,
            'Missing Nexus start operation request ID',
          );
        }
        requestId = infoRequestId;
      }

      if (input.workflowAction) {
        return await workflowAction(ctx, requestId, client, input.workflowAction);
      }
      if (input.startActivity) {
        const activity = input.startActivity;
        const [name, args] = activityNameAndArgs(activity);
        return (await client.startActivity(name, {
          id: `nexus-standalone-activity-${requestId}`,
          taskQueue: activity.taskQueue || operationInfo().taskQueue,
          args,
          startToCloseTimeout:
            durationConvertMaybeUndefined(activity.startToCloseTimeout) ?? 30_000,
          scheduleToCloseTimeout: durationConvertMaybeUndefined(activity.scheduleToCloseTimeout),
          retry: retryPolicyFromProto(activity.retryPolicy),
        })) as TemporalOperationResult<RawValue>;
      }
      if (Object.prototype.hasOwnProperty.call(input, 'echo')) {
        return TemporalOperationResult.sync(jsonResult(input.echo ?? ''));
      }
      throw new HandlerError(HandlerErrorType.BAD_REQUEST, 'Nexus request has no supported action');
    },
  }),
});
