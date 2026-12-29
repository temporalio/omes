import {
  ActivityExecutionDescription,
  ActivityExecutionStatus,
  ActivityHandle,
  Client,
  PendingActivityState,
  WithStartWorkflowOperation,
} from '@temporalio/client';
import { ApplicationFailure } from '@temporalio/common';
import { WorkflowIdConflictPolicy } from '@temporalio/client';
import { randomUUID } from 'node:crypto';
import { setTimeout as delay } from 'node:timers/promises';
import { kitchenSinkNexusService } from './nexus-definition';
import { describePayload, payloadsMatch } from './payloads';
import {
  activityNameAndArgs,
  durationConvert,
  durationConvertMaybeUndefined,
  retryPolicyFromProto,
} from './proto_help';
import { temporal } from './protos/root';
import IClientSequence = temporal.omes.kitchen_sink.IClientSequence;
import IClientActionSet = temporal.omes.kitchen_sink.IClientActionSet;
import IClientAction = temporal.omes.kitchen_sink.IClientAction;
import IDoSignal = temporal.omes.kitchen_sink.IDoSignal;
import IDoUpdate = temporal.omes.kitchen_sink.IDoUpdate;
import IDoQuery = temporal.omes.kitchen_sink.IDoQuery;
import IDoStandaloneActivity = temporal.omes.kitchen_sink.IDoStandaloneActivity;
import IDoStandaloneNexusOperation = temporal.omes.kitchen_sink.IDoStandaloneNexusOperation;
import IDoStandaloneActivityOperatorCommands = temporal.omes.kitchen_sink.IDoStandaloneActivityOperatorCommands;
import IExecuteActivityAction = temporal.omes.kitchen_sink.IExecuteActivityAction;
import CommandType = temporal.omes.kitchen_sink.DoStandaloneActivityOperatorCommands.CommandType;
import NexusOperationRequest = temporal.omes.kitchen_sink.NexusOperationRequest;

const operatorCommandReason = 'omes standalone activity operator command workload';

function isActivityRunning(description: ActivityExecutionDescription): boolean {
  return (
    description.status === ActivityExecutionStatus.RUNNING &&
    description.runState === PendingActivityState.STARTED
  );
}

async function waitForActivityState(
  handle: ActivityHandle,
  matches: (description: ActivityExecutionDescription) => boolean,
  expectedState: string,
): Promise<ActivityExecutionDescription> {
  const deadline = Date.now() + 10_000;
  do {
    const description = await handle.describe();
    if (matches(description)) return description;
    if (
      description.status !== ActivityExecutionStatus.RUNNING &&
      description.status !== ActivityExecutionStatus.PAUSED
    ) {
      throw new Error(
        `Activity ${handle.activityId} closed as ${description.status} while waiting for ${expectedState}`,
      );
    }
    await delay(100);
  } while (Date.now() < deadline);
  throw new Error(`Timed out waiting for activity ${handle.activityId} to be ${expectedState}`);
}

export class ClientActionExecutor {
  private client: Client;
  private workflowId = '';
  private runId = '';
  private workflowType = 'kitchenSink';
  private workflowInput: any = null;
  private taskQueue;
  private errOnUnimplemented: boolean;

  constructor(client: Client, workflowId: string, taskQueue: string, errOnUnimplemented = false) {
    this.client = client;
    this.workflowId = workflowId;
    this.taskQueue = taskQueue;
    this.errOnUnimplemented = errOnUnimplemented;
  }

  async executeClientSequence(clientSeq?: IClientSequence | null): Promise<void> {
    for (const actionSet of clientSeq?.actionSets || []) {
      await this.executeClientActionSet(actionSet);
    }
  }

  private async executeClientActionSet(actionSet: IClientActionSet): Promise<void> {
    if (actionSet.concurrent) {
      await Promise.all(
        (actionSet.actions ?? []).map((action) => this.executeClientAction(action)),
      );
    } else {
      for (const action of actionSet.actions ?? []) {
        await this.executeClientAction(action);
      }
    }
    if (actionSet.waitAtEnd) {
      await new Promise((resolve) => setTimeout(resolve, durationConvert(actionSet.waitAtEnd)));
    }
    if (actionSet.waitForCurrentRunToFinishAtEnd && this.errOnUnimplemented) {
      throw ApplicationFailure.nonRetryable(
        'wait_for_current_run_to_finish_at_end is not supported in TypeScript client activities',
      );
    }
  }

  private async executeClientAction(action: IClientAction): Promise<void> {
    if (action.doSignal) {
      await this.executeSignalAction(action.doSignal);
    } else if (action.doUpdate) {
      await this.executeUpdateAction(action.doUpdate);
    } else if (action.doQuery) {
      await this.executeQueryAction(action.doQuery);
    } else if (action.doCancel) {
      await this.client.workflowService.requestCancelWorkflowExecution({
        namespace: this.client.options.namespace,
        identity: this.client.options.identity,
        requestId: randomUUID(),
        workflowExecution: { workflowId: this.workflowId },
        reason: action.doCancel.reason ?? undefined,
      });
    } else if (action.doDescribe) {
      // The generated memo may contain an opaque Payload without an encoding.
      // The high-level describe() eagerly decodes memo fields and rejects it.
      const response = await this.client.workflowService.describeWorkflowExecution({
        namespace: this.client.options.namespace,
        execution: { workflowId: this.workflowId },
      });
      if (!response.workflowExecutionInfo) {
        throw new Error(`DescribeWorkflowExecution returned no info for ${this.workflowId}`);
      }
    } else if (action.nestedActions) {
      await this.executeClientActionSet(action.nestedActions);
    } else if (action.doStandaloneNexusOperation) {
      await this.executeStandaloneNexusOperation(action.doStandaloneNexusOperation);
    } else if (action.doStandaloneActivity) {
      await this.executeStandaloneActivity(action.doStandaloneActivity);
    } else if (action.doStandaloneActivityOperatorCommands) {
      await this.executeStandaloneActivityOperatorCommands(
        action.doStandaloneActivityOperatorCommands,
      );
    } else {
      throw new Error('Client action must have a recognized variant');
    }
  }

  private async executeStandaloneNexusOperation(
    action: IDoStandaloneNexusOperation,
  ): Promise<void> {
    const operation = action.operation;
    if (!operation?.input) {
      throw new Error('DoStandaloneNexusOperation requires operation input');
    }
    if (operation.awaitableChoice && !operation.awaitableChoice.waitFinish) {
      throw new Error('Standalone Nexus operation requires the wait_finish awaitable choice');
    }
    if (operation.operation !== kitchenSinkNexusService.operations.execute.name) {
      throw new Error(`Unrecognized kitchen sink Nexus operation: ${operation.operation}`);
    }
    const client = this.client.nexus.createServiceClient({
      endpoint: operation.endpoint ?? '',
      service: kitchenSinkNexusService,
    });
    const result = await client.executeOperation(
      'execute',
      NexusOperationRequest.create(operation.input),
      {
        id: `standalone-nexus-${this.workflowId}-${randomUUID()}`,
        scheduleToCloseTimeout: '90s',
      },
    );
    if (operation.expectedOutput && !payloadsMatch(operation.expectedOutput, result.payload)) {
      throw new Error(
        `Standalone Nexus output mismatch: expected ${describePayload(operation.expectedOutput)}, got ${describePayload(result.payload)}`,
      );
    }
  }

  private async executeSignalAction(signal: IDoSignal): Promise<void> {
    let signalName: string;
    let signalArgs: any;

    if (signal.doSignalActions) {
      signalName = 'do_actions_signal';
      signalArgs = [signal.doSignalActions];
    } else if (signal.custom) {
      signalName = signal.custom.name || '';
      signalArgs = signal.custom.args || [];
    } else {
      throw new Error('DoSignal must have a recognizable variant');
    }

    try {
      if (signal.withStart) {
        const handle = await this.client.workflow.signalWithStart(this.workflowType, {
          workflowId: this.workflowId,
          taskQueue: this.taskQueue,
          args: [this.workflowInput],
          signal: signalName,
          signalArgs,
          workflowIdConflictPolicy: WorkflowIdConflictPolicy.USE_EXISTING,
        });
        this.workflowId = handle.workflowId;
        this.runId = handle.signaledRunId;
      } else {
        const handle = this.client.workflow.getHandle(this.workflowId);
        await handle.signal(signalName, ...signalArgs);
      }
    } catch (error) {
      console.error(`Signal execution failed for ${signalName}:`, error);
      throw error;
    }
  }

  private async executeUpdateAction(update: IDoUpdate): Promise<void> {
    let updateName: string;
    let updateArgs: any;

    if (update.doActions) {
      updateName = 'do_actions_update';
      updateArgs = update.doActions;
    } else if (update.custom) {
      updateName = update.custom.name || '';
      updateArgs = update.custom.args || [];
    } else {
      throw new Error('DoUpdate must have a recognizable variant');
    }

    try {
      if (update.withStart) {
        const startWorkflowOperation = new WithStartWorkflowOperation(this.workflowType, {
          workflowId: this.workflowId,
          taskQueue: this.taskQueue,
          args: [this.workflowInput],
          workflowIdConflictPolicy: WorkflowIdConflictPolicy.USE_EXISTING,
        });
        await this.client.workflow.executeUpdateWithStart(updateName, {
          args: [updateArgs],
          startWorkflowOperation,
          updateId: update.updateId || undefined,
        });
      } else {
        const handle = this.client.workflow.getHandle(this.workflowId);
        await handle.executeUpdate(updateName, {
          args: [updateArgs],
          updateId: update.updateId || undefined,
        });
      }
    } catch (error) {
      console.error(`Update execution failed for ${updateName}:`, error);
      if (!update.failureExpected) {
        throw error;
      }
      return;
    }
    if (update.failureExpected) {
      throw new Error(`Update ${updateName} succeeded although failure was expected`);
    }
  }

  private async executeStandaloneActivity(sa: IDoStandaloneActivity): Promise<void> {
    if (!sa.activity) {
      throw new Error('DoStandaloneActivity.activity is required');
    }
    const handle = await this.startStandaloneActivity(sa.activity);
    await handle.result();
  }

  private startStandaloneActivity(act: IExecuteActivityAction): Promise<ActivityHandle> {
    const [actType, args] = activityNameAndArgs(act);
    return this.client.activity.start(actType, {
      id: `standalone-${this.workflowId}-${randomUUID()}`,
      taskQueue: act.taskQueue || this.taskQueue,
      args,
      scheduleToCloseTimeout: durationConvertMaybeUndefined(act.scheduleToCloseTimeout),
      startToCloseTimeout: durationConvertMaybeUndefined(act.startToCloseTimeout),
      scheduleToStartTimeout: durationConvertMaybeUndefined(act.scheduleToStartTimeout),
      heartbeatTimeout: durationConvertMaybeUndefined(act.heartbeatTimeout),
      retry: retryPolicyFromProto(act.retryPolicy),
    });
  }

  private async executeStandaloneActivityOperatorCommands(
    action: IDoStandaloneActivityOperatorCommands,
  ): Promise<void> {
    if (!action.activity) {
      throw new Error('DoStandaloneActivityOperatorCommands.activity is required');
    }
    const command = action.commandType;
    if (
      command !== CommandType.COMMAND_TYPE_PAUSE &&
      command !== CommandType.COMMAND_TYPE_RESET &&
      command !== CommandType.COMMAND_TYPE_UPDATE
    ) {
      throw new Error(`Unknown standalone activity operator command type: ${command}`);
    }
    const handle = await this.startStandaloneActivity(action.activity);
    try {
      const started = await waitForActivityState(handle, isActivityRunning, 'started');
      switch (command) {
        case CommandType.COMMAND_TYPE_PAUSE:
          await handle.pause({ reason: operatorCommandReason });
          await waitForActivityState(
            handle,
            (d) =>
              d.status === ActivityExecutionStatus.PAUSED &&
              d.runState === PendingActivityState.PAUSED,
            'paused',
          );
          await handle.unpause({ reason: operatorCommandReason });
          await waitForActivityState(handle, isActivityRunning, 'resumed');
          break;
        case CommandType.COMMAND_TYPE_RESET: {
          const previousStart = started.lastStartedTime;
          if (!previousStart) throw new Error('Started activity is missing its last started time');
          await this.client.workflowService.resetActivityExecution({
            namespace: this.client.options.namespace,
            activityId: handle.activityId,
            runId: handle.runId,
            identity: this.client.options.identity,
            resourceId: `activity:${handle.activityId}`,
            requestId: randomUUID(),
            resetHeartbeat: true,
          });
          await waitForActivityState(
            handle,
            (d) =>
              isActivityRunning(d) &&
              d.attempt === 1 &&
              d.lastStartedTime !== undefined &&
              d.lastStartedTime > previousStart,
            'restarted',
          );
          break;
        }
        case CommandType.COMMAND_TYPE_UPDATE: {
          const heartbeatTimeout = 4000;
          const updated = await handle.updateOptions({ heartbeatTimeout });
          if (updated.heartbeatTimeout !== heartbeatTimeout) {
            throw new Error(
              `Activity heartbeat timeout update returned ${updated.heartbeatTimeout}, expected ${heartbeatTimeout}`,
            );
          }
          break;
        }
      }
    } catch (error) {
      await handle.terminate('omes operator command cleanup').catch(() => undefined);
      throw error;
    }
    await handle.result();
  }

  private async executeQueryAction(query: IDoQuery): Promise<void> {
    if (!query.reportState && !query.custom) {
      throw new Error('DoQuery must have a recognizable variant');
    }
    try {
      if (query.reportState) {
        const handle = this.client.workflow.getHandle(this.workflowId);
        await handle.query('report_state', null);
      } else if (query.custom) {
        const handle = this.client.workflow.getHandle(this.workflowId);
        const queryArgs = query.custom.args || [];
        await handle.query(query.custom.name || '', ...queryArgs);
      }
    } catch (error: unknown) {
      if (!query.failureExpected) {
        throw error;
      }
      return;
    }
    if (query.failureExpected) {
      throw new Error('Query succeeded although failure was expected');
    }
  }
}
