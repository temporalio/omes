import type { Headers } from '@temporalio/common';
import { AsyncLocalStorage, type WorkflowInterceptorsFactory } from '@temporalio/workflow';

const commandHeaders = new AsyncLocalStorage<Headers>();

export function withHeaders<T>(headers: Headers, command: () => T): T {
  return Object.keys(headers).length ? commandHeaders.run(headers, command) : command();
}

function attachHeaders<T extends { readonly headers: Headers }, R>(
  input: T,
  next: (input: T) => R,
): R {
  const headers = commandHeaders.getStore();
  return next(headers ? { ...input, headers: { ...input.headers, ...headers } } : input);
}

export const interceptors: WorkflowInterceptorsFactory = () => ({
  outbound: [
    {
      scheduleActivity: attachHeaders,
      scheduleLocalActivity: attachHeaders,
      startChildWorkflowExecution: attachHeaders,
      continueAsNew: attachHeaders,
      signalWorkflow: attachHeaders,
    },
  ],
});
