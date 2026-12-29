import assert from 'node:assert/strict';
import test from 'node:test';
import type { Client } from '@temporalio/client';
import { ClientActionExecutor } from '../../workerlib/kitchensink/client-action-executor';

function executorWithResponses(update: () => Promise<unknown>, query: () => Promise<unknown>) {
  const client = {
    workflow: {
      getHandle: () => ({ executeUpdate: update, query }),
    },
  } as unknown as Client;
  return new ClientActionExecutor(client, 'test-workflow', 'test-task-queue', true);
}

void test('an expected update failure must actually fail', async () => {
  const action = { doUpdate: { custom: { name: 'test-update' }, failureExpected: true } };
  await assert.rejects(
    executorWithResponses(
      async () => undefined,
      async () => undefined,
    ).executeClientSequence({
      actionSets: [{ actions: [action] }],
    }),
    /succeeded although failure was expected/,
  );
  await executorWithResponses(
    async () => {
      throw new Error('rejected');
    },
    async () => undefined,
  ).executeClientSequence({ actionSets: [{ actions: [action] }] });
});

void test('an expected query failure must actually fail', async () => {
  const action = { doQuery: { custom: { name: 'test-query' }, failureExpected: true } };
  await assert.rejects(
    executorWithResponses(
      async () => undefined,
      async () => undefined,
    ).executeClientSequence({
      actionSets: [{ actions: [action] }],
    }),
    /succeeded although failure was expected/,
  );
  await executorWithResponses(
    async () => undefined,
    async () => {
      throw new Error('query rejected');
    },
  ).executeClientSequence({ actionSets: [{ actions: [action] }] });
});

void test('concurrent client actions all run', async () => {
  const seen: string[] = [];
  const client = {
    workflow: {
      getHandle: () => ({
        query: async (name: string) => {
          seen.push(name);
        },
      }),
    },
  } as unknown as Client;
  const executor = new ClientActionExecutor(client, 'test-workflow', 'test-task-queue', true);
  await executor.executeClientSequence({
    actionSets: [
      {
        concurrent: true,
        actions: [
          { doQuery: { custom: { name: 'first' } } },
          { doQuery: { custom: { name: 'second' } } },
        ],
      },
    ],
  });
  assert.deepEqual(seen, ['first', 'second']);
});

void test('describe checks the raw response without decoding memo payloads', async () => {
  let describedWorkflowId = '';
  const client = {
    options: { namespace: 'default' },
    workflowService: {
      describeWorkflowExecution: async (request: {
        namespace: string;
        execution: { workflowId: string };
      }) => {
        assert.equal(request.namespace, 'default');
        describedWorkflowId = request.execution.workflowId;
        return { workflowExecutionInfo: {} };
      },
    },
  } as unknown as Client;
  await new ClientActionExecutor(
    client,
    'test-workflow',
    'test-task-queue',
    true,
  ).executeClientSequence({ actionSets: [{ actions: [{ doDescribe: {} }] }] });
  assert.equal(describedWorkflowId, 'test-workflow');
});

void test('cancel targets the workflow execution and forwards the reason', async () => {
  const reasons: (string | undefined)[] = [];
  const client = {
    options: { namespace: 'default', identity: 'test-client' },
    workflowService: {
      requestCancelWorkflowExecution: async (request: {
        namespace: string;
        identity: string;
        requestId: string;
        workflowExecution: { workflowId: string };
        reason?: string;
      }) => {
        assert.equal(request.namespace, 'default');
        assert.equal(request.identity, 'test-client');
        assert.ok(request.requestId);
        assert.deepEqual(request.workflowExecution, { workflowId: 'test-workflow' });
        reasons.push(request.reason);
        if (request.reason === 'denied') throw new Error('cancel denied');
      },
    },
  } as unknown as Client;
  const executor = new ClientActionExecutor(client, 'test-workflow', 'test-task-queue', true);
  await executor.executeClientSequence({
    actionSets: [{ actions: [{ doCancel: { reason: 'requested' } }, { doCancel: {} }] }],
  });
  assert.deepEqual(reasons, ['requested', undefined]);
  await assert.rejects(
    executor.executeClientSequence({
      actionSets: [{ actions: [{ doCancel: { reason: 'denied' } }] }],
    }),
    /cancel denied/,
  );
});

void test('strict client actions reject an unsupported continue-as-new wait', async () => {
  const executor = executorWithResponses(
    async () => undefined,
    async () => undefined,
  );
  await assert.rejects(
    executor.executeClientSequence({
      actionSets: [{ waitForCurrentRunToFinishAtEnd: true }],
    }),
    /wait_for_current_run_to_finish_at_end is not supported/,
  );
});
