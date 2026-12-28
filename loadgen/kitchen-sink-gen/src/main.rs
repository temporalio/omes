mod protos;

use crate::protos::temporal::omes::kitchen_sink::{
    ActivityCancellationType, ChildWorkflowCancellationType, ContinueAsNewAction,
};
use crate::protos::temporal::{
    api::common::v1::{Memo, Payload, Payloads, Priority as ProtoPriority, RetryPolicy},
    api::failure::v1::Failure,
    omes::kitchen_sink::{
        action, awaitable_choice, client_action, do_actions_update, do_query, do_signal,
        do_signal::do_signal_actions,
        do_signal::DoSignalActions,
        do_standalone_activity_operator_commands, do_update, execute_activity_action,
        execute_activity_action::{
            ClientActivity, HeartbeatTimeoutActivity, PayloadActivity, RetryableErrorActivity,
            TimeoutActivity,
        },
        nexus_operation_request, nexus_workflow_action, with_start_client_action, Action,
        ActionSet, AwaitPendingActions, AwaitWorkflowState, AwaitableChoice, CancelWorkflowAction,
        ClientAction, ClientActionSet, ClientSequence, DoCancel, DoDescribe, DoQuery, DoSignal,
        DoStandaloneActivity, DoStandaloneActivityOperatorCommands, DoStandaloneNexusOperation,
        DoUpdate, ExecuteActivityAction, ExecuteChildWorkflowAction, ExecuteNexusOperation,
        HandlerInvocation, NexusOperationRequest, NexusWorkflowAction, NexusWorkflowStartOptions,
        RemoteActivityOptions, ReturnErrorAction, ReturnResultAction, SendSignalAction,
        SetPatchMarkerAction, TestInput, TimerAction, UpsertMemoAction,
        UpsertSearchAttributesAction, WithStartClientAction, WorkflowCancelBehavior, WorkflowInput,
        WorkflowState,
    },
};
use anyhow::Error;
use arbitrary::{Arbitrary, Unstructured};
use clap::Parser;
use prost::Message;
use rand::{Rng, SeedableRng};
use std::{
    cell::RefCell, collections::HashMap, io::Write, ops::RangeInclusive, path::PathBuf,
    time::Duration,
};

/// A tool for generating client actions and inputs to the kitchen sink workflows in omes.
#[derive(Parser, Debug)]
#[command(author, version, about, long_about = None)]
struct Args {
    #[command(subcommand)]
    command: Command,
}

#[derive(clap::Subcommand, Debug)]
enum Command {
    /// Generate test input.
    Generate(GenerateCmd),
    /// Generate the standard example test input, useful for testing kitchen sink implementations
    /// with a reasonably small input.
    Example(ExampleCmd),
}

#[derive(clap::Args, Debug)]
struct GenerateCmd {
    /// Use the specified seed as input, guaranteeing the same output as any invocation of the tool
    /// which used the same seed.
    #[arg(short, long)]
    explicit_seed: Option<u64>,

    /// Do not generate Nexus workflow actions for workers without Nexus support.
    #[arg(long)]
    disable_nexus: bool,

    /// Do not add memo to generated child workflows.
    #[arg(long)]
    disable_child_memo: bool,

    #[command(flatten)]
    proto_output: OutputConfig,

    /// When specified, override the generator configuration with the JSON config in the specified
    /// file.
    #[arg(long)]
    generator_config_override: Option<PathBuf>,

    /// Nexus endpoint name for generated nexus operations.
    #[arg(long)]
    nexus_endpoint: String,

    /// Generate workflow cancellation scenarios (client DoCancel and detached cleanup on cancel).
    #[arg(long)]
    enable_workflow_cancellation: bool,
}

#[derive(Debug, serde::Serialize, serde::Deserialize)]
struct GeneratorConfig {
    /// The maximum number of client action sets that will be generated.
    max_client_action_sets: usize,
    /// The maximum number of actions in a single client action set.
    max_client_actions_per_set: usize,
    /// The maximum number of actions in an action set (in the workflow context).
    max_actions_per_set: usize,
    /// The max timer duration
    max_timer: Duration,
    /// Max size in bytes that a payload will be
    max_payload_size: usize,
    /// The maximum time that a client action set will wait at the end of the set before moving on
    /// to the next set.
    max_client_action_set_wait: Duration,
    /// How likely various actions are to be generated
    action_chances: ActionChances,
    /// Maximum number of initial actions in a workflow input
    max_initial_actions: usize,
    /// Whether to generate local activities
    local_activities: bool,
    /// Server-gated standalone activity and Nexus client commands.
    #[serde(default)]
    enable_standalone_commands: bool,
    /// Include the fixed Nexus lifecycle client action set when Nexus actions have weight.
    #[serde(default = "default_true")]
    enable_nexus_actions: bool,
    /// Generate external workflow signal and cancellation from Python workflows.
    #[serde(default)]
    enable_external_workflow_commands: bool,
    /// Await randomly generated Nexus workflow starts to avoid leaving operations unfinished.
    #[serde(default)]
    await_generated_nexus_starts: bool,
    /// Generate workflow cancellation scenarios (client DoCancel and detached cleanup on cancel).
    #[serde(default)]
    enable_workflow_cancellation: bool,
}

impl Default for GeneratorConfig {
    fn default() -> Self {
        Self {
            max_client_action_sets: 250,
            max_client_actions_per_set: 5,
            max_actions_per_set: 5,
            max_timer: Duration::from_secs(1),
            max_payload_size: 256,
            max_client_action_set_wait: Duration::from_secs(1),
            action_chances: Default::default(),
            max_initial_actions: 10,
            local_activities: false,
            enable_standalone_commands: false,
            enable_nexus_actions: true,
            enable_external_workflow_commands: false,
            await_generated_nexus_starts: false,
            enable_workflow_cancellation: false,
        }
    }
}

fn default_true() -> bool {
    true
}

#[derive(clap::Args, Debug)]
struct ExampleCmd {
    #[command(flatten)]
    proto_output: OutputConfig,
}

#[derive(clap::Args, Debug, Clone)]
struct OutputConfig {
    /// Output goes to stdout, this is the default.
    #[clap(long, default_value_t = true)]
    use_stdout: bool,
    /// Output goes to the provided file path as protobuf binary. Not exclusive with stdout. Both
    /// may be used if desired.
    #[clap(long)]
    output_path: Option<PathBuf>,
    /// Output will be in Rust debug format if set true. JSON is obnoxious to use with prost at
    /// the moment, and this option is really meant for human inspection.
    #[clap(long, default_value_t = false)]
    debug: bool,
}

/// The relative likelihood of each action type being generated as floats which must sum to exactly
/// 100.
#[derive(Clone, Debug, serde::Serialize, serde::Deserialize)]
struct ActionChances {
    timer: f32,
    activity: f32,
    child_workflow: f32,
    patch_marker: f32,
    set_workflow_state: f32,
    await_workflow_state: f32,
    upsert_memo: f32,
    upsert_search_attributes: f32,
    nested_action_set: f32,
    nexus_operation: f32,
}
impl Default for ActionChances {
    fn default() -> Self {
        Self {
            timer: 20.0,
            activity: 20.0,
            child_workflow: 20.0,
            nested_action_set: 10.0,
            patch_marker: 2.5,
            set_workflow_state: 2.5,
            await_workflow_state: 2.5,
            upsert_memo: 2.5,
            upsert_search_attributes: 2.5,
            nexus_operation: 17.5,
        }
    }
}
impl ActionChances {
    fn verify(&self) -> bool {
        let sum = self.timer
            + self.activity
            + self.child_workflow
            + self.patch_marker
            + self.set_workflow_state
            + self.await_workflow_state
            + self.upsert_memo
            + self.upsert_search_attributes
            + self.nested_action_set
            + self.nexus_operation;
        sum == 100.0
    }
}
macro_rules! define_action_chances {
    ($($field:ident),+) => {
        impl ActionChances {
            pub fn get_field_order(&self) -> Vec<(&'static str, f32)> {
                vec![$((stringify!($field), self.$field),)+]
            }

            $(
                pub fn $field(&self, value: f32) -> bool {
                    let chances = self.get_field_order();
                    let mut lower_bound = 0.0;
                    for (_, chance) in chances.iter().take_while(|(f, _)| *f != stringify!($field)) {
                        lower_bound += chance;
                    }
                    let upper_bound = lower_bound + self.$field;
                    self.$field > 0.0 && value >= lower_bound && value < upper_bound
                }
            )+
        }
    };
}
define_action_chances!(
    timer,
    activity,
    child_workflow,
    nested_action_set,
    patch_marker,
    set_workflow_state,
    await_workflow_state,
    upsert_memo,
    upsert_search_attributes,
    nexus_operation
);

fn main() -> Result<(), Error> {
    let args = Args::parse();
    match args.command {
        Command::Example(ex) => {
            example(ex)?;
        }
        Command::Generate(args) => {
            generate(args)?;
        }
    }

    Ok(())
}

fn example(args: ExampleCmd) -> Result<(), Error> {
    // Initialize context for signal ID generation
    ARB_CONTEXT.set(ArbContext::default());

    let mut example_input = TestInput::default();
    let client_sequence = ClientSequence {
        action_sets: vec![
            ClientActionSet {
                actions: vec![mk_client_signal_action([TimerAction {
                    milliseconds: 100,
                    awaitable_choice: None,
                }
                .into()])],
                concurrent: false,
                wait_at_end: Some(Duration::from_secs(1).try_into().unwrap()),
                wait_for_current_run_to_finish_at_end: false,
            },
            ClientActionSet {
                actions: vec![mk_client_signal_action([
                    TimerAction {
                        milliseconds: 100,
                        awaitable_choice: None,
                    }
                    .into(),
                    ExecuteActivityAction {
                        activity_type: Some(execute_activity_action::ActivityType::Noop(())),
                        start_to_close_timeout: Some(Duration::from_secs(1).try_into().unwrap()),
                        ..Default::default()
                    }
                    .into(),
                    ReturnResultAction {
                        return_this: Some(empty_payload()),
                    }
                    .into(),
                ])],
                ..Default::default()
            },
        ],
    };
    example_input.client_sequence = Some(client_sequence);
    output_proto(example_input, args.proto_output)?;
    Ok(())
}

fn generate(args: GenerateCmd) -> Result<(), Error> {
    let (mut rng, seed) = if let Some(seed) = args.explicit_seed {
        (rand::rngs::StdRng::seed_from_u64(seed), seed)
    } else {
        let mut seed_maker = rand::rngs::StdRng::from_entropy();
        let seed = seed_maker.gen();
        (rand::rngs::StdRng::seed_from_u64(seed), seed)
    };
    eprintln!("Using seed: {}", seed);
    let mut config: GeneratorConfig = if let Some(path) = args.generator_config_override {
        let config_str = std::fs::read_to_string(path)?;
        serde_json::from_str(&config_str)?
    } else {
        GeneratorConfig::default()
    };
    if args.disable_nexus {
        if config.enable_external_workflow_commands {
            return Err(anyhow::anyhow!(
                "external workflow commands require Nexus actions"
            ));
        }
        config.action_chances.timer += config.action_chances.nexus_operation;
        config.action_chances.nexus_operation = 0.0;
    }
    if args.enable_workflow_cancellation {
        config.enable_workflow_cancellation = true;
    }
    if !config.action_chances.verify() {
        return Err(anyhow::anyhow!(
            "ActionChances must sum to exactly 100, got {:?}",
            config.action_chances
        ));
    }
    eprintln!("Using config: {:?}", serde_json::to_string(&config)?);
    let context = ArbContext {
        config,
        nexus_endpoint: args.nexus_endpoint,
        nexus_enabled: !args.disable_nexus,
        disable_child_memo: args.disable_child_memo,
        cur_workflow_state: stable_workflow_state(),
        generating_initial_actions: false,
        action_set_nest_level: 0,
        workflow_on_cancel: None,
    };
    ARB_CONTEXT.set(context);

    let mut raw_dat = [0u8; 1024 * 200];
    rng.fill(&mut raw_dat[..]);
    let mut unstructured = Unstructured::new(&raw_dat);
    let generated_input: TestInput = unstructured.arbitrary()?;
    output_proto(generated_input, args.proto_output)?;
    Ok(())
}

// This is slightly hacky but better than needing to re-implement arbitrary for every stdlib
// container type under the sun so we can attach a context. We know the generator runs in one
// thread.
thread_local! {
    static ARB_CONTEXT: RefCell<ArbContext> = RefCell::new(ArbContext::default());
}

static WF_STATE_FIELD_VALUE: &str = "x";
static WF_STABLE_STATE_KEY: &str = "0";
static WF_TYPE_NAME: &str = "kitchenSink";

fn stable_workflow_state() -> WorkflowState {
    WorkflowState {
        kvs: HashMap::from([(
            WF_STABLE_STATE_KEY.to_string(),
            WF_STATE_FIELD_VALUE.to_string(),
        )]),
    }
}

#[derive(Default)]
struct ArbContext {
    disable_child_memo: bool,
    config: GeneratorConfig,
    nexus_endpoint: String,
    nexus_enabled: bool,
    cur_workflow_state: WorkflowState,
    generating_initial_actions: bool,
    action_set_nest_level: usize,
    workflow_on_cancel: Option<WorkflowCancelBehavior>,
}

impl<'a> Arbitrary<'a> for TestInput {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let cancel_enabled = ARB_CONTEXT.with_borrow(|c| c.config.enable_workflow_cancellation);
        let cancel_plan = if cancel_enabled {
            let swallow_cancel: bool = u.arbitrary()?;
            let on_cancel = workflow_cancel_behavior(u, swallow_cancel)?;
            ARB_CONTEXT.with_borrow_mut(|c| c.workflow_on_cancel = Some(on_cancel.clone()));
            Some((swallow_cancel, on_cancel))
        } else {
            ARB_CONTEXT.with_borrow_mut(|c| c.workflow_on_cancel = None);
            None
        };

        let result = (|| {
            // We always want a client sequence
            let mut client_sequence: ClientSequence = u.arbitrary()?;

            // Sometimes we want a with-start client action
            let with_start_action = if u.ratio(80, 100)? {
                None
            } else {
                Some(WithStartClientAction::arbitrary(u)?)
            };

            // Client actions are generated first, so cur_workflow_state may contain keys
            // that only a later signal will set. An initial action waiting for one of
            // those keys can block the workflow before it consumes main-queued signals.
            ARB_CONTEXT.with_borrow_mut(|c| c.generating_initial_actions = true);
            let workflow_input: arbitrary::Result<Option<WorkflowInput>> = u.arbitrary();
            ARB_CONTEXT.with_borrow_mut(|c| c.generating_initial_actions = false);
            let mut workflow_input = workflow_input?.unwrap_or_default();
            // State snapshots generated in concurrent client actions can be applied
            // out of order. All of them contain this key, and it is present before
            // client actions begin, so state waits cannot depend on a later action.
            workflow_input.initial_actions.insert(
                0,
                mk_action_set([action::Variant::SetWorkflowState(stable_workflow_state())]),
            );
            workflow_input.expected_signal_count = 1;
            workflow_input.expected_signal_ids = vec![1];
            if let Some((_, ref on_cancel)) = cancel_plan {
                workflow_input.on_cancel = Some(on_cancel.clone());
            }

            let mut ti = Self {
                workflow_input: Some(workflow_input),
                client_sequence: None,
                with_start_action,
                expect_workflow_canceled: false,
            };
            if ARB_CONTEXT.with_borrow(|c| {
                c.nexus_enabled
                    && c.config.enable_nexus_actions
                    && c.config.action_chances.nexus_operation > 0.0
            }) {
                client_sequence
                    .action_sets
                    .insert(0, nexus_lifecycle_set(u)?);
            }
            if ARB_CONTEXT.with_borrow(|c| c.config.enable_external_workflow_commands) {
                client_sequence
                    .action_sets
                    .insert(0, external_workflow_commands_set(u)?);
            }
            if cancel_enabled {
                client_sequence
                    .action_sets
                    .insert(0, workflow_cancellation_child_set(u)?);
            }
            client_sequence.action_sets.insert(0, signal_dedup_set());
            if ARB_CONTEXT.with_borrow(|c| c.config.enable_standalone_commands) {
                client_sequence.action_sets.insert(
                    0,
                    standalone_command_set(ARB_CONTEXT.with_borrow(|c| c.nexus_enabled)),
                );
            }

            if let Some((swallow_cancel, _)) = cancel_plan {
                let reason = if u.arbitrary()? {
                    "fuzzer requested cancellation".to_string()
                } else {
                    String::new()
                };
                client_sequence.action_sets.push(ClientActionSet {
                    actions: vec![ClientAction {
                        variant: Some(client_action::Variant::DoCancel(DoCancel { reason })),
                    }],
                    ..Default::default()
                });
                ti.expect_workflow_canceled = !swallow_cancel;
            } else {
                // Finally, return at the end
                client_sequence.action_sets.push(ClientActionSet {
                    actions: vec![mk_client_signal_action([ReturnResultAction {
                        return_this: Some(empty_payload()),
                    }
                    .into()])],
                    ..Default::default()
                });
            }
            ti.client_sequence = Some(client_sequence);
            Ok(ti)
        })();

        ARB_CONTEXT.with_borrow_mut(|c| c.workflow_on_cancel = None);
        result
    }
}

fn workflow_cancel_behavior(
    u: &mut Unstructured<'_>,
    swallow_cancel: bool,
) -> arbitrary::Result<WorkflowCancelBehavior> {
    Ok(WorkflowCancelBehavior {
        cleanup_actions: Some(mk_action_set([
            action::Variant::Timer(TimerAction {
                milliseconds: u.int_in_range(1..=100)?,
                awaitable_choice: None,
            }),
            action::Variant::ExecActivity(ExecuteActivityAction {
                activity_type: Some(execute_activity_action::ActivityType::Noop(())),
                start_to_close_timeout: Some(Duration::from_secs(5).try_into().unwrap()),
                ..Default::default()
            }),
        ])),
        swallow_cancel,
    })
}

fn workflow_cancellation_child_set(u: &mut Unstructured<'_>) -> arbitrary::Result<ClientActionSet> {
    let child_input = WorkflowInput {
        initial_actions: vec![mk_action_set([
            action::Variant::Timer(TimerAction {
                milliseconds: 30_000,
                awaitable_choice: Some(AwaitableChoice {
                    condition: Some(awaitable_choice::Condition::WaitFinish(())),
                }),
            }),
            action::Variant::ReturnResult(ReturnResultAction {
                return_this: Some(empty_payload()),
            }),
        ])],
        on_cancel: Some(workflow_cancel_behavior(u, false)?),
        ..Default::default()
    };
    let child_action = action::Variant::ExecChildWorkflow(ExecuteChildWorkflowAction {
        workflow_type: WF_TYPE_NAME.to_string(),
        input: vec![to_proto_payload(
            child_input,
            "temporal.omes.kitchen_sink.WorkflowInput",
        )],
        cancellation_type: ChildWorkflowCancellationType::ChildWfWaitCancellationCompleted as i32,
        awaitable_choice: Some(AwaitableChoice {
            condition: Some(awaitable_choice::Condition::CancelAfterStarted(())),
        }),
        workflow_execution_timeout: Some(Duration::from_secs(120).try_into().unwrap()),
        workflow_run_timeout: Some(Duration::from_secs(60).try_into().unwrap()),
        workflow_task_timeout: Some(Duration::from_secs(10).try_into().unwrap()),
        memo: if ARB_CONTEXT.with_borrow(|c| c.disable_child_memo) {
            HashMap::new()
        } else {
            HashMap::from([("fuzzer-child".to_string(), json_payload("cancel-child"))])
        },
        retry_policy: Some(RetryPolicy {
            maximum_attempts: 1,
            initial_interval: Some(Duration::from_secs(1).try_into().unwrap()),
            backoff_coefficient: 2.0,
            ..Default::default()
        }),
        ..Default::default()
    });
    Ok(ClientActionSet {
        // Use an update rather than a fire-and-forget signal so the client waits
        // for the child workflow cancellation to finish before sending DoCancel.
        actions: vec![ClientAction {
            variant: Some(client_action::Variant::DoUpdate(DoUpdate {
                variant: Some(do_update::Variant::DoActions(
                    Some(do_actions_update::Variant::DoActions(mk_action_set([
                        child_action,
                    ])))
                    .into(),
                )),
                ..Default::default()
            })),
        }],
        ..Default::default()
    })
}

fn signal_dedup_set() -> ClientActionSet {
    let signal = |action| ClientAction {
        variant: Some(client_action::Variant::DoSignal(DoSignal {
            variant: Some(do_signal::Variant::DoSignalActions(DoSignalActions {
                signal_id: 1,
                variant: Some(do_signal_actions::Variant::DoActionsInMain(mk_action_set(
                    [action],
                ))),
            })),
            with_start: false,
        })),
    };
    ClientActionSet {
        actions: vec![
            signal(action::Variant::Timer(TimerAction {
                milliseconds: 0,
                ..Default::default()
            })),
            signal(action::Variant::ReturnError(ReturnErrorAction {
                failure: Some(Failure {
                    message: "duplicate signal was executed".to_string(),
                    ..Default::default()
                }),
            })),
        ],
        ..Default::default()
    }
}

fn external_workflow_commands_set(u: &mut Unstructured<'_>) -> arbitrary::Result<ClientActionSet> {
    let workflow_id = format!("external-fuzz-target-{}", u.arbitrary::<u64>()?);
    let start = action::Variant::NexusOperation(ExecuteNexusOperation {
        endpoint: ARB_CONTEXT.with_borrow(|c| c.nexus_endpoint.clone()),
        operation: "execute".to_string(),
        input: Some(NexusOperationRequest {
            action: Some(nexus_operation_request::Action::WorkflowAction(
                NexusWorkflowAction {
                    workflow_id: workflow_id.clone(),
                    start_options: Some(NexusWorkflowStartOptions {
                        workflow_input: Some(WorkflowInput {
                            initial_actions: vec![mk_action_set([
                                action::Variant::Timer(TimerAction {
                                    milliseconds: 30_000,
                                    awaitable_choice: Some(AwaitableChoice {
                                        condition: Some(
                                            awaitable_choice::Condition::WaitFinish(()),
                                        ),
                                    }),
                                }),
                                action::Variant::ReturnResult(ReturnResultAction {
                                    return_this: Some(empty_payload()),
                                }),
                            ])],
                            ..Default::default()
                        }),
                        ..Default::default()
                    }),
                    action: Some(nexus_workflow_action::Action::Signal(DoSignal {
                        variant: Some(do_signal::Variant::DoSignalActions(DoSignalActions {
                            variant: Some(do_signal_actions::Variant::DoActions(mk_action_set([]))),
                            ..Default::default()
                        })),
                        with_start: true,
                    })),
                    ..Default::default()
                },
            )),
        }),
        awaitable_choice: Some(AwaitableChoice {
            condition: Some(awaitable_choice::Condition::WaitFinish(())),
        }),
        expected_output: Some(json_payload(&workflow_id)),
    });
    let signal = action::Variant::SendSignal(SendSignalAction {
        workflow_id: workflow_id.clone(),
        signal_name: "do_actions_signal".to_string(),
        arg: Some(to_proto_payload(
            DoSignalActions {
                variant: Some(do_signal_actions::Variant::DoActions(mk_action_set([
                    action::Variant::Timer(TimerAction {
                        milliseconds: 0,
                        ..Default::default()
                    }),
                ]))),
                ..Default::default()
            },
            "temporal.omes.kitchen_sink.DoSignal.DoSignalActions",
        )),
        awaitable_choice: Some(AwaitableChoice {
            condition: Some(awaitable_choice::Condition::WaitFinish(())),
        }),
        ..Default::default()
    });
    Ok(ClientActionSet {
        actions: vec![mk_client_signal_action([
            start,
            signal,
            action::Variant::CancelWorkflow(CancelWorkflowAction {
                workflow_id,
                ..Default::default()
            }),
            action::Variant::AwaitPendingActions(AwaitPendingActions {}),
        ])],
        ..Default::default()
    })
}

fn standalone_command_set(nexus_enabled: bool) -> ClientActionSet {
    let echo = ClientAction {
        variant: Some(client_action::Variant::DoStandaloneNexusOperation(
            DoStandaloneNexusOperation {
                operation: Some(ExecuteNexusOperation {
                    endpoint: ARB_CONTEXT.with_borrow(|c| c.nexus_endpoint.clone()),
                    operation: "execute".to_string(),
                    input: Some(NexusOperationRequest {
                        action: Some(nexus_operation_request::Action::Echo(
                            "standalone-echo".to_string(),
                        )),
                    }),
                    awaitable_choice: Some(AwaitableChoice {
                        condition: Some(awaitable_choice::Condition::WaitFinish(())),
                    }),
                    expected_output: Some(json_payload("standalone-echo")),
                }),
            },
        )),
    };
    let activity = ClientAction {
        variant: Some(client_action::Variant::DoStandaloneActivity(
            DoStandaloneActivity {
                activity: Some(ExecuteActivityAction {
                    activity_type: Some(execute_activity_action::ActivityType::Noop(())),
                    start_to_close_timeout: Some(Duration::from_secs(10).try_into().unwrap()),
                    ..Default::default()
                }),
            },
        )),
    };
    if !nexus_enabled {
        return ClientActionSet {
            actions: vec![activity],
            ..Default::default()
        };
    }
    let nexus_activity = ClientAction {
        variant: Some(client_action::Variant::DoStandaloneNexusOperation(
            DoStandaloneNexusOperation {
                operation: Some(ExecuteNexusOperation {
                    endpoint: ARB_CONTEXT.with_borrow(|c| c.nexus_endpoint.clone()),
                    operation: "execute".to_string(),
                    input: Some(NexusOperationRequest {
                        action: Some(nexus_operation_request::Action::StartActivity(
                            ExecuteActivityAction {
                                activity_type: Some(
                                    execute_activity_action::ActivityType::Noop(()),
                                ),
                                start_to_close_timeout: Some(
                                    Duration::from_secs(10).try_into().unwrap(),
                                ),
                                ..Default::default()
                            },
                        )),
                    }),
                    awaitable_choice: Some(AwaitableChoice {
                        condition: Some(awaitable_choice::Condition::WaitFinish(())),
                    }),
                    ..Default::default()
                }),
            },
        )),
    };
    let operator_activity = ExecuteActivityAction {
        activity_type: Some(execute_activity_action::ActivityType::Heartbeat(
            HeartbeatTimeoutActivity {
                fail_attempts: 0,
                success_duration: Some(Duration::from_secs(5).try_into().unwrap()),
                heartbeat_interval: Some(Duration::from_millis(100).try_into().unwrap()),
                ..Default::default()
            },
        )),
        schedule_to_close_timeout: Some(Duration::from_secs(20).try_into().unwrap()),
        start_to_close_timeout: Some(Duration::from_secs(10).try_into().unwrap()),
        heartbeat_timeout: Some(Duration::from_secs(2).try_into().unwrap()),
        retry_policy: Some(RetryPolicy {
            maximum_attempts: 2,
            initial_interval: Some(Duration::from_millis(100).try_into().unwrap()),
            backoff_coefficient: 2.0,
            ..Default::default()
        }),
        ..Default::default()
    };
    let mut actions = vec![echo, activity, nexus_activity];
    for command in [
        do_standalone_activity_operator_commands::CommandType::Pause,
        do_standalone_activity_operator_commands::CommandType::Reset,
        do_standalone_activity_operator_commands::CommandType::Update,
    ] {
        actions.push(ClientAction {
            variant: Some(
                client_action::Variant::DoStandaloneActivityOperatorCommands(
                    DoStandaloneActivityOperatorCommands {
                        activity: Some(operator_activity.clone()),
                        command_type: command as i32,
                    },
                ),
            ),
        });
    }
    ClientActionSet {
        actions,
        ..Default::default()
    }
}

// A known workflow target lets Nexus query, update, and signal exercise successful
// results without depending on the random client sequence's ordering.
fn nexus_lifecycle_set(u: &mut Unstructured<'_>) -> arbitrary::Result<ClientActionSet> {
    let endpoint = ARB_CONTEXT.with_borrow(|c| c.nexus_endpoint.clone());
    let workflow_id = format!("nexus-fuzz-target-{}", u.arbitrary::<u64>()?);
    let base_state = stable_workflow_state();
    let mut waited_state = base_state.clone();
    waited_state
        .kvs
        .insert("2".to_string(), WF_STATE_FIELD_VALUE.to_string());
    let mut updated_state = waited_state.clone();
    updated_state
        .kvs
        .insert("1".to_string(), WF_STATE_FIELD_VALUE.to_string());
    let request = |workflow_action: NexusWorkflowAction,
                   condition: awaitable_choice::Condition,
                   expected_output: Option<Payload>| {
        action::Variant::NexusOperation(ExecuteNexusOperation {
            endpoint: endpoint.clone(),
            operation: "execute".to_string(),
            input: Some(NexusOperationRequest {
                action: Some(nexus_operation_request::Action::WorkflowAction(
                    workflow_action,
                )),
            }),
            awaitable_choice: Some(AwaitableChoice {
                condition: Some(condition),
            }),
            expected_output,
        })
    };

    let start = request(
        NexusWorkflowAction {
            workflow_id: workflow_id.clone(),
            start_options: Some(NexusWorkflowStartOptions {
                workflow_input: Some(WorkflowInput {
                    initial_actions: vec![
                        mk_action_set([action::Variant::SetWorkflowState(base_state.clone())]),
                        ActionSet {
                            actions: vec![
                                Action {
                                    variant: Some(action::Variant::AwaitWorkflowState(
                                        AwaitWorkflowState {
                                            key: "2".to_string(),
                                            value: WF_STATE_FIELD_VALUE.to_string(),
                                        },
                                    )),
                                },
                                Action {
                                    variant: Some(action::Variant::NestedActionSet(mk_action_set(
                                        [
                                            action::Variant::Timer(TimerAction {
                                                milliseconds: 100,
                                                awaitable_choice: Some(AwaitableChoice {
                                                    condition: Some(
                                                        awaitable_choice::Condition::WaitFinish(()),
                                                    ),
                                                }),
                                            }),
                                            action::Variant::SetWorkflowState(waited_state),
                                        ],
                                    ))),
                                },
                            ],
                            concurrent: true,
                        },
                    ],
                    ..Default::default()
                }),
                ..Default::default()
            }),
            action: Some(nexus_workflow_action::Action::Start(())),
            ..Default::default()
        },
        awaitable_choice::Condition::WaitStarted(()),
        None,
    );
    let query = request(
        NexusWorkflowAction {
            workflow_id: workflow_id.clone(),
            action: Some(nexus_workflow_action::Action::Query(DoQuery {
                variant: Some(do_query::Variant::ReportState(Payloads::default())),
                ..Default::default()
            })),
            ..Default::default()
        },
        awaitable_choice::Condition::WaitFinish(()),
        Some(to_proto_payload(
            updated_state.clone(),
            "temporal.omes.kitchen_sink.WorkflowState",
        )),
    );
    let update = request(
        NexusWorkflowAction {
            workflow_id: workflow_id.clone(),
            action: Some(nexus_workflow_action::Action::Update(DoUpdate {
                variant: Some(do_update::Variant::DoActions(
                    Some(do_actions_update::Variant::DoActions(mk_action_set([
                        action::Variant::AwaitWorkflowState(AwaitWorkflowState {
                            key: "2".to_string(),
                            value: WF_STATE_FIELD_VALUE.to_string(),
                        }),
                        action::Variant::SetWorkflowState(updated_state.clone()),
                    ])))
                    .into(),
                )),
                ..Default::default()
            })),
            ..Default::default()
        },
        awaitable_choice::Condition::WaitFinish(()),
        Some(to_proto_payload(
            updated_state,
            "temporal.omes.kitchen_sink.WorkflowState",
        )),
    );
    let signal = request(
        NexusWorkflowAction {
            workflow_id: workflow_id.clone(),
            action: Some(nexus_workflow_action::Action::Signal(DoSignal {
                variant: Some(do_signal::Variant::DoSignalActions(DoSignalActions {
                    variant: Some(do_signal_actions::Variant::DoActionsInMain(mk_action_set(
                        [action::Variant::ReturnResult(ReturnResultAction {
                            return_this: Some(empty_payload()),
                        })],
                    ))),
                    ..Default::default()
                })),
                ..Default::default()
            })),
            ..Default::default()
        },
        awaitable_choice::Condition::WaitFinish(()),
        Some(json_payload(&workflow_id)),
    );

    Ok(ClientActionSet {
        actions: vec![mk_client_signal_action([
            start,
            update,
            query,
            signal,
            action::Variant::AwaitPendingActions(AwaitPendingActions {}),
        ])],
        ..Default::default()
    })
}

impl<'a> Arbitrary<'a> for WorkflowInput {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let num_actions = 1..=ARB_CONTEXT.with_borrow(|c| c.config.max_initial_actions);
        let initial_actions = vec_of_size(u, num_actions)?;
        Ok(Self {
            initial_actions,
            // Signal ID tracking fields are initialized empty and populated by the workflow during execution.
            // expected_signal_ids: Populated by workflow to track which signal IDs should be received.
            // received_signal_ids: Populated by workflow as signals arrive; copied to new workflow on continue-as-new.
            expected_signal_count: 0,
            expected_signal_ids: vec![],
            received_signal_ids: vec![],
            on_cancel: None,
        })
    }
}

impl<'a> Arbitrary<'a> for ClientSequence {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let num_action_sets = 1..=ARB_CONTEXT.with_borrow(|c| c.config.max_client_action_sets);
        let action_sets = vec_of_size(u, num_action_sets)?;
        Ok(Self { action_sets })
    }
}

impl<'a> Arbitrary<'a> for ClientActionSet {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let nest_level = ARB_CONTEXT.with_borrow_mut(|c| {
            c.action_set_nest_level += 1;
            c.action_set_nest_level
        });
        // Small chance of continuing as new
        let action_set = if nest_level == 1 && u.ratio(1, 100)? {
            let actions = vec![mk_client_signal_action([ContinueAsNewAction {
                workflow_type: WF_TYPE_NAME.to_string(),
                // A generated client sequence can run for several minutes after
                // continue-as-new. Keep this above the scenario deadline.
                workflow_run_timeout: Some(Duration::from_secs(600).try_into().unwrap()),
                workflow_task_timeout: Some(Duration::from_secs(10).try_into().unwrap()),
                memo: HashMap::from([("fuzzer-run".to_string(), json_payload("continued"))]),
                retry_policy: Some(RetryPolicy {
                    maximum_attempts: 1,
                    initial_interval: Some(Duration::from_secs(1).try_into().unwrap()),
                    backoff_coefficient: 2.0,
                    ..Default::default()
                }),
                arguments: vec![to_proto_payload(
                    WorkflowInput {
                        initial_actions: vec![mk_action_set([action::Variant::SetWorkflowState(
                            ARB_CONTEXT.with_borrow(|c| c.cur_workflow_state.clone()),
                        )])],
                        expected_signal_count: 0,
                        expected_signal_ids: vec![],
                        received_signal_ids: vec![],
                        on_cancel: ARB_CONTEXT.with_borrow(|c| c.workflow_on_cancel.clone()),
                    },
                    "temporal.omes.kitchen_sink.WorkflowInput",
                )],
                ..Default::default()
            }
            .into()])];
            Self {
                actions,
                wait_for_current_run_to_finish_at_end: true,
                ..Default::default()
            }
        } else {
            let num_actions = 1..=ARB_CONTEXT.with_borrow(|c| c.config.max_client_actions_per_set);
            Self {
                actions: vec_of_size(u, num_actions)?,
                concurrent: u.arbitrary()?,
                wait_at_end: u.arbitrary::<Option<ClientActionWait>>()?.map(Into::into),
                wait_for_current_run_to_finish_at_end: false,
            }
        };
        ARB_CONTEXT.with_borrow_mut(|c| c.action_set_nest_level -= 1);
        Ok(action_set)
    }
}

impl<'a> Arbitrary<'a> for ClientAction {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        // Too much nesting can lead to very long action sets, which are also very confusing
        // to understand. One level of nesting ought to be sufficient for coverage.
        let can_nest = ARB_CONTEXT.with_borrow(|c| c.action_set_nest_level == 1);
        let action_kind = if can_nest {
            u.int_in_range(0..=4)?
        } else {
            u.int_in_range(0..=3)?
        };
        let variant = match action_kind {
            0 => client_action::Variant::DoSignal(u.arbitrary()?),
            1 => client_action::Variant::DoQuery(u.arbitrary()?),
            2 => client_action::Variant::DoUpdate(u.arbitrary()?),
            3 if can_nest => client_action::Variant::NestedActions(u.arbitrary()?),
            3 => client_action::Variant::DoDescribe(DoDescribe {}),
            4 => client_action::Variant::DoDescribe(DoDescribe {}),
            _ => unreachable!(),
        };
        Ok(Self {
            variant: Some(variant),
        })
    }
}

impl<'a> Arbitrary<'a> for WithStartClientAction {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let action_kind = u.int_in_range(0..=1)?;
        let variant = match action_kind {
            0 => with_start_client_action::Variant::DoSignal({
                let mut signal_action: DoSignal = u.arbitrary()?;
                signal_action.with_start = true;
                signal_action
            }),
            1 => with_start_client_action::Variant::DoUpdate({
                let mut update_action: DoUpdate = u.arbitrary()?;
                update_action.with_start = true;
                update_action
            }),
            _ => unreachable!(),
        };
        Ok(Self {
            variant: Some(variant),
        })
    }
}

impl<'a> Arbitrary<'a> for DoSignal {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let variant = if u.ratio(95, 100)? {
            // 95% of the time do actions
            // Half of that in the handler half in main
            if u.ratio(50, 100)? {
                do_signal::Variant::DoSignalActions(DoSignalActions {
                    signal_id: 0,
                    variant: Some(do_signal_actions::Variant::DoActions(u.arbitrary()?)),
                })
            } else {
                do_signal::Variant::DoSignalActions(DoSignalActions {
                    signal_id: 0,
                    variant: Some(do_signal_actions::Variant::DoActionsInMain(u.arbitrary()?)),
                })
            }
        } else {
            // Sometimes do a not found signal
            do_signal::Variant::Custom(HandlerInvocation::nonexistent())
        };
        Ok(Self {
            variant: Some(variant),
            with_start: u.arbitrary()?,
        })
    }
}

impl<'a> Arbitrary<'a> for DoQuery {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let mut failure_expected = false;
        let variant = if u.ratio(95, 100)? {
            // 95% of the time report state
            do_query::Variant::ReportState(u.arbitrary()?)
        } else {
            // Sometimes do a not found query
            failure_expected = true;
            do_query::Variant::Custom(HandlerInvocation::nonexistent())
        };
        Ok(Self {
            variant: Some(variant),
            failure_expected,
        })
    }
}

impl<'a> Arbitrary<'a> for DoUpdate {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let mut failure_expected = false;
        let variant = if u.ratio(95, 100)? {
            // 95% of the time do actions
            do_update::Variant::DoActions(
                Some(do_actions_update::Variant::DoActions(u.arbitrary()?)).into(),
            )
        } else if u.ratio(50, 100)? {
            // 5% of the time do a rejection
            failure_expected = true;
            do_update::Variant::DoActions(Some(do_actions_update::Variant::RejectMe(())).into())
        } else {
            // Or not found
            failure_expected = true;
            do_update::Variant::Custom(HandlerInvocation::nonexistent())
        };
        Ok(Self {
            variant: Some(variant),
            failure_expected,
            with_start: u.arbitrary()?,
            ..Default::default()
        })
    }
}

impl<'a> Arbitrary<'a> for ActionSet {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let num_actions = 1..=ARB_CONTEXT.with_borrow(|c| c.config.max_actions_per_set);
        Ok(Self {
            actions: vec_of_size(u, num_actions)?,
            concurrent: u.arbitrary()?,
        })
    }
}

impl<'a> Arbitrary<'a> for Action {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let action_kind = u.int_in_range(0..=999)? as f32 / 10.0;
        let chances = ARB_CONTEXT.with_borrow(|c| c.config.action_chances.clone());
        let variant = if chances.timer(action_kind) {
            action::Variant::Timer(u.arbitrary()?)
        } else if chances.activity(action_kind) {
            action::Variant::ExecActivity(u.arbitrary()?)
        } else if chances.child_workflow(action_kind) {
            action::Variant::ExecChildWorkflow(u.arbitrary()?)
        } else if chances.patch_marker(action_kind) {
            action::Variant::SetPatchMarker(u.arbitrary()?)
        } else if chances.set_workflow_state(action_kind) {
            action::Variant::SetWorkflowState({
                let chosen_int = u.int_in_range(1..=100)?;
                ARB_CONTEXT.with_borrow_mut(|c| {
                    c.cur_workflow_state
                        .kvs
                        .insert(chosen_int.to_string(), WF_STATE_FIELD_VALUE.to_string());
                    c.cur_workflow_state.clone()
                })
            })
        } else if chances.await_workflow_state(action_kind) {
            if ARB_CONTEXT.with_borrow(|c| c.generating_initial_actions) {
                // Initial actions must not depend on state set by a future client
                // action, especially a signal queued for the main workflow loop.
                action::Variant::Timer(u.arbitrary()?)
            } else {
                action::Variant::AwaitWorkflowState(AwaitWorkflowState {
                    key: WF_STABLE_STATE_KEY.to_string(),
                    value: WF_STATE_FIELD_VALUE.to_string(),
                })
            }
        } else if chances.upsert_memo(action_kind) {
            action::Variant::UpsertMemo(u.arbitrary()?)
        } else if chances.upsert_search_attributes(action_kind) {
            action::Variant::UpsertSearchAttributes(u.arbitrary()?)
        } else if chances.nested_action_set(action_kind) {
            action::Variant::NestedActionSet(u.arbitrary()?)
        } else if chances.nexus_operation(action_kind) {
            action::Variant::NexusOperation(u.arbitrary()?)
        } else {
            unreachable!()
        };
        Ok(Self {
            variant: Some(variant),
        })
    }
}

impl<'a> Arbitrary<'a> for TimerAction {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        Ok(Self {
            milliseconds: u.int_in_range(
                0..=ARB_CONTEXT.with_borrow(|c| c.config.max_timer.as_millis() as u64),
            )?,
            awaitable_choice: Some(u.arbitrary()?),
        })
    }
}

impl<'a> Arbitrary<'a> for ExecuteActivityAction {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let local_activities = ARB_CONTEXT.with_borrow(|c| c.config.local_activities);
        let locality = if !local_activities || u.ratio(50, 100)? {
            execute_activity_action::Locality::Remote(u.arbitrary()?)
        } else {
            execute_activity_action::Locality::IsLocal(())
        };

        let activity_type_choice = u.int_in_range(1..=100)?;
        let activity_type = match activity_type_choice {
            1..=72 => {
                let delay = u.int_in_range(0..=1_000)?;
                execute_activity_action::ActivityType::Delay(
                    Duration::from_millis(delay)
                        .try_into()
                        .expect("proto duration works"),
                )
            }
            73..=77 => execute_activity_action::ActivityType::Payload(u.arbitrary()?),
            78..=87 => execute_activity_action::ActivityType::Client(u.arbitrary()?),
            88..=91 => execute_activity_action::ActivityType::Noop(()),
            92..=95 => {
                execute_activity_action::ActivityType::RetryableError(RetryableErrorActivity {
                    fail_attempts: 1,
                })
            }
            96..=97 => execute_activity_action::ActivityType::Timeout(TimeoutActivity {
                fail_attempts: 1,
                success_duration: Some(Duration::from_millis(200).try_into().unwrap()),
                failure_duration: Some(Duration::from_millis(2500).try_into().unwrap()),
            }),
            98..=100 => {
                execute_activity_action::ActivityType::Heartbeat(HeartbeatTimeoutActivity {
                    fail_attempts: 1,
                    success_duration: Some(Duration::from_millis(300).try_into().unwrap()),
                    failure_duration: Some(Duration::from_millis(2500).try_into().unwrap()),
                    heartbeat_interval: Some(Duration::from_millis(100).try_into().unwrap()),
                })
            }
            _ => unreachable!(),
        };
        let is_client = matches!(
            &activity_type,
            execute_activity_action::ActivityType::Client(_)
        );
        let is_retry_test = matches!(
            &activity_type,
            execute_activity_action::ActivityType::RetryableError(_)
                | execute_activity_action::ActivityType::Timeout(_)
                | execute_activity_action::ActivityType::Heartbeat(_)
        );
        let is_heartbeat = matches!(
            &activity_type,
            execute_activity_action::ActivityType::Heartbeat(_)
        );
        // A client action can query or update the workflow that is running this
        // activity. As a local activity it can hold that workflow task open.
        let locality =
            if is_client && matches!(&locality, execute_activity_action::Locality::IsLocal(_)) {
                execute_activity_action::Locality::Remote(RemoteActivityOptions::default())
            } else {
                locality
            };
        let is_remote =
            is_retry_test || matches!(&locality, execute_activity_action::Locality::Remote(_));
        let priority = if is_remote && u.ratio(1, 10)? {
            Some(ProtoPriority {
                priority_key: u.int_in_range(1..=5)?,
                ..Default::default()
            })
        } else {
            None
        };

        Ok(Self {
            activity_type: Some(activity_type),
            // A client activity can run a nested action sequence containing
            // child workflows. Leave time for those to finish under load.
            start_to_close_timeout: Some(
                Duration::from_secs(if is_client {
                    180
                } else if is_retry_test {
                    2
                } else {
                    5
                })
                .try_into()
                .unwrap(),
            ),
            schedule_to_close_timeout: if is_client {
                Some(Duration::from_secs(210).try_into().unwrap())
            } else if is_retry_test {
                Some(Duration::from_secs(20).try_into().unwrap())
            } else {
                None
            },
            heartbeat_timeout: is_heartbeat.then(|| Duration::from_secs(2).try_into().unwrap()),
            retry_policy: (is_client || is_retry_test).then(|| RetryPolicy {
                maximum_attempts: if is_client { 1 } else { 3 },
                initial_interval: Some(Duration::from_millis(100).try_into().unwrap()),
                backoff_coefficient: 2.0,
                ..Default::default()
            }),
            locality: Some(if is_retry_test {
                execute_activity_action::Locality::Remote(u.arbitrary()?)
            } else {
                locality
            }),
            priority,
            // Retry fixtures deliberately exceed their first attempt's timeout.
            // Cancelling while that attempt is running can only surface the
            // expected timeout, rather than exercise a successful cancellation.
            awaitable_choice: Some(if is_retry_test {
                AwaitableChoice {
                    condition: Some(awaitable_choice::Condition::WaitFinish(())),
                }
            } else {
                u.arbitrary()?
            }),
            ..Default::default()
        })
    }
}

impl<'a> Arbitrary<'a> for ExecuteChildWorkflowAction {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let cancel_enabled = ARB_CONTEXT.with_borrow(|c| c.config.enable_workflow_cancellation);
        let on_cancel = if cancel_enabled && u.arbitrary()? {
            Some(WorkflowCancelBehavior {
                cleanup_actions: Some(mk_action_set([action::Variant::Timer(TimerAction {
                    milliseconds: u.int_in_range(1..=50)?,
                    awaitable_choice: None,
                })])),
                swallow_cancel: u.arbitrary()?,
            })
        } else {
            None
        };
        let input = WorkflowInput {
            initial_actions: vec![ActionSet {
                actions: vec![
                    Action {
                        variant: Some(action::Variant::Timer(TimerAction {
                            milliseconds: u.int_in_range(0..=1_000)?,
                            awaitable_choice: None,
                        })),
                    },
                    Action {
                        variant: Some(action::Variant::ReturnResult(ReturnResultAction {
                            return_this: Some(empty_payload()),
                        })),
                    },
                ],
                concurrent: false,
            }],
            expected_signal_count: 0,
            expected_signal_ids: vec![],
            received_signal_ids: vec![],
            on_cancel,
        };
        let input = to_proto_payload(input, "temporal.omes.kitchen_sink.WorkflowInput");
        let cancellation_type = if cancel_enabled {
            *u.choose(&[
                ChildWorkflowCancellationType::ChildWfAbandon,
                ChildWorkflowCancellationType::ChildWfTryCancel,
                ChildWorkflowCancellationType::ChildWfWaitCancellationRequested,
                ChildWorkflowCancellationType::ChildWfWaitCancellationCompleted,
            ])? as i32
        } else {
            ChildWorkflowCancellationType::ChildWfAbandon as i32
        };
        Ok(Self {
            // Use KS as own child, with an input to just return right away
            workflow_type: WF_TYPE_NAME.to_string(),
            input: vec![input],
            cancellation_type,
            awaitable_choice: Some(u.arbitrary()?),
            workflow_execution_timeout: Some(Duration::from_secs(120).try_into().unwrap()),
            workflow_run_timeout: Some(Duration::from_secs(60).try_into().unwrap()),
            workflow_task_timeout: Some(Duration::from_secs(10).try_into().unwrap()),
            memo: if ARB_CONTEXT.with_borrow(|c| c.disable_child_memo) {
                HashMap::new()
            } else {
                HashMap::from([("fuzzer-child".to_string(), json_payload("child"))])
            },
            retry_policy: Some(RetryPolicy {
                maximum_attempts: 1,
                initial_interval: Some(Duration::from_secs(1).try_into().unwrap()),
                backoff_coefficient: 2.0,
                ..Default::default()
            }),
            ..Default::default()
        })
    }
}

impl<'a> Arbitrary<'a> for ExecuteNexusOperation {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        if u.ratio(1, 2)? {
            let val = format!("nexus-test-{}", u.int_in_range(1..=1000)?);
            Ok(Self {
                endpoint: ARB_CONTEXT.with_borrow(|c| c.nexus_endpoint.clone()),
                operation: "execute".to_string(),
                expected_output: Some(json_payload(&val)),
                // Echo completes immediately, so only WaitFinish is valid.
                awaitable_choice: Some(AwaitableChoice {
                    condition: Some(awaitable_choice::Condition::WaitFinish(())),
                }),
                input: Some(NexusOperationRequest {
                    action: Some(nexus_operation_request::Action::Echo(val)),
                }),
            })
        } else {
            Ok(Self {
                endpoint: ARB_CONTEXT.with_borrow(|c| c.nexus_endpoint.clone()),
                operation: "execute".to_string(),
                expected_output: None,
                awaitable_choice: Some(
                    if ARB_CONTEXT.with_borrow(|c| c.config.await_generated_nexus_starts) {
                        AwaitableChoice {
                            condition: Some(awaitable_choice::Condition::WaitFinish(())),
                        }
                    } else {
                        u.arbitrary()?
                    },
                ),
                input: Some(NexusOperationRequest {
                    action: Some(nexus_operation_request::Action::WorkflowAction(
                        NexusWorkflowAction {
                            start_options: Some(NexusWorkflowStartOptions {
                                workflow_input: Some(WorkflowInput {
                                    initial_actions: vec![mk_action_set([ReturnResultAction {
                                        return_this: Some(empty_payload()),
                                    }
                                    .into()])],
                                    ..Default::default()
                                }),
                                ..Default::default()
                            }),
                            action: Some(nexus_workflow_action::Action::Start(())),
                            ..Default::default()
                        },
                    )),
                }),
            })
        }
    }
}

impl<'a> Arbitrary<'a> for SetPatchMarkerAction {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let patch_id = u.int_in_range(1..=10)?;
        Ok(Self {
            patch_id: patch_id.to_string(),
            // Patches should be consistently deprecated or not for the same ID
            deprecated: patch_id % 2 == 0,
            inner_action: Some(u.arbitrary()?),
        })
    }
}

impl<'a> Arbitrary<'a> for UpsertMemoAction {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        Ok(Self {
            upserted_memo: Some(Memo {
                fields: {
                    let mut hm = HashMap::new();
                    let chosen_int = u.int_in_range(1..=100)?;
                    hm.insert(
                        chosen_int.to_string(),
                        Payload {
                            metadata: Default::default(),
                            data: vec![chosen_int],
                        },
                    );
                    hm
                },
            }),
        })
    }
}

static SEARCH_ATTR_KEYS: [&str; 2] = ["KS_Keyword", "KS_Int"];

impl<'a> Arbitrary<'a> for UpsertSearchAttributesAction {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let chosen_sa = *u.choose(&SEARCH_ATTR_KEYS)?;
        Ok(Self {
            search_attributes: {
                let mut hm = HashMap::new();
                let data = if chosen_sa == "KS_Keyword" {
                    serde_json::to_vec(&u.int_in_range(1..=255)?.to_string())
                } else {
                    serde_json::to_vec(&u.int_in_range(1..=255)?)
                }
                .expect("serializes");
                hm.insert(
                    chosen_sa.to_string(),
                    Payload {
                        metadata: {
                            let mut m = HashMap::new();
                            m.insert("encoding".to_string(), "json/plain".into());
                            m
                        },
                        data,
                    },
                );
                hm
            },
        })
    }
}

impl<'a> Arbitrary<'a> for ClientActivity {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let client_sequence = ClientSequence {
            action_sets: vec![ClientActionSet {
                actions: vec![u.arbitrary()?],
                concurrent: false,
                wait_at_end: None,
                wait_for_current_run_to_finish_at_end: false,
            }],
        };

        Ok(Self {
            client_sequence: Some(client_sequence),
        })
    }
}

impl<'a> Arbitrary<'a> for PayloadActivity {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let max_payload_size = ARB_CONTEXT.with_borrow(|c| c.config.max_payload_size) as i32;

        Ok(Self {
            bytes_to_receive: u.int_in_range(0..=max_payload_size)?,
            bytes_to_return: u.int_in_range(0..=max_payload_size)?,
        })
    }
}

impl<'a> Arbitrary<'a> for RemoteActivityOptions {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        Ok(RemoteActivityOptions {
            cancellation_type: u.arbitrary::<ActivityCancellationType>()?.into(),
            do_not_eagerly_execute: false,
            versioning_intent: 0,
        })
    }
}

impl<'a> Arbitrary<'a> for ActivityCancellationType {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let choices = [
            ActivityCancellationType::Abandon,
            ActivityCancellationType::TryCancel,
            ActivityCancellationType::WaitCancellationCompleted,
        ];
        Ok(*u.choose(&choices)?)
    }
}

impl<'a> Arbitrary<'a> for Payloads {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let payloads = if u.ratio(80, 100)? {
            vec![u.arbitrary()?]
        } else if u.ratio(50, 100)? {
            vec![u.arbitrary()?, u.arbitrary()?]
        } else {
            vec![]
        };
        Ok(Self { payloads })
    }
}

impl<'a> Arbitrary<'a> for Payload {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let num_bytes =
            u.int_in_range(0..=ARB_CONTEXT.with_borrow(|c| c.config.max_payload_size))?;
        Ok(Self {
            metadata: Default::default(),
            data: u.bytes(num_bytes)?.to_vec(),
        })
    }
}

struct ClientActionWait {
    duration: Duration,
}
impl<'a> Arbitrary<'a> for ClientActionWait {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let duration_ms = u.int_in_range(
            0..=ARB_CONTEXT.with_borrow(|c| c.config.max_client_action_set_wait.as_millis() as u64),
        )?;
        Ok(Self {
            duration: Duration::from_millis(duration_ms),
        })
    }
}
impl From<ClientActionWait> for prost_types::Duration {
    fn from(v: ClientActionWait) -> Self {
        v.duration.try_into().unwrap()
    }
}

impl<'a> Arbitrary<'a> for AwaitableChoice {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let choices = [
            awaitable_choice::Condition::WaitFinish(()),
            awaitable_choice::Condition::Abandon(()),
            awaitable_choice::Condition::CancelBeforeStarted(()),
            awaitable_choice::Condition::CancelAfterStarted(()),
            awaitable_choice::Condition::CancelAfterCompleted(()),
        ];
        Ok(AwaitableChoice {
            condition: Some(u.choose(&choices)?.clone()),
        })
    }
}

fn vec_of_size<'a, T: Arbitrary<'a>>(
    u: &mut Unstructured<'a>,
    size_range: RangeInclusive<usize>,
) -> arbitrary::Result<Vec<T>> {
    let size = u.int_in_range(size_range)?;
    let mut vec = Vec::with_capacity(size);
    for _ in 0..size {
        vec.push(u.arbitrary()?)
    }
    Ok(vec)
}

fn output_proto(generated_input: TestInput, output_kind: OutputConfig) -> Result<(), Error> {
    let mut buf = Vec::with_capacity(1024 * 10);
    if output_kind.debug {
        let as_str = format!("{:#?}", generated_input);
        buf.write_all(as_str.as_bytes())?;
    } else {
        generated_input.encode(&mut buf)?;
    }
    if let Some(path) = output_kind.output_path {
        let mut file = std::fs::File::create(path)?;
        file.write_all(&buf)?;
    }
    if output_kind.use_stdout {
        std::io::stdout().write_all(&buf)?;
    }
    Ok(())
}

/// Helper function to create an untracked signal client action. Nonzero IDs are
/// reserved for explicit deduplication cases.
fn mk_client_signal_action(actions: impl IntoIterator<Item = action::Variant>) -> ClientAction {
    ClientAction {
        variant: Some(client_action::Variant::DoSignal(DoSignal {
            variant: Some(do_signal::Variant::DoSignalActions(DoSignalActions {
                signal_id: 0,
                variant: Some(do_signal_actions::Variant::DoActionsInMain(mk_action_set(
                    actions,
                ))),
            })),
            with_start: false,
        })),
    }
}

fn mk_action_set(actions: impl IntoIterator<Item = action::Variant>) -> ActionSet {
    ActionSet {
        actions: actions
            .into_iter()
            .map(|variant| Action {
                variant: Some(variant),
            })
            .collect(),
        concurrent: false,
    }
}

fn to_proto_payload(msg: impl Message, type_name: &str) -> Payload {
    Payload {
        metadata: {
            let mut m = HashMap::new();
            m.insert("encoding".to_string(), "binary/protobuf".into());
            m.insert("messageType".to_string(), type_name.into());
            m
        },
        data: msg.encode_to_vec(),
    }
}

fn empty_payload() -> Payload {
    Payload {
        metadata: {
            let mut m = HashMap::new();
            m.insert("encoding".to_string(), "binary/null".into());
            m
        },
        data: vec![], // Empty
    }
}

fn json_payload(value: &str) -> Payload {
    Payload {
        metadata: {
            let mut m = HashMap::new();
            m.insert("encoding".to_string(), "json/plain".into());
            m
        },
        data: serde_json::to_vec(value).expect("serializes"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn generate_for_seed(seed: u64, enable_workflow_cancellation: bool) -> TestInput {
        let mut rng = rand::rngs::StdRng::seed_from_u64(seed);
        let mut config = GeneratorConfig {
            max_client_action_sets: 10,
            max_initial_actions: 3,
            enable_workflow_cancellation,
            ..Default::default()
        };
        config.action_chances.timer += config.action_chances.nexus_operation;
        config.action_chances.nexus_operation = 0.0;
        ARB_CONTEXT.set(ArbContext {
            config,
            nexus_endpoint: String::new(),
            nexus_enabled: false,
            disable_child_memo: false,
            cur_workflow_state: stable_workflow_state(),
            generating_initial_actions: false,
            action_set_nest_level: 0,
            workflow_on_cancel: None,
        });
        let mut raw_dat = [0u8; 1024 * 64];
        rng.fill(&mut raw_dat[..]);
        let mut unstructured = Unstructured::new(&raw_dat);
        unstructured.arbitrary().expect("generates test input")
    }

    #[test]
    fn default_config_does_not_emit_workflow_cancellation() {
        let input = generate_for_seed(1, false);
        assert!(!input.expect_workflow_canceled);
        assert!(input.workflow_input.unwrap().on_cancel.is_none());
        let last_set = input
            .client_sequence
            .unwrap()
            .action_sets
            .pop()
            .expect("has final action set");
        assert!(matches!(
            last_set.actions.first().and_then(|a| a.variant.as_ref()),
            Some(client_action::Variant::DoSignal(_))
        ));
    }

    #[test]
    fn enabled_workflow_cancellation_emits_cancel_and_swallow_variants() {
        let mut saw_canceled = false;
        let mut saw_swallowed = false;
        for seed in 1..=30 {
            let input = generate_for_seed(seed, true);
            let wf_input = input.workflow_input.expect("has workflow_input");
            let on_cancel = wf_input.on_cancel.expect("has on_cancel");
            assert!(
                on_cancel
                    .cleanup_actions
                    .as_ref()
                    .is_some_and(|s| !s.actions.is_empty()),
                "cleanup_actions should be populated"
            );
            assert_eq!(input.expect_workflow_canceled, !on_cancel.swallow_cancel);
            if on_cancel.swallow_cancel {
                saw_swallowed = true;
            } else {
                saw_canceled = true;
            }

            let action_sets = input
                .client_sequence
                .expect("has client_sequence")
                .action_sets;
            let last_set = action_sets.last().expect("has final action set");
            assert!(
                matches!(
                    last_set.actions.first().and_then(|a| a.variant.as_ref()),
                    Some(client_action::Variant::DoCancel(_))
                ),
                "final client action should be DoCancel"
            );

            // Second set (after signal_dedup_set) should be the child workflow cancellation update.
            let child_set = &action_sets[1];
            let has_wait_cancel_child = child_set.actions.iter().any(|a| {
                let Some(client_action::Variant::DoUpdate(upd)) = &a.variant else {
                    return false;
                };
                let Some(do_update::Variant::DoActions(da)) = &upd.variant else {
                    return false;
                };
                let Some(do_actions_update::Variant::DoActions(set)) = &da.variant else {
                    return false;
                };
                set.actions.iter().any(|act| {
                    matches!(
                        &act.variant,
                        Some(action::Variant::ExecChildWorkflow(cw))
                            if cw.cancellation_type
                                == ChildWorkflowCancellationType::ChildWfWaitCancellationCompleted as i32
                    )
                })
            });
            assert!(
                has_wait_cancel_child,
                "should include child workflow cancellation action set"
            );
        }
        assert!(
            saw_canceled,
            "expected at least one complete-as-canceled seed"
        );
        assert!(saw_swallowed, "expected at least one swallow-cancel seed");
    }
}
