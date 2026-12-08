package scenarios

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/temporalio/omes/loadgen"
	. "github.com/temporalio/omes/loadgen/kitchensink"
	"go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

const (
	IterFlag                   = "internal-iterations"
	IterTimeoutFlag            = "internal-iterations-timeout"
	ContinueAsNewAfterIterFlag = "continue-as-new-after-iterations"
	// SleepTimeFlag controls the duration used for internal timer-based sleep actions (e.g. signal/update timers).
	// Default is 1s.
	SleepTimeFlag = "sleep-time"
	// NexusEnabledFlag governs whether the run generates Nexus load. On by default;
	// see loadgen.DeclareNexusOptions.
	NexusEnabledFlag = loadgen.NexusEnabledOption
	// NexusEndpointFlag names the Nexus endpoint to use. Empty means one is created
	// for this run. Only consulted when NexusEnabledFlag is set.
	NexusEndpointFlag = loadgen.NexusEndpointOption
	// VisibilityVerificationTimeoutFlag is the timeout for verifying the total visibility count at the end of the scenario.
	// It needs to account for a backlog of tasks and, if used, ElasticSearch's eventual consistency.
	VisibilityVerificationTimeoutFlag = "visibility-count-timeout"
	// SleepActivityJsonFlag is a JSON string that defines the sleep activity's behavior.
	// See throughputstress.SleepActivityConfig for details.
	SleepActivityJsonFlag = "sleep-activity-json"
	// MinThroughputPerHourFlag is the minimum workflow throughput required (workflows/hour).
	// Default is 0, meaning disabled. The scenario calculates actual throughput and compares.
	MinThroughputPerHourFlag = "min-throughput-per-hour"
	// IncludeRetryScenariosFlag enables retry/timeout/heartbeat activities in throughput_stress.
	// Default is false.
	IncludeRetryScenariosFlag = "include-retry-scenarios"
	// RetryScenarioTimeoutFlag scales the timeout probes without removing their intentional first failure.
	RetryScenarioTimeoutFlag      = "retry-scenario-timeout"
	RetryScenarioMaxAttemptsFlag  = "retry-scenario-max-attempts"
	RetryScenarioFailAttemptsFlag = "retry-scenario-fail-attempts"
	// OwningExecutionSelfActionsFlag requires execution-bound Go client activities.
	OwningExecutionSelfActionsFlag = "owning-execution-self-actions"
	// IncludeDescribeFlag enables DescribeWorkflowExecution calls in throughput_stress.
	// Default is false.
	IncludeDescribeFlag = "include-describe"
	// IncludeStandaloneNexusFlag enables standalone Nexus operations in throughput_stress.
	// On when the namespace reports support and the run generates Nexus load; pass
	// include-standalone-nexus=false to force off.
	IncludeStandaloneNexusFlag = "include-standalone-nexus"
	// IncludeStandaloneActivityFlag enables standalone activities (activities started outside
	// any workflow context via StartActivityExecution) in throughput_stress.
	// On by default when the namespace under test reports support (dynamic config
	// activity.enableStandalone); pass include-standalone-activity=false to force off.
	IncludeStandaloneActivityFlag = "include-standalone-activity"
	// IncludeNexusStandaloneActivityFlag enables Nexus operations backed by a standalone activity.
	// Opt-in and off by default (only the Go worker implements the operation); requires Nexus load
	// (nexus-enabled) and server support for standalone activities + activity completion callbacks.
	IncludeNexusStandaloneActivityFlag = "include-nexus-standalone-activity"
	// IncludeNexusWorkflowActionsFlag enables Nexus operations that signal, update, and query a workflow.
	// Opt-in and off by default; requires Nexus load (nexus-enabled).
	IncludeNexusWorkflowActionsFlag = "include-nexus-workflow-actions"
	// PayloadDistributionJsonFlag is a JSON string (or @file) configuring a weighted
	// activity payload-size distribution. See loadgen.PayloadConfig for details.
	PayloadDistributionJsonFlag = "payload-distribution-json"
	// HealthyHeartbeatActivitiesFlag is how many healthy heartbeating remote
	// activities each internal iteration runs.
	HealthyHeartbeatActivitiesFlag = "healthy-heartbeat-activities"
	// HealthyHeartbeatDurationFlag is how long each healthy heartbeat activity runs.
	HealthyHeartbeatDurationFlag = "healthy-heartbeat-duration"
	// HealthyHeartbeatTimeoutFlag is the heartbeat timeout of each healthy heartbeat activity.
	HealthyHeartbeatTimeoutFlag = "healthy-heartbeat-timeout"
)

const (
	// DefaultHealthyHeartbeatActivities disables healthy heartbeat activities.
	DefaultHealthyHeartbeatActivities = 0
	DefaultHealthyHeartbeatDuration   = 30 * time.Second
	DefaultHealthyHeartbeatTimeout    = 10 * time.Second
)

type tpsState struct {
	// CompletedIterations is the number of iteration that have been completed.
	CompletedIterations int `json:"completedIterations"`
	// FailedIterations is the number of iterations that terminally failed while
	// the run tolerated failures (RunConfiguration.ContinueOnIterationFailure).
	FailedIterations int `json:"failedIterations"`
	// LastCompletedIterationAt is the time when the last iteration was completed. Helpful for debugging.
	LastCompletedIterationAt time.Time `json:"lastCompletedIterationAt"`
	// AccumulatedDuration is the total execution time across all runs (original + resumes).
	// This excludes any downtime between runs. Used for accurate throughput calculation.
	AccumulatedDuration time.Duration `json:"accumulatedDuration"`
	// MaxElapsedNanos is the wall-clock duration of the slowest completed iteration,
	// in nanoseconds. Useful for detecting degraded recovery: even when throughput
	// barely drops during a disruption, individual iteration latency can spike
	// significantly. Zero means no iteration has completed yet.
	MaxElapsedNanos int64 `json:"maxElapsedNanos"`
}

type independentLoadConfig struct {
	MaxConcurrent          int
	MaxIterationsPerSecond float64
	DrainTimeout           time.Duration
}

type tpsConfig struct {
	InternalIterations                                  int
	InternalIterTimeout                                 time.Duration
	ContinueAsNewAfterIter                              int
	NexusEnabled                                        bool
	NexusEndpoint                                       string
	SleepTime                                           time.Duration
	SleepActivities                                     *loadgen.SleepActivityConfig
	VisibilityVerificationTimeout                       time.Duration
	MinThroughputPerHour                                float64
	ScenarioRunID                                       string
	ExecutionID                                         string
	RngSeed                                             int64
	IncludeRetryScenarios                               bool
	RetryScenarioTimeout                                time.Duration
	RetryScenarioMaxAttempts, RetryScenarioFailAttempts int32
	OwningExecution                                     bool
	IncludeDescribe                                     bool
	IncludeStandaloneNexus                              bool
	IncludeStandaloneActivity                           bool
	IncludeStandaloneActivityOperatorCommands           bool
	StandaloneActivityOperator                          independentLoadConfig
	IncludeNexusWorkerCallbacks                         bool
	NexusWorkerCallbacks                                independentLoadConfig
	IncludeNexusStandaloneActivity                      bool
	IncludeNexusWorkflowActions                         bool
	Payload                                             *loadgen.PayloadConfig
	HealthyHeartbeatActivities                          int
	HealthyHeartbeatDuration                            time.Duration
	HealthyHeartbeatTimeout                             time.Duration
}

type tpsExecutor struct {
	lock       sync.Mutex
	state      *tpsState
	config     *tpsConfig
	isResuming bool
	runID      string
	rng        *rand.Rand
	// onActionsCreated observes generated actions and may be called concurrently by iteration goroutines.
	onActionsCreated func([]*ActionSet)
}

var _ loadgen.Resumable = (*tpsExecutor)(nil)
var _ loadgen.Configurable = (*tpsExecutor)(nil)

func init() {
	loadgen.MustRegisterScenario(loadgen.Scenario{
		Description: "Throughput stress scenario.",
		Options: func(o *loadgen.OptionSet) {
			o.Int(IterFlag, 10, "Internal iterations per workflow.")
			o.Duration(IterTimeoutFlag, 0, "Timeout for internal iterations. 0 means auto: the run duration plus a minute.")
			o.Int(ContinueAsNewAfterIterFlag, 3, "Internal iterations before continue-as-new.")
			o.Duration(SleepTimeFlag, time.Second, "How long each sleep activity sleeps.")
			loadgen.DeclareNexusOptions(o)
			o.Duration(VisibilityVerificationTimeoutFlag, 3*time.Minute, "Timeout for the post-run visibility count check.")
			o.String(SleepActivityJsonFlag, "", "JSON sleep-activity configuration; use @<file> to read from a file.")
			o.Float64(MinThroughputPerHourFlag, 0, "Fail the run below this workflows-per-hour rate (0 disables).")
			o.Bool(IncludeRetryScenariosFlag, false, "Include activities that exercise retries.")
			o.Duration(RetryScenarioTimeoutFlag, time.Second, "Timeout for retry probes; deliberate timeout durations scale with it.")
			o.Int(RetryScenarioMaxAttemptsFlag, 2, "Total attempts permitted for each retry probe.")
			o.Int(RetryScenarioFailAttemptsFlag, 1, "Attempts that deliberately fail before a retry probe can succeed.")
			o.Bool(OwningExecutionSelfActionsFlag, false, "Bind self-actions to the owning run; requires verified Go worker protocol support.")
			o.Bool(IncludeDescribeFlag, false, "Include DescribeWorkflowExecution calls.")
			o.Feature(IncludeStandaloneNexusFlag, "Include standalone Nexus operations.",
				func(c loadgen.Capabilities) bool { return c.Namespace.GetStandaloneNexusOperation() })
			o.Feature(IncludeStandaloneActivityFlag, "Include standalone activities.",
				func(c loadgen.Capabilities) bool { return c.Namespace.GetStandaloneActivities() })
			declareStandaloneActivityOperatorOptions(o)
			declareNexusWorkerCallbacksOptions(o)
			o.Bool(IncludeNexusStandaloneActivityFlag, false, "Include a Nexus operation that starts a standalone activity (Go worker only).")
			o.Bool(IncludeNexusWorkflowActionsFlag, false, "Include Nexus operations that signal, update, and query a workflow (Go worker only).")
			o.String(PayloadDistributionJsonFlag, "", "JSON payload-size distribution; use @<file> to read from a file.")
			o.Int(HealthyHeartbeatActivitiesFlag, DefaultHealthyHeartbeatActivities, "Healthy heartbeating activities per internal iteration (Go worker only).")
			o.Duration(HealthyHeartbeatDurationFlag, DefaultHealthyHeartbeatDuration, "How long each healthy heartbeat activity runs.")
			o.Duration(HealthyHeartbeatTimeoutFlag, DefaultHealthyHeartbeatTimeout, "Heartbeat timeout of each healthy heartbeat activity.")
		},
		ExecutorFn: func() loadgen.Executor { return newThroughputStressExecutor() },
	})
}

func newThroughputStressExecutor() *tpsExecutor {
	return &tpsExecutor{
		state:            &tpsState{},
		onActionsCreated: func([]*ActionSet) {},
	}
}

// Snapshot returns a snapshot of the current state.
func (t *tpsExecutor) Snapshot() any {
	t.lock.Lock()
	defer t.lock.Unlock()

	return *t.state
}

// LoadState loads the state from the provided byte slice.
func (t *tpsExecutor) LoadState(loader func(any) error) error {
	var state tpsState
	if err := loader(&state); err != nil {
		return err
	}

	t.lock.Lock()
	defer t.lock.Unlock()

	t.state = &state
	t.isResuming = true

	return nil
}

// Configure initializes tpsConfig. Largely, it reads and validates throughput_stress scenario options
func (t *tpsExecutor) Configure(info loadgen.ScenarioInfo) error {
	if (info.OptionBool(OwningExecutionSelfActionsFlag) || info.Recovery != nil) && !info.OwningExecutionWorkers {
		return errors.New("owning-execution self-actions require verified Go worker protocol support")
	}
	config := &tpsConfig{
		OwningExecution:      info.OptionBool(OwningExecutionSelfActionsFlag) || info.Recovery != nil,
		InternalIterTimeout:  info.OptionDuration(IterTimeoutFlag),
		NexusEnabled:         info.OptionBool(NexusEnabledFlag),
		NexusEndpoint:        info.OptionString(NexusEndpointFlag),
		MinThroughputPerHour: info.OptionFloat64(MinThroughputPerHourFlag),
		ScenarioRunID:        info.RunID,
		ExecutionID:          info.ExecutionID,
	}

	// Generate random number generator seed based on the run ID.
	h := fnv.New64a()
	h.Write([]byte(info.RunID))
	config.RngSeed = int64(h.Sum64())

	config.SleepTime = info.OptionDuration(SleepTimeFlag)
	if config.SleepTime <= 0 {
		return fmt.Errorf("%s must be positive, got %v", SleepTimeFlag, config.SleepTime)
	}

	config.InternalIterations = info.OptionInt(IterFlag)
	if config.InternalIterations <= 0 {
		return fmt.Errorf("internal-iterations must be positive, got %d", config.InternalIterations)
	}

	config.ContinueAsNewAfterIter = info.OptionInt(ContinueAsNewAfterIterFlag)
	if config.ContinueAsNewAfterIter < 0 {
		return fmt.Errorf("continue-as-new-after-iterations must be non-negative, got %d", config.ContinueAsNewAfterIter)
	}

	// The declared default is 0, meaning derive the timeout from the run.
	if config.InternalIterTimeout == 0 {
		config.InternalIterTimeout = cmp.Or(info.Configuration.Duration+time.Minute, time.Minute)
	}

	var err error
	if sleepActivitiesStr := info.OptionString(SleepActivityJsonFlag); sleepActivitiesStr != "" {
		config.SleepActivities, err = loadgen.ParseAndValidateSleepActivityConfig(sleepActivitiesStr, true, true)
		if err != nil {
			return fmt.Errorf("invalid %s: %w", SleepActivityJsonFlag, err)
		}
	}

	config.VisibilityVerificationTimeout = info.OptionDuration(VisibilityVerificationTimeoutFlag)
	if config.VisibilityVerificationTimeout <= 0 {
		return fmt.Errorf("%s must be positive, got %v", VisibilityVerificationTimeoutFlag, config.VisibilityVerificationTimeout)
	}

	config.IncludeRetryScenarios = info.OptionBool(IncludeRetryScenariosFlag)
	config.RetryScenarioTimeout = info.OptionDuration(RetryScenarioTimeoutFlag)
	maxAttempts, failAttempts := info.OptionInt(RetryScenarioMaxAttemptsFlag), info.OptionInt(RetryScenarioFailAttemptsFlag)
	if failAttempts < 1 || maxAttempts <= failAttempts || maxAttempts > 1000 {
		return fmt.Errorf("retry probes require 1 <= fail attempts < max attempts <= 1000")
	}
	config.RetryScenarioMaxAttempts = int32(maxAttempts)
	config.RetryScenarioFailAttempts = int32(failAttempts)
	if config.RetryScenarioTimeout <= 0 || config.RetryScenarioTimeout > math.MaxInt64/2 {
		return fmt.Errorf("%s must be positive and permit a doubled failure duration, got %v", RetryScenarioTimeoutFlag, config.RetryScenarioTimeout)
	}
	config.IncludeDescribe = info.OptionBool(IncludeDescribeFlag)
	config.IncludeStandaloneNexus, err = loadgen.IncludeNexusSubFeature(
		&info, IncludeStandaloneNexusFlag, config.NexusEnabled)
	if err != nil {
		return err
	}
	if config.NexusEndpoint != "" && !config.NexusEnabled {
		return fmt.Errorf("%s was set but %s is false", NexusEndpointFlag, NexusEnabledFlag)
	}
	if err := config.configureNexusWorkerCallbacks(info); err != nil {
		return err
	}
	config.IncludeStandaloneActivity = info.OptionBool(IncludeStandaloneActivityFlag)
	if err := config.configureStandaloneActivityOperator(info); err != nil {
		return err
	}
	config.IncludeNexusStandaloneActivity = info.OptionBool(IncludeNexusStandaloneActivityFlag)
	if config.IncludeNexusStandaloneActivity && !config.NexusEnabled {
		return fmt.Errorf("%s requires %s", IncludeNexusStandaloneActivityFlag, NexusEnabledFlag)
	}
	config.IncludeNexusWorkflowActions = info.OptionBool(IncludeNexusWorkflowActionsFlag)
	if config.IncludeNexusWorkflowActions && !config.NexusEnabled {
		return fmt.Errorf("%s requires %s", IncludeNexusWorkflowActionsFlag, NexusEnabledFlag)
	}

	if payloadStr := info.OptionString(PayloadDistributionJsonFlag); payloadStr != "" {
		config.Payload, err = loadgen.ParseAndValidatePayloadConfig(payloadStr)
		if err != nil {
			return fmt.Errorf("invalid %s: %w", PayloadDistributionJsonFlag, err)
		}
	}

	config.HealthyHeartbeatActivities = info.OptionInt(HealthyHeartbeatActivitiesFlag)
	if config.HealthyHeartbeatActivities < 0 {
		return fmt.Errorf("%s must be non-negative, got %d", HealthyHeartbeatActivitiesFlag, config.HealthyHeartbeatActivities)
	}
	config.HealthyHeartbeatDuration = info.OptionDuration(HealthyHeartbeatDurationFlag)
	if config.HealthyHeartbeatDuration <= 0 {
		return fmt.Errorf("%s must be positive, got %v", HealthyHeartbeatDurationFlag, config.HealthyHeartbeatDuration)
	}
	config.HealthyHeartbeatTimeout = info.OptionDuration(HealthyHeartbeatTimeoutFlag)
	if config.HealthyHeartbeatTimeout <= 0 {
		return fmt.Errorf("%s must be positive, got %v", HealthyHeartbeatTimeoutFlag, config.HealthyHeartbeatTimeout)
	}

	if config.HealthyHeartbeatDuration > math.MaxInt64-config.HealthyHeartbeatTimeout {
		return fmt.Errorf("%s plus %s exceeds the maximum duration", HealthyHeartbeatDurationFlag, HealthyHeartbeatTimeoutFlag)
	}

	t.config = config
	t.rng = rand.New(rand.NewSource(config.RngSeed))
	return nil
}

// Run executes the throughput stress scenario.
//
// It executes `throughputStress` workflows in parallel - up to the configured maximum cocurrency limit - and
// waits for the results. At the end, it verifies that the total number of executed workflows matches Visibility's count.
//
// To resume a previous run, capture the state via the StatusCallback and then set `--option resume-from-state=<state>`.
// Note that the caller is responsible for adjusting the run config's iterations/timeout accordingly.
func (t *tpsExecutor) Run(ctx context.Context, info loadgen.ScenarioInfo) error {
	if err := t.Configure(info); err != nil {
		return fmt.Errorf("failed to parse scenario configuration: %w", err)
	}
	t.runID = info.RunID

	// Settling Nexus needs a dialed client, so it happens here rather than in
	// Configure: whether the server supports Nexus at all decides the default, and
	// an endpoint may have to be created.
	if info.Recovery != nil && t.config.NexusEnabled && t.config.NexusEndpoint == "" {
		return errors.New("journaled load requires a pre-provisioned Nexus endpoint")
	}
	nexus, err := info.ResolveNexusConfig(ctx)
	if err != nil {
		return err
	}
	t.config.NexusEnabled = nexus.Enabled
	t.config.NexusEndpoint = nexus.Endpoint
	if !nexus.Enabled {
		// Standalone operations are part of Nexus load, so they go with it.
		t.config.IncludeStandaloneNexus = false
		t.config.IncludeNexusWorkerCallbacks = false
		t.config.IncludeNexusStandaloneActivity = false
		t.config.IncludeNexusWorkflowActions = false
	} else {
		info.Logger.Infof("Using nexus endpoint %q", nexus.Endpoint)
	}

	// Track start time of current run
	currentRunStartTime := time.Now()

	t.lock.Lock()
	isResuming := t.isResuming
	currentState := *t.state
	t.lock.Unlock()

	if isResuming {
		info.Logger.Info(fmt.Sprintf("Resuming scenario from state: %#v", currentState))
		info.Configuration.StartFromIteration = currentState.CompletedIterations
	}

	// Listen to iteration completion events to update the state.
	info.Configuration.OnCompletion = func(ctx context.Context, run *loadgen.Run) {
		t.updateStateOnIterationCompletion(run.Duration)
		info.Logger.Debugf("Completed iteration %d in %v", run.Iteration, run.Duration)
	}

	// Tally terminal iteration failures into the state so the failed count is
	// carried in the snapshot. This only fires when the run tolerates failures
	// (RunConfiguration.ContinueOnIterationFailure); otherwise the first failure
	// aborts the run before this is reached.
	info.Configuration.OnIterationFailure = func(ctx context.Context, run *loadgen.Run, err error) {
		t.updateStateOnIterationFailure()
		info.Logger.Warnf("Iteration %d failed (tolerated): %v", run.Iteration, err)
	}

	var mainResult mainLoadResult
	var loadErr error

	// Start the scenario run.
	//
	// NOTE: When resuming, it can happen that there are no more iterations/time left to run more iterations.
	// In that case, we skip the executor run and go straight to the post-scenario verification.
	if isResuming && info.Configuration.Duration <= 0 && info.Configuration.Iterations == 0 {
		info.Logger.Info("Skipping executor run: out of time")
		mainResult.finishedAt = time.Now()
	} else {
		ksExec := &loadgen.KitchenSinkExecutor{
			RecoverOriginalStart: info.Recovery != nil || (!isResuming && !info.Configuration.IgnoreAlreadyStarted),
			TestInput: &TestInput{
				WorkflowInput: &WorkflowInput{
					InitialActions: []*ActionSet{},
				},
			},
			UpdateWorkflowOptions: func(ctx context.Context, run *loadgen.Run, options *loadgen.KitchenSinkWorkflowOptions) error {
				options.StartOptions = run.DefaultStartWorkflowOptions()
				if isResuming {
					// Enforce to never fail on "workflow already started" when resuming.
					options.StartOptions.WorkflowExecutionErrorWhenAlreadyStarted = false
				}

				// Add search attribute to the workflow options so that it can be used in visibility queries.
				options.StartOptions.TypedSearchAttributes = temporal.NewSearchAttributes(
					temporal.NewSearchAttributeKeyString(loadgen.OmesExecutionIDSearchAttribute).ValueSet(info.ExecutionID),
				)

				// Start some workflows via Update-with-Start.
				if t.maybeWithStart(0.5) {
					options.Params.WithStartAction = &WithStartClientAction{
						Variant: &WithStartClientAction_DoUpdate{
							DoUpdate: &DoUpdate{
								Variant: &DoUpdate_DoActions{
									DoActions: &DoActionsUpdate{
										Variant: &DoActionsUpdate_DoActions{},
									},
								},
								WithStart: true,
							},
						},
					}
				}

				// Generate the actions for the workflow.
				//
				// NOTE: No client actions (e.g. Signal) are defined; however, client action activities are.
				// That means these client actions are sent from the activity worker instead of Omes.
				actions := t.createActions(run)
				options.Params.WorkflowInput.InitialActions = actions
				t.onActionsCreated(actions)

				return nil
			},
		}
		var independentLoads []independentLoad
		if t.config.IncludeStandaloneActivityOperatorCommands {
			independentLoads = append(independentLoads, t.standaloneActivityOperatorLoad(info))
		}
		if t.config.IncludeNexusWorkerCallbacks {
			independentLoads = append(independentLoads, t.nexusWorkerCallbacksLoad(info))
		}
		mainResult, loadErr = runLoads(ctx, info, ksExec, independentLoads)
		// If only independent loads failed, still record and verify the completed main load.
		if loadErr != nil && (mainResult.finishedAt.IsZero() || mainResult.err != nil) {
			return loadErr
		}
	}

	if info.Recovery != nil {
		totals, err := info.Recovery.Totals(ctx, info.ScenarioName)
		if err != nil {
			return err
		}
		t.lock.Lock()
		t.state.CompletedIterations = int(totals.Succeeded)
		t.state.FailedIterations = int(totals.Failed)
		t.lock.Unlock()
	}
	t.lock.Lock()
	completedIterations := t.state.CompletedIterations
	t.state.AccumulatedDuration += mainResult.finishedAt.Sub(currentRunStartTime)
	totalDuration := t.state.AccumulatedDuration
	t.lock.Unlock()

	completedChildWorkflows := completedIterations * t.config.InternalIterations

	var continueAsNewPerIter int
	var continueAsNewWorkflows int
	if t.config.ContinueAsNewAfterIter > 0 {
		// Subtract 1 because the last iteration doesn't trigger a continue-as-new.
		continueAsNewPerIter = (t.config.InternalIterations - 1) / t.config.ContinueAsNewAfterIter
		continueAsNewWorkflows = continueAsNewPerIter * completedIterations
	}

	completedWorkflows := completedIterations + completedChildWorkflows + continueAsNewWorkflows

	var sb strings.Builder
	sb.WriteString("[Scenario completion summary] ")
	sb.WriteString(fmt.Sprintf("Run ID: %s, ", info.RunID))
	sb.WriteString(fmt.Sprintf("Total iterations completed: %d, ", completedIterations))
	sb.WriteString(fmt.Sprintf("Total child workflows: %d (%d per iteration), ", completedChildWorkflows, t.config.InternalIterations))
	sb.WriteString(fmt.Sprintf("Total continue-as-new workflows: %d (%d per iteration), ", continueAsNewWorkflows, continueAsNewPerIter))
	sb.WriteString(fmt.Sprintf("Total workflows completed: %d", completedWorkflows))
	info.Logger.Info(sb.String())

	// Post-scenario: verify that at least one iteration was completed.
	if completedIterations == 0 {
		return errors.Join(loadErr, errors.New("No iterations completed. Either the scenario never ran, or it failed to resume correctly."))
	}

	tpsErrors := []error{loadErr}

	// Post-scenario: verify reported workflow completion count from Visibility.
	if err := loadgen.MinVisibilityCountEventually(
		ctx,
		info,
		&workflowservice.CountWorkflowExecutionsRequest{
			Namespace: info.Namespace,
			Query: fmt.Sprintf("%s='%s'",
				loadgen.OmesExecutionIDSearchAttribute, info.ExecutionID),
		},
		completedWorkflows,
		t.config.VisibilityVerificationTimeout,
	); err != nil {
		tpsErrors = append(tpsErrors, err)
	}

	// Post-scenario: check throughput threshold
	if t.config.MinThroughputPerHour > 0 {
		actualThroughputPerHour := float64(completedWorkflows) / totalDuration.Hours()

		if actualThroughputPerHour < t.config.MinThroughputPerHour {
			// Calculate how many workflows we expected given the duration
			expectedWorkflows := int(totalDuration.Hours() * t.config.MinThroughputPerHour)
			err := fmt.Errorf("insufficient throughput: %.1f workflows/hour < %.1f required "+
				"(completed %d workflows, expected %d in %v)",
				actualThroughputPerHour,
				t.config.MinThroughputPerHour,
				completedWorkflows,
				expectedWorkflows,
				totalDuration.Round(time.Second))
			tpsErrors = append(tpsErrors, err)
		}
	}

	// Post-scenario: ensure there are no failed or terminated workflows for this run.
	//
	// Skipped when tolerating iteration failures: this is a binary zero-failure
	// gate that yields no count, whereas a tolerant run's verdict comes from the
	// counted iteration-failure tally (snapshot FailedIterations) plus the caller's
	// policy. This block is only reached when no iteration failed anyway — a
	// tolerated failure makes ksExec.Run return a failure verdict and we return early.
	if !info.Configuration.ContinueOnIterationFailure {
		if err := loadgen.VerifyNoFailedWorkflows(ctx, info, loadgen.OmesExecutionIDSearchAttribute, info.ExecutionID); err != nil {
			tpsErrors = append(tpsErrors, err)
		}
	}

	return errors.Join(tpsErrors...)
}

// samplePayloadSize samples an activity payload size (in bytes) from the configured
// Payload distribution, falling back to 256 bytes when none is configured.
func (t *tpsExecutor) samplePayloadSize(rng *rand.Rand) int {
	return int(t.config.Payload.SamplePayloadSize(rng, 256))
}

func (t *tpsExecutor) updateStateOnIterationCompletion(d time.Duration) {
	t.lock.Lock()
	defer t.lock.Unlock()
	t.state.CompletedIterations += 1
	t.state.LastCompletedIterationAt = time.Now()
	if n := d.Nanoseconds(); n > t.state.MaxElapsedNanos {
		t.state.MaxElapsedNanos = n
	}
}

func (t *tpsExecutor) updateStateOnIterationFailure() {
	t.lock.Lock()
	defer t.lock.Unlock()
	t.state.FailedIterations += 1
}

// independentLoad runs alongside the main load with its own scheduling limits.
// Run must stop launching tests when the stop channel closes, respond to cancellation,
// and finish cleanup within a timeout before returning.
type independentLoad struct {
	Name         string
	Run          func(context.Context, <-chan struct{}) error
	DrainTimeout time.Duration
}

type runningIndependentLoad struct {
	cancel       context.CancelCauseFunc
	done         <-chan struct{}
	drainTimeout time.Duration
	drainErr     error
}

type mainLoadResult struct {
	finishedAt time.Time
	err        error
}

// runLoads coordinates explicitly selected loads alongside the main load without
// sharing scheduling slots. The main result records its error and completion time
// before draining the other loads; the returned error includes failures from any load.
func runLoads(ctx context.Context, info loadgen.ScenarioInfo, mainLoad loadgen.Executor, loads []independentLoad) (mainLoadResult, error) {
	if len(loads) == 0 {
		err := mainLoad.Run(ctx, info)
		return mainLoadResult{finishedAt: time.Now(), err: err}, err
	}
	for _, load := range loads {
		if load.Name == "" || load.Run == nil || load.DrainTimeout <= 0 {
			return mainLoadResult{}, fmt.Errorf("independent load %q requires a name, runner, and positive drain timeout", load.Name)
		}
	}

	if info.Configuration.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, info.Configuration.Timeout)
		defer cancel()
	}
	loopCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stopNewIterations := make(chan struct{})
	onSideFailure := cancel
	if info.Recovery != nil {
		recovery := *info.Recovery
		mainStop := make(chan struct{})
		stopMain := sync.OnceFunc(func() { close(mainStop) })
		onSideFailure = func(error) { stopMain() }
		if recovery.Stop != nil {
			go func(stop <-chan struct{}) {
				select {
				case <-stop:
					stopMain()
				case <-loopCtx.Done():
				}
			}(recovery.Stop)
		}
		recovery.Stop = mainStop
		info.Recovery = &recovery
	}
	running, results := startIndependentLoads(loopCtx, loads, stopNewIterations, onSideFailure)

	mainErr := mainLoad.Run(loopCtx, info)
	mainResult := mainLoadResult{finishedAt: time.Now(), err: mainErr}
	// Stop new tests while allowing running tests to finish.
	close(stopNewIterations)
	if mainErr != nil && !(info.Recovery != nil && loadgen.OnlyIterationFailures(mainErr, info.ScenarioName)) {
		cancel(mainErr)
	}

	loadErr := drainAndWaitForLoads(running, results)
	return mainResult, errors.Join(mainErr, loadErr)
}

// startIndependentLoads starts each runner with its own context and cancels the
// shared run on failure. Each runner reports one result after its cleanup finishes.
func startIndependentLoads(
	ctx context.Context,
	loads []independentLoad,
	stopNewIterations <-chan struct{},
	cancelOnFailure context.CancelCauseFunc,
) ([]runningIndependentLoad, <-chan error) {
	results := make(chan error, len(loads))

	running := make([]runningIndependentLoad, 0, len(loads))
	for _, load := range loads {
		loadCtx, cancelLoad := context.WithCancelCause(ctx)
		done := make(chan struct{})
		drainErr := fmt.Errorf("%s drain exceeded %s", load.Name, load.DrainTimeout)
		running = append(running, runningIndependentLoad{
			cancel:       cancelLoad,
			done:         done,
			drainTimeout: load.DrainTimeout,
			drainErr:     drainErr,
		})
		go func() {
			defer cancelLoad(nil)
			err := load.Run(loadCtx, stopNewIterations)
			// Report drain timeout even if the runner returns nil after cancellation.
			if errors.Is(context.Cause(loadCtx), drainErr) {
				err = errors.Join(err, drainErr)
			}
			if err != nil {
				err = fmt.Errorf("%s load: %w", load.Name, err)
				cancelOnFailure(err)
			}
			close(done)
			results <- err
		}()
	}

	return running, results
}

// drainAndWaitForLoads cancels loads that exceed their drain timeout, then waits
// for every runner to finish cleanup and returns their combined errors.
func drainAndWaitForLoads(running []runningIndependentLoad, results <-chan error) error {
	// Start all drain timers together so loads drain concurrently.
	for _, load := range running {
		select {
		case <-load.done:
		default:
			timer := time.AfterFunc(load.drainTimeout, func() { load.cancel(load.drainErr) })
			defer timer.Stop()
		}
	}
	var allErrors []error
	for range running {
		allErrors = append(allErrors, <-results)
	}
	return errors.Join(allErrors...)
}

func (t *tpsExecutor) createActions(run *loadgen.Run) []*ActionSet {
	// We thread one rng throughout so the sampled sequence continues across
	// continue-as-new boundaries instead of restarting per chunk.
	rng := rand.New(rand.NewSource(t.config.RngSeed + int64(run.Iteration)))
	return []*ActionSet{
		{
			Actions:    t.createActionsChunk(run, rng, 0, 0, t.config.InternalIterations),
			Concurrent: false,
		},
	}
}

// internalIterationIndex returns the zero-based internal iteration across
// outer runs and Continue-As-New chunks.
func (t *tpsExecutor) internalIterationIndex(
	run *loadgen.Run,
	remainingInternalIters int,
	chunkIteration int,
) int {
	internalIterationsBeforeRun := (run.Iteration - 1) * t.config.InternalIterations
	internalIterationsBeforeChunk := t.config.InternalIterations - remainingInternalIters
	return internalIterationsBeforeRun + internalIterationsBeforeChunk + chunkIteration
}

func (t *tpsExecutor) createActionsChunk(
	run *loadgen.Run,
	rng *rand.Rand,
	childCount int,
	continueAsNewCounter int,
	remainingInternalIters int,
) []*Action {
	if remainingInternalIters == 0 {
		return []*Action{}
	}

	var chunkActions []*Action
	itersPerChunk := cmp.Or(t.config.ContinueAsNewAfterIter, t.config.InternalIterations) // no CAN? all iters in one chunk
	isLastChunk := remainingInternalIters <= itersPerChunk
	itersPerChunk = min(itersPerChunk, remainingInternalIters) // cap chunk size to remaining iterations

	// Create actions for the current chunk
	for i := 0; i < itersPerChunk; i++ {
		iterationIndex := t.internalIterationIndex(run, remainingInternalIters, i)
		syncActions := []*Action{
			PayloadActivity(t.samplePayloadSize(rng), t.samplePayloadSize(rng), DefaultLocalActivity),
			PayloadActivity(0, t.samplePayloadSize(rng), DefaultLocalActivity),
			PayloadActivity(0, t.samplePayloadSize(rng), DefaultLocalActivity),
			// TODO: use local activity: server error log "failed to set query completion state to succeeded
			t.selfClientActivity(ClientActions(t.createSelfQuery()), DefaultRemoteActivity),
		}

		if t.config.IncludeDescribe {
			syncActions = append(syncActions,
				t.selfClientActivity(ClientActions(t.createSelfDescribe()), DefaultRemoteActivity),
			)
		}

		childCount++
		asyncActions := []*Action{
			t.createChildWorkflowAction(run, childCount, rng),
			PayloadActivity(t.samplePayloadSize(rng), t.samplePayloadSize(rng), DefaultRemoteActivity),
			PayloadActivity(t.samplePayloadSize(rng), t.samplePayloadSize(rng), DefaultRemoteActivity),
			PayloadActivity(0, t.samplePayloadSize(rng), DefaultLocalActivity),
			PayloadActivity(0, t.samplePayloadSize(rng), DefaultLocalActivity),
			GenericActivity("noop", DefaultLocalActivity),
			t.selfClientActivity(ClientActions(t.createSelfQuery()), DefaultRemoteActivity),
			t.selfClientActivity(ClientActions(t.createSelfSignal()), DefaultLocalActivity),
			t.selfClientActivity(ClientActions(t.createSelfUpdateWithTimer()), DefaultRemoteActivity),
			t.selfClientActivity(ClientActions(t.createSelfUpdateWithPayload()), DefaultRemoteActivity),
			// TODO: use local activity: there is an 8s gap in the event history
			t.selfClientActivity(ClientActions(t.createSelfUpdateWithPayloadAsLocal()), DefaultRemoteActivity),
		}

		// Add retry/timeout/heartbeat activities if flag is enabled.
		if t.config.IncludeRetryScenarios {
			asyncActions = append(asyncActions, retryScenarioActionsWithPolicy(t.config.RetryScenarioTimeout, t.config.RetryScenarioFailAttempts, t.config.RetryScenarioMaxAttempts)...)
		}

		for range t.config.HealthyHeartbeatActivities {
			asyncActions = append(asyncActions,
				healthyHeartbeatActivity(t.config.HealthyHeartbeatDuration, t.config.HealthyHeartbeatTimeout))
		}

		// Add sleep activities, if configured.
		// It simulates custom traffic patterns by generating activities that sleep
		// for a specified duration, with optional priority and fairness keys.
		if t.config.SleepActivities != nil {
			sleepActivityActions := t.config.SleepActivities.Sample(rng)
			for _, sleepAction := range sleepActivityActions {
				asyncActions = append(asyncActions, &Action{
					Variant: &Action_ExecActivity{
						ExecActivity: sleepAction,
					},
				})
			}
		}

		// Add Nexus operations, if configured.
		if t.config.NexusEnabled {
			asyncActions = append(asyncActions, t.createNexusEchoSyncAction())
			asyncActions = append(asyncActions, t.createNexusStartWorkflowAction())
			asyncActions = append(asyncActions, t.createNexusWaitForCancelAction())
			asyncActions = append(asyncActions, t.createNexusAttachCallbacksAction())
			if t.config.IncludeStandaloneNexus {
				asyncActions = append(asyncActions,
					t.createStandaloneNexusOperationAction(&NexusOperationRequest{
						Action: &NexusOperationRequest_WorkflowAction{
							WorkflowAction: &NexusWorkflowAction{
								StartOptions: &NexusWorkflowStartOptions{
									WorkflowInput: &WorkflowInput{
										InitialActions: ListActionSet(NewEmptyReturnResultAction()),
									},
								},
								Action: &NexusWorkflowAction_Start{Start: &emptypb.Empty{}},
							},
						},
					}),
					t.createStandaloneNexusOperationAction(&NexusOperationRequest{
						Action: &NexusOperationRequest_Echo{Echo: "hello"},
					}),
				)
			}
			if t.config.IncludeNexusStandaloneActivity {
				asyncActions = append(asyncActions, t.createNexusStandaloneActivityAction())
				if t.config.IncludeStandaloneNexus {
					asyncActions = append(asyncActions,
						t.createStandaloneNexusOperationAction(&NexusOperationRequest{
							Action: &NexusOperationRequest_StartActivity{StartActivity: &ExecuteActivityAction{
								ActivityType: &ExecuteActivityAction_Noop{},
							}},
						}),
					)
				}
			}
			if t.config.IncludeNexusWorkflowActions {
				nexusWorkflowID := fmt.Sprintf("%s/nexus-workflow-%d", run.DefaultStartWorkflowOptions().ID, iterationIndex)
				asyncActions = append(asyncActions, t.createNexusWorkflowActionSequence(nexusWorkflowID))
			}
		}

		// Add standalone activities, if configured.
		if t.config.IncludeStandaloneActivity {
			asyncActions = append(asyncActions, t.createStandaloneActivityAction(loadgen.TaskQueueForRun(run.RunID), rng))
		}

		chunkActions = append(chunkActions, syncActions...)
		chunkActions = append(chunkActions, &Action{
			Variant: &Action_NestedActionSet{
				NestedActionSet: &ActionSet{
					Actions:    asyncActions,
					Concurrent: true,
				},
			},
		})
	}

	if isLastChunk {
		// No more iterations remain, add result action to complete workflow.
		chunkActions = append(chunkActions, &Action{
			Variant: &Action_ReturnResult{
				ReturnResult: &ReturnResultAction{
					ReturnThis: &common.Payload{},
				},
			},
		})
	} else {
		// More iterations remain, create nested ContinueAsNew with more actions.
		chunkActions = append(chunkActions, &Action{
			Variant: &Action_ContinueAsNew{
				ContinueAsNew: &ContinueAsNewAction{
					Arguments: []*common.Payload{
						ConvertToPayload(&WorkflowInput{
							InitialActions: []*ActionSet{
								{
									Actions: t.createActionsChunk(
										run,
										rng,
										childCount,
										continueAsNewCounter+1,
										remainingInternalIters-itersPerChunk),
									Concurrent: false,
								},
							},
						}),
					},
				},
			},
		})
	}

	return chunkActions
}

func retryScenarioActions(timeout time.Duration) []*Action {
	return retryScenarioActionsWithPolicy(timeout, 1, 2)
}

func retryScenarioActionsWithPolicy(timeout time.Duration, failAttempts, maxAttempts int32) []*Action {
	return []*Action{
		DelayActivityWithCancellation(time.Second, 10*time.Second),
		RetryableErrorActivity(failAttempts, RemoteActivityWithRetry(timeout, maxAttempts, 500*time.Millisecond, 1)),
		TimeoutActivity(failAttempts, 0, 2*timeout, timeout, maxAttempts, 500*time.Millisecond, 1),
		HeartbeatActivity(failAttempts, 0, 2*timeout, max(10*time.Second, 2*timeout), timeout, maxAttempts, 500*time.Millisecond, 1),
	}
}

func (t *tpsExecutor) createChildWorkflowAction(run *loadgen.Run, childID int, rng *rand.Rand) *Action {
	return &Action{
		Variant: &Action_ExecChildWorkflow{
			ExecChildWorkflow: &ExecuteChildWorkflowAction{
				Input: []*common.Payload{
					ConvertToPayload(&WorkflowInput{
						InitialActions: []*ActionSet{
							{
								Actions: []*Action{
									PayloadActivity(t.samplePayloadSize(rng), t.samplePayloadSize(rng), DefaultRemoteActivity),
									PayloadActivity(t.samplePayloadSize(rng), t.samplePayloadSize(rng), DefaultRemoteActivity),
									PayloadActivity(t.samplePayloadSize(rng), t.samplePayloadSize(rng), DefaultRemoteActivity),
									NewEmptyReturnResultAction(),
								},
								Concurrent: false,
							},
						},
					}),
				},
				WorkflowId: fmt.Sprintf("%s/child-%d", run.DefaultStartWorkflowOptions().ID, childID),
				SearchAttributes: map[string]*common.Payload{
					loadgen.OmesExecutionIDSearchAttribute: &common.Payload{
						Metadata: map[string][]byte{"encoding": []byte("json/plain"), "type": []byte("Keyword")},
						Data:     fmt.Appendf(nil, "%q", t.config.ExecutionID), // quoted to be valid JSON string
					},
				},
			},
		},
	}
}

func (t *tpsExecutor) createSelfDescribe() *ClientAction {
	return &ClientAction{
		Variant: &ClientAction_DoDescribe{
			DoDescribe: &DoDescribe{},
		},
	}
}

func (t *tpsExecutor) createSelfQuery() *ClientAction {
	return &ClientAction{
		Variant: &ClientAction_DoQuery{
			DoQuery: &DoQuery{
				Variant: &DoQuery_ReportState{
					ReportState: &common.Payloads{},
				},
			},
		},
	}
}

func (t *tpsExecutor) createSelfSignal() *ClientAction {
	return &ClientAction{
		Variant: &ClientAction_DoSignal{
			DoSignal: &DoSignal{
				Variant: &DoSignal_DoSignalActions_{
					DoSignalActions: &DoSignal_DoSignalActions{
						Variant: &DoSignal_DoSignalActions_DoActions{
							DoActions: SingleActionSet(
								NewTimerAction(t.config.SleepTime),
							),
						},
					},
				},
			},
		},
	}
}

func (t *tpsExecutor) createSelfUpdateWithTimer() *ClientAction {
	return &ClientAction{
		Variant: &ClientAction_DoUpdate{
			DoUpdate: &DoUpdate{
				Variant: &DoUpdate_DoActions{
					DoActions: &DoActionsUpdate{
						Variant: &DoActionsUpdate_DoActions{
							DoActions: SingleActionSet(
								NewTimerAction(t.config.SleepTime),
							),
						},
					},
				},
				WithStart: !t.config.OwningExecution && t.maybeWithStart(0.5),
			},
		},
	}
}

func (t *tpsExecutor) createSelfUpdateWithPayload() *ClientAction {
	return &ClientAction{
		Variant: &ClientAction_DoUpdate{
			DoUpdate: &DoUpdate{
				Variant: &DoUpdate_DoActions{
					DoActions: &DoActionsUpdate{
						Variant: &DoActionsUpdate_DoActions{
							DoActions: SingleActionSet(
								PayloadActivity(0, 256, DefaultRemoteActivity),
							),
						},
					},
				},
				WithStart: !t.config.OwningExecution && t.maybeWithStart(0.5),
			},
		},
	}
}

func (t *tpsExecutor) createSelfUpdateWithPayloadAsLocal() *ClientAction {
	return &ClientAction{
		Variant: &ClientAction_DoUpdate{
			DoUpdate: &DoUpdate{
				Variant: &DoUpdate_DoActions{
					DoActions: &DoActionsUpdate{
						Variant: &DoActionsUpdate_DoActions{
							DoActions: SingleActionSet(
								PayloadActivity(0, 256, DefaultLocalActivity),
							),
						},
					},
				},
				WithStart: !t.config.OwningExecution && t.maybeWithStart(0.5),
			},
		},
	}
}

func (t *tpsExecutor) createNexusEchoSyncAction() *Action {
	return NexusOperation(&ExecuteNexusOperation{
		Endpoint: t.config.NexusEndpoint,
		Input: &NexusOperationRequest{
			Action: &NexusOperationRequest_Echo{Echo: "hello"},
		},
		ExpectedOutput: ConvertToPayload("hello"),
	})
}

func (t *tpsExecutor) createNexusStartWorkflowAction() *Action {
	return NexusOperation(&ExecuteNexusOperation{
		Endpoint: t.config.NexusEndpoint,
		Input: &NexusOperationRequest{
			Action: &NexusOperationRequest_WorkflowAction{
				WorkflowAction: &NexusWorkflowAction{
					StartOptions: &NexusWorkflowStartOptions{
						WorkflowInput: &WorkflowInput{
							InitialActions: ListActionSet(NewEmptyReturnResultAction()),
						},
					},
					Action: &NexusWorkflowAction_Start{Start: &emptypb.Empty{}},
				},
			},
		},
	})
}

func (t *tpsExecutor) createNexusWaitForCancelAction() *Action {
	return NexusOperation(&ExecuteNexusOperation{
		Endpoint: t.config.NexusEndpoint,
		Input: &NexusOperationRequest{
			Action: &NexusOperationRequest_WorkflowAction{
				WorkflowAction: &NexusWorkflowAction{
					StartOptions: &NexusWorkflowStartOptions{
						WorkflowInput: &WorkflowInput{
							InitialActions: ListActionSet(
								NewAwaitWorkflowStateAction("never", "resolves"),
							),
						},
					},
					Action: &NexusWorkflowAction_Start{Start: &emptypb.Empty{}},
				},
			},
		},
		AwaitableChoice: &AwaitableChoice{
			Condition: &AwaitableChoice_CancelAfterStarted{
				CancelAfterStarted: &emptypb.Empty{},
			},
		},
	})
}

// createNexusAttachCallbacksAction exercises Nexus USE_EXISTING callback coalescing:
// fire N ops with wait_started, unblock the handler, then await all operation completions.
func (t *tpsExecutor) createNexusAttachCallbacksAction() *Action {
	const numOps = 3
	handlerWfID := "nexus-attach-handler-" + uuid.NewString()

	waitStartedOp := func() *Action {
		return NexusOperation(&ExecuteNexusOperation{
			Endpoint: t.config.NexusEndpoint,
			Input: &NexusOperationRequest{
				Action: &NexusOperationRequest_WorkflowAction{
					WorkflowAction: &NexusWorkflowAction{
						WorkflowId: handlerWfID,
						StartOptions: &NexusWorkflowStartOptions{
							WorkflowIdConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
						},
						Action: &NexusWorkflowAction_Start{Start: &emptypb.Empty{}},
					},
				},
			},
			AwaitableChoice: &AwaitableChoice{
				Condition: &AwaitableChoice_WaitStarted{WaitStarted: &emptypb.Empty{}},
			},
		})
	}
	fanout := make([]*Action, 0, numOps)
	for range numOps {
		fanout = append(fanout, waitStartedOp())
	}

	return &Action{Variant: &Action_NestedActionSet{
		NestedActionSet: &ActionSet{
			Concurrent: false,
			Actions: []*Action{
				{Variant: &Action_NestedActionSet{
					NestedActionSet: &ActionSet{Concurrent: true, Actions: fanout},
				}},
				NexusOperation(&ExecuteNexusOperation{
					Endpoint: t.config.NexusEndpoint,
					Input: &NexusOperationRequest{
						Action: &NexusOperationRequest_WorkflowAction{WorkflowAction: &NexusWorkflowAction{
							WorkflowId: handlerWfID,
							Action: &NexusWorkflowAction_Signal{Signal: &DoSignal{
								Variant: &DoSignal_DoSignalActions_{DoSignalActions: &DoSignal_DoSignalActions{
									Variant: &DoSignal_DoSignalActions_DoActions{
										DoActions: SingleActionSet(NewEmptyReturnResultAction()),
									},
								}},
							}},
						}},
					},
					AwaitableChoice: &AwaitableChoice{
						// The operation futures below are the correctness gate. Do not fail if an
						// active/passive transition replays this after the handler has completed.
						Condition: &AwaitableChoice_Abandon{Abandon: &emptypb.Empty{}},
					},
				}),
				{Variant: &Action_AwaitPendingActions{
					AwaitPendingActions: &AwaitPendingActions{},
				}},
			},
		},
	}}
}

// createNexusStandaloneActivityAction invokes a standalone activity backed Nexus operation from within the workflow.
func (t *tpsExecutor) createNexusStandaloneActivityAction() *Action {
	return NexusOperation(&ExecuteNexusOperation{
		Endpoint: t.config.NexusEndpoint,
		Input: &NexusOperationRequest{
			Action: &NexusOperationRequest_StartActivity{StartActivity: &ExecuteActivityAction{
				ActivityType: &ExecuteActivityAction_Noop{},
			}},
		},
	})
}

// createNexusWorkflowActionSequence exercises workflow messaging through one Nexus target.
func (t *tpsExecutor) createNexusWorkflowActionSequence(workflowID string) *Action {
	return &Action{Variant: &Action_NestedActionSet{NestedActionSet: &ActionSet{Actions: []*Action{
		t.createNexusSignalWithStartAction(workflowID, &WorkflowInput{}),
		t.createNexusUpdateAction(workflowID),
		t.createNexusSignalAction(workflowID),
		t.createNexusQueryAction(workflowID),
	}}}}
}

func (t *tpsExecutor) createNexusSignalAction(workflowID string) *Action {
	return NexusOperation(&ExecuteNexusOperation{
		Endpoint: t.config.NexusEndpoint,
		Input: &NexusOperationRequest{
			Action: &NexusOperationRequest_WorkflowAction{WorkflowAction: &NexusWorkflowAction{
				WorkflowId: workflowID,
				Action: &NexusWorkflowAction_Signal{Signal: &DoSignal{
					Variant: &DoSignal_DoSignalActions_{DoSignalActions: &DoSignal_DoSignalActions{
						Variant: &DoSignal_DoSignalActions_DoActionsInMain{
							DoActionsInMain: SingleActionSet(NewEmptyReturnResultAction()),
						},
					}},
				}},
			}},
		},
		ExpectedOutput: ConvertToPayload(workflowID),
	})
}

func (t *tpsExecutor) createNexusSignalWithStartAction(workflowID string, workflowInput *WorkflowInput) *Action {
	return NexusOperation(&ExecuteNexusOperation{
		Endpoint: t.config.NexusEndpoint,
		Input: &NexusOperationRequest{
			Action: &NexusOperationRequest_WorkflowAction{WorkflowAction: &NexusWorkflowAction{
				WorkflowId:   workflowID,
				StartOptions: &NexusWorkflowStartOptions{WorkflowInput: workflowInput},
				Action: &NexusWorkflowAction_Signal{Signal: &DoSignal{
					Variant: &DoSignal_DoSignalActions_{DoSignalActions: &DoSignal_DoSignalActions{
						Variant: &DoSignal_DoSignalActions_DoActions{
							DoActions: SingleActionSet(NewTimerAction(time.Millisecond)),
						},
					}},
					WithStart: true,
				}},
			}},
		},
		ExpectedOutput: ConvertToPayload(workflowID),
	})
}

func (t *tpsExecutor) createNexusUpdateAction(workflowID string) *Action {
	return NexusOperation(&ExecuteNexusOperation{
		Endpoint: t.config.NexusEndpoint,
		Input: &NexusOperationRequest{
			Action: &NexusOperationRequest_WorkflowAction{WorkflowAction: &NexusWorkflowAction{
				WorkflowId: workflowID,
				Action: &NexusWorkflowAction_Update{Update: &DoUpdate{
					Variant: &DoUpdate_DoActions{DoActions: &DoActionsUpdate{
						Variant: &DoActionsUpdate_DoActions{DoActions: SingleActionSet(
							NewReturnResultAction(ConvertToPayload(workflowID)),
						)},
					}},
				}},
			}},
		},
		ExpectedOutput: ConvertToPayload(workflowID),
	})
}

func (t *tpsExecutor) createNexusQueryAction(workflowID string) *Action {
	return NexusOperation(&ExecuteNexusOperation{
		Endpoint: t.config.NexusEndpoint,
		Input: &NexusOperationRequest{
			Action: &NexusOperationRequest_WorkflowAction{
				WorkflowAction: &NexusWorkflowAction{
					WorkflowId: workflowID,
					Action: &NexusWorkflowAction_Query{
						Query: &DoQuery{
							Variant: &DoQuery_ReportState{
								ReportState: &common.Payloads{},
							},
						},
					},
				},
			},
		},
	})
}

func (t *tpsExecutor) createStandaloneNexusOperationAction(input *NexusOperationRequest) *Action {
	return ClientActivity(ClientActions(&ClientAction{
		Variant: &ClientAction_DoStandaloneNexusOperation{
			DoStandaloneNexusOperation: &DoStandaloneNexusOperation{
				Operation: &ExecuteNexusOperation{
					Endpoint:  t.config.NexusEndpoint,
					Operation: KitchenSinkNexusOperationName,
					Input:     input,
				},
			},
		},
	}), DefaultRemoteActivity)
}

// Keep heartbeat timeouts observable rather than masking them with activity retries.
func healthyHeartbeatActivity(duration, heartbeatTimeout time.Duration) *Action {
	return &Action{
		Variant: &Action_ExecActivity{
			ExecActivity: &ExecuteActivityAction{
				ActivityType: &ExecuteActivityAction_Heartbeat{
					Heartbeat: &ExecuteActivityAction_HeartbeatTimeoutActivity{
						SuccessDuration:   durationpb.New(duration),
						HeartbeatInterval: durationpb.New(heartbeatTimeout / 4),
					},
				},
				StartToCloseTimeout: durationpb.New(duration + heartbeatTimeout),
				HeartbeatTimeout:    durationpb.New(heartbeatTimeout),
				RetryPolicy:         &common.RetryPolicy{MaximumAttempts: 1},
				Locality:            &ExecuteActivityAction_Remote{Remote: &RemoteActivityOptions{}},
			},
		},
	}
}

func (t *tpsExecutor) createStandaloneActivityAction(taskQueue string, rng *rand.Rand) *Action {
	size := int32(t.samplePayloadSize(rng))
	return ClientActivity(ClientActions(&ClientAction{
		Variant: &ClientAction_DoStandaloneActivity{
			DoStandaloneActivity: &DoStandaloneActivity{
				Activity: &ExecuteActivityAction{
					ActivityType: &ExecuteActivityAction_Payload{
						Payload: &ExecuteActivityAction_PayloadActivity{
							BytesToReceive: size,
							BytesToReturn:  size,
						},
					},
					TaskQueue:           taskQueue,
					StartToCloseTimeout: durationpb.New(30 * time.Second),
					RetryPolicy: &common.RetryPolicy{
						InitialInterval:    durationpb.New(100 * time.Millisecond),
						BackoffCoefficient: 1,
					},
				},
			},
		},
	}), DefaultRemoteActivity)
}

func (t *tpsExecutor) maybeWithStart(likelihood float64) bool {
	t.lock.Lock()
	defer t.lock.Unlock()
	return t.rng.Float64() <= likelihood
}

func (t *tpsExecutor) selfClientActivity(seq *ClientSequence, factory ActionFactory[ExecuteActivityAction]) *Action {
	action := ClientActivity(seq, factory)
	if t.config.OwningExecution {
		action.GetExecActivity().GetClient().TargetPolicy = ExecuteActivityAction_ClientActivity_OWNING_EXECUTION
	}
	return action
}
