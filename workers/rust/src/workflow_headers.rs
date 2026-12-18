use std::{
    collections::{BTreeMap, HashMap},
    rc::Rc,
};
use temporalio_common::protos::temporal::api::common::v1::Payload;
use temporalio_sdk::{
    WorkflowContextKey,
    workflow_interceptors::{
        CancellableWorkflowOutboundFuture, ContinueAsNewInput, ContinueAsNewResult,
        ScheduleActivityInput, ScheduleActivityResult, ScheduleLocalActivityInput,
        SignalWorkflowInput, SignalWorkflowResult, StartChildWorkflowInput,
        StartChildWorkflowResult, SyncWorkflowInterceptorContext, WorkflowInterceptor,
        WorkflowInterceptorContext, WorkflowNext,
    },
};

pub(crate) struct Headers;

impl WorkflowContextKey for Headers {
    type Value = BTreeMap<String, Payload>;
}

pub(crate) struct PropagateHeaders;

fn propagate(
    headers: &mut HashMap<String, Payload>,
    scoped: Option<Rc<BTreeMap<String, Payload>>>,
) {
    if let Some(scoped) = scoped {
        headers.extend(
            scoped
                .iter()
                .map(|(key, value)| (key.clone(), value.clone())),
        );
    }
}

impl WorkflowInterceptor for PropagateHeaders {
    fn schedule_activity(
        &self,
        ctx: WorkflowInterceptorContext,
        mut input: ScheduleActivityInput,
        next: WorkflowNext<
            'static,
            ScheduleActivityInput,
            CancellableWorkflowOutboundFuture<ScheduleActivityResult>,
        >,
    ) -> CancellableWorkflowOutboundFuture<ScheduleActivityResult> {
        propagate(input.headers_mut(), ctx.context_value::<Headers>());
        next.run(input)
    }

    fn schedule_local_activity(
        &self,
        ctx: WorkflowInterceptorContext,
        mut input: ScheduleLocalActivityInput,
        next: WorkflowNext<
            'static,
            ScheduleLocalActivityInput,
            CancellableWorkflowOutboundFuture<ScheduleActivityResult>,
        >,
    ) -> CancellableWorkflowOutboundFuture<ScheduleActivityResult> {
        propagate(input.headers_mut(), ctx.context_value::<Headers>());
        next.run(input)
    }

    fn start_child_workflow(
        &self,
        ctx: WorkflowInterceptorContext,
        mut input: StartChildWorkflowInput,
        next: WorkflowNext<
            'static,
            StartChildWorkflowInput,
            CancellableWorkflowOutboundFuture<StartChildWorkflowResult>,
        >,
    ) -> CancellableWorkflowOutboundFuture<StartChildWorkflowResult> {
        propagate(input.headers_mut(), ctx.context_value::<Headers>());
        next.run(input)
    }

    fn signal_workflow(
        &self,
        ctx: WorkflowInterceptorContext,
        mut input: SignalWorkflowInput,
        next: WorkflowNext<
            'static,
            SignalWorkflowInput,
            CancellableWorkflowOutboundFuture<SignalWorkflowResult>,
        >,
    ) -> CancellableWorkflowOutboundFuture<SignalWorkflowResult> {
        propagate(input.headers_mut(), ctx.context_value::<Headers>());
        next.run(input)
    }

    fn continue_as_new(
        &self,
        ctx: SyncWorkflowInterceptorContext,
        mut input: ContinueAsNewInput,
        next: WorkflowNext<'static, ContinueAsNewInput, ContinueAsNewResult>,
    ) -> ContinueAsNewResult {
        propagate(input.headers_mut(), ctx.context_value::<Headers>());
        next.run(input)
    }
}
