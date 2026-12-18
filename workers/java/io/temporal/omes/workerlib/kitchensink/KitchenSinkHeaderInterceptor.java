package io.temporal.omes.workerlib.kitchensink;

import io.temporal.api.common.v1.Payload;
import io.temporal.common.interceptors.Header;
import io.temporal.common.interceptors.WorkerInterceptorBase;
import io.temporal.common.interceptors.WorkflowInboundCallsInterceptor;
import io.temporal.common.interceptors.WorkflowInboundCallsInterceptorBase;
import io.temporal.common.interceptors.WorkflowOutboundCallsInterceptor;
import io.temporal.common.interceptors.WorkflowOutboundCallsInterceptorBase;
import io.temporal.workflow.WorkflowThreadLocal;
import java.util.Map;
import java.util.function.Supplier;

public final class KitchenSinkHeaderInterceptor extends WorkerInterceptorBase {
  private static final WorkflowThreadLocal<Map<String, Payload>> HEADERS =
      WorkflowThreadLocal.withCachedInitial(Map::of);

  static <T> T withHeaders(Map<String, Payload> headers, Supplier<T> call) {
    Map<String, Payload> previous = HEADERS.get();
    HEADERS.set(headers);
    try {
      return call.get();
    } finally {
      HEADERS.set(previous);
    }
  }

  @Override
  public WorkflowInboundCallsInterceptor interceptWorkflow(WorkflowInboundCallsInterceptor next) {
    return new WorkflowInboundCallsInterceptorBase(next) {
      @Override
      public void init(WorkflowOutboundCallsInterceptor outbound) {
        super.init(
            new WorkflowOutboundCallsInterceptorBase(outbound) {
              private void applyHeaders(Header header) {
                header.putAll(HEADERS.get(), false);
              }

              @Override
              public <R> ActivityOutput<R> executeActivity(ActivityInput<R> input) {
                applyHeaders(input.getHeader());
                return super.executeActivity(input);
              }

              @Override
              public <R> LocalActivityOutput<R> executeLocalActivity(LocalActivityInput<R> input) {
                applyHeaders(input.getHeader());
                return super.executeLocalActivity(input);
              }

              @Override
              public <R> ChildWorkflowOutput<R> executeChildWorkflow(ChildWorkflowInput<R> input) {
                applyHeaders(input.getHeader());
                return super.executeChildWorkflow(input);
              }

              @Override
              public SignalExternalOutput signalExternalWorkflow(SignalExternalInput input) {
                applyHeaders(input.getHeader());
                return super.signalExternalWorkflow(input);
              }

              @Override
              public void continueAsNew(ContinueAsNewInput input) {
                applyHeaders(input.getHeader());
                super.continueAsNew(input);
              }
            });
      }
    };
  }
}
