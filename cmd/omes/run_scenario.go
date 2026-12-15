package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.temporal.io/sdk/client"
	"go.uber.org/zap"

	"github.com/temporalio/omes/clioptions"
	"github.com/temporalio/omes/loadgen"
)

func (r *scenarioRunner) command() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run-scenario",
		Short: "Run scenario",
		PreRun: func(cmd *cobra.Command, args []string) {
			r.preRun()
		},
		Run: func(cmd *cobra.Command, args []string) {
			ctx, cancel := withCancelOnInterrupt(cmd.Context())
			defer cancel()
			exitOnError(cmd, r.logger, loadgen.PhaseRun, r.run(ctx))
		},
	}
	r.addCLIFlags(cmd.Flags())
	cmd.MarkFlagRequired("scenario")
	cmd.MarkFlagRequired("run-id")
	return cmd
}

type scenarioRunner struct {
	scenarioRunConfig
	scenario       clioptions.ScenarioID
	logger         *zap.SugaredLogger
	connectTimeout time.Duration
	clientOptions  clioptions.ClientOptions
	metricsOptions clioptions.MetricsOptions
	loggingOptions clioptions.LoggingOptions
	counter        *loadgen.RunCounter
	state          func() any
}

type scenarioRunConfig struct {
	iterations                    int
	duration                      time.Duration
	maxConcurrent                 int
	maxIterationsPerSecond        float64
	maxIterationAttempts          int
	namespaceNotActiveRetryWindow time.Duration
	scenarioOptions               []string
	timeout                       time.Duration
	doNotRegisterSearchAttributes bool
	ignoreAlreadyStarted          bool
	exportHistoriesDir            string
	exportHistoriesFilter         string
	continueOnIterationFailure    bool
	exportResultFile              string
	exportResultInterval          time.Duration
}

func (r *scenarioRunner) addCLIFlags(fs *pflag.FlagSet) {
	r.scenario.AddCLIFlags(fs)
	r.scenarioRunConfig.addCLIFlags(fs)
	fs.DurationVar(&r.connectTimeout, "connect-timeout", 0, "Duration to try to connect to server before failing")
	fs.AddFlagSet(r.clientOptions.FlagSet())
	fs.AddFlagSet(r.metricsOptions.FlagSet(""))
	fs.AddFlagSet(r.loggingOptions.FlagSet())
}

func (r *scenarioRunConfig) addCLIFlags(fs *pflag.FlagSet) {
	fs.IntVar(&r.iterations, "iterations", 0, "Override default iterations for the scenario (cannot be provided with duration)")
	fs.DurationVar(&r.duration, "duration", 0, "Override duration for the scenario (cannot be provided with iteration)."+
		" This is the amount of time for which we will start new iterations of the scenario.")
	fs.Float64Var(&r.maxIterationsPerSecond, "max-iterations-per-second", 0, "Override iterations per second rate limit for the scenario."+
		" This is the maximum rate at which we will start new iterations of the scenario.")
	fs.IntVar(&r.maxIterationAttempts, "max-iteration-attempts", 1, "Maximum attempts per iteration")
	fs.DurationVar(&r.namespaceNotActiveRetryWindow, "namespace-not-active-retry-window", 0,
		"Per-iteration retry window for NamespaceNotActive errors (0 disables)."+
			" Each retry replays the iteration from its start, so enable it only for iterations safe to repeat."+
			" It applies to the generic executor; ebb_and_flow, state_transitions_steady and project scenarios cannot use it.")
	fs.DurationVar(&r.timeout, "timeout", 0, "If set, the scenario will stop after this amount of"+
		" time has elapsed. Any still-running iterations will be cancelled, and omes will exit nonzero.")
	fs.IntVar(&r.maxConcurrent, "max-concurrent", 0, "Override max-concurrent for the scenario")
	fs.StringArrayVar(&r.scenarioOptions, "option", nil, "Option specific to the chosen scenario, in key=value format."+
		" Repeatable. Run 'omes list-scenarios' to see which options a scenario accepts, with their types and defaults")
	fs.BoolVar(&r.doNotRegisterSearchAttributes, "do-not-register-search-attributes", false,
		"Do not register the default search attributes used by scenarios. "+
			"If the search attributes are not registed by the scenario they must be registered through some other method")
	fs.BoolVar(&r.ignoreAlreadyStarted, "ignore-already-started", false,
		"Ignore if a workflow with the same ID already exists. A Scenario may choose to override this behavior.")
	fs.StringVar(&r.exportHistoriesDir, "export-histories-dir", "", "Export workflow histories to this directory")
	fs.StringVar(&r.exportHistoriesFilter, "export-histories-filter", "all", "Filter which workflows are exported by execution status (options: 'failed', 'terminated', 'failed,terminated', 'all'). Default is 'all'")
	fs.BoolVar(&r.continueOnIterationFailure, "continue-on-iteration-failure", false, "Continue running iterations even if an iteration fails")
	fs.StringVar(&r.exportResultFile, "export-result-file", "", "Write the run result as JSON to this path on exit")
	fs.DurationVar(&r.exportResultInterval, "export-result-interval", 0, "Rewrite the result file with running snapshots at this interval (0 writes only on exit; requires --export-result-file)")
}

func (r *scenarioRunner) preRun() {
	r.logger = r.loggingOptions.MustCreateLogger()
}

// validateInput checks everything that can be judged from the command line alone
// and resolves the scenario's options.
//
// It touches nothing external — no server, no worker, no files beyond the @-file
// option values — so callers can run it before doing expensive setup and report a
// typo immediately rather than after a build or a connection attempt.
func (r *scenarioRunner) validateInput() (*loadgen.Scenario, *loadgen.OptionSet, error) {
	scenario := loadgen.GetScenario(r.scenario.Scenario)
	if scenario == nil {
		return nil, nil, loadgen.NewScenarioNotFoundError(r.scenario.Scenario)
	} else if r.scenario.RunID == "" {
		return nil, nil, loadgen.NewUsageError("--run-id must not be empty")
	} else if r.iterations > 0 && r.duration > 0 {
		return nil, nil, loadgen.NewUsageError("--iterations and --duration cannot be combined; " +
			"use --iterations to run a fixed number of times, or --duration to keep starting " +
			"iterations for a period")
	} else if r.namespaceNotActiveRetryWindow < 0 {
		return nil, nil, loadgen.NewUsageError("--namespace-not-active-retry-window must not be negative")
	} else if r.exportResultInterval < 0 {
		return nil, nil, loadgen.NewUsageError("--export-result-interval must not be negative")
	} else if r.exportResultInterval > 0 && r.exportResultFile == "" {
		return nil, nil, loadgen.NewUsageError("--export-result-interval requires --export-result-file")
	}

	// Parse options
	scenarioOptions := make(map[string]string, len(r.scenarioOptions))
	for _, v := range r.scenarioOptions {
		pieces := strings.SplitN(v, "=", 2)
		if len(pieces) != 2 {
			return nil, nil, loadgen.NewUsageError("--option %q is not in key=value format", v)
		}
		key, value := pieces[0], pieces[1]

		// If the value starts with '@', read the file and use its contents as the value.
		if after, ok := strings.CutPrefix(value, "@"); ok {
			filePath := after
			data, err := os.ReadFile(filePath)
			if err != nil {
				return nil, nil, loadgen.NewUsageError("--option %s reads from file %q, which could not be read: %v",
					key, filePath, err)
			}
			value = string(data)
		}
		scenarioOptions[key] = value
	}

	resolvedOptions, resolveErr := scenario.ResolveOptions(scenarioOptions)
	if resolveErr != nil {
		return nil, nil, &loadgen.InvalidOptionsError{ScenarioName: r.scenario.Scenario, Err: resolveErr}
	}
	return scenario, resolvedOptions, nil
}

func (r *scenarioRunner) run(ctx context.Context) (retErr error) {
	defer r.finish(ctx, &retErr)
	return r.runScenario(ctx)
}

func (r *scenarioRunner) finish(ctx context.Context, runErr *error) {
	panicValue := recover()
	if panicValue != nil {
		*runErr = fmt.Errorf("panic: %v", panicValue)
		defer func() { panic(panicValue) }()
	}
	if r.exportResultFile == "" {
		return
	}

	// Write result export file
	end := runEnd{
		finished: true,
		err:      *runErr,
		ctxErr:   ctx.Err(),
		panicked: panicValue != nil,
	}
	result := newRunResult(end, r.snapshotCounts(), r.currentState())
	if err := result.write(r.exportResultFile); err != nil {
		*runErr = errors.Join(*runErr, loadgen.InOperation(loadgen.PhaseTeardown, "write-result", err))
	}
}

func (r *scenarioRunner) runScenario(ctx context.Context) error {
	scenario, resolvedOptions, err := r.validateInput()
	if err != nil {
		return loadgen.InOperation(loadgen.PhaseSetup, "validate-input", err)
	}

	metrics := r.metricsOptions.MustCreateMetrics(ctx, r.logger)
	defer metrics.Shutdown(ctx, r.logger, r.scenario.Scenario, r.scenario.RunID, r.scenario.RunFamily)
	start := time.Now()
	var client client.Client
	for {
		client, err = r.clientOptions.Dial(metrics, r.logger)
		if err == nil {
			break
		}
		// Only fail if past wait period
		if time.Since(start) > r.connectTimeout {
			return loadgen.InOperation(loadgen.PhaseSetup, "dial", fmt.Errorf("failed dialing: %w", err))
		}
		// Wait 300ms and try again
		time.Sleep(300 * time.Millisecond)
	}
	defer client.Close()

	// Finalize any capability-gated feature options against the namespace under
	// test. This needs a dialed client, so it cannot happen in validateInput with
	// the rest of the option resolution. Wrapped as an InvalidOptionsError so an
	// explicitly-enabled-but-unsupported feature prints as the usage error it is,
	// rather than a fatal stack trace.
	if err := loadgen.ResolveFeatureOptions(ctx, client, r.clientOptions.Namespace, resolvedOptions, r.logger); err != nil {
		return loadgen.InOperation(loadgen.PhaseSetup, "resolve-features", &loadgen.InvalidOptionsError{ScenarioName: r.scenario.Scenario, Err: err})
	}

	repoDir, err := getRepoDir()
	if err != nil {
		return loadgen.InOperation(loadgen.PhaseSetup, "find-project-root", fmt.Errorf("failed to get root directory: %w", err))
	}

	metricsHandler := metrics.NewHandler()
	r.counter = loadgen.NewRunCounter(newIterationMetrics(metricsHandler, r.scenario.Scenario))

	// Generate a random execution ID to ensure no two executions with the same RunID collide
	executionID, err := generateExecutionID()
	if err != nil {
		return loadgen.InOperation(loadgen.PhaseSetup, "generate-execution-id", fmt.Errorf("failed to generate execution ID: %w", err))
	}

	scenarioInfo := loadgen.ScenarioInfo{
		ScenarioName:   r.scenario.Scenario,
		RunID:          r.scenario.RunID,
		ExecutionID:    executionID,
		Logger:         r.logger,
		MetricsHandler: metricsHandler,
		Client:         client,
		ClientOptions:  r.clientOptions,
		Options:        resolvedOptions,
		Namespace:      r.clientOptions.Namespace,
		RootPath:       repoDir,
		ExportOptions: loadgen.ExportOptions{
			ExportHistoriesDir:    r.exportHistoriesDir,
			ExportHistoriesFilter: r.exportHistoriesFilter,
		},
	}
	executor := scenario.ExecutorFn()
	err = r.runWithSnapshots(ctx, executor, scenarioInfo)
	if err != nil {
		return loadgen.InOperation(loadgen.PhaseRun, "execute-scenario", fmt.Errorf("failed scenario: %w", err))
	}
	err = loadgen.ExportWorkflowHistories(ctx, scenarioInfo)
	if err != nil {
		scenarioInfo.Logger.Errorf("Error exporting workflow histories:\n %v", err)
	}
	return nil
}

func (r *scenarioRunner) runWithSnapshots(ctx context.Context, executor loadgen.Executor, info loadgen.ScenarioInfo) error {
	info.Configuration = loadgen.RunConfiguration{
		Iterations:                    r.iterations,
		Duration:                      r.duration,
		MaxConcurrent:                 r.maxConcurrent,
		MaxIterationsPerSecond:        r.maxIterationsPerSecond,
		MaxIterationAttempts:          r.maxIterationAttempts,
		NamespaceNotActiveRetryWindow: r.namespaceNotActiveRetryWindow,
		Timeout:                       r.timeout,
		DoNotRegisterSearchAttributes: r.doNotRegisterSearchAttributes,
		IgnoreAlreadyStarted:          r.ignoreAlreadyStarted,
		ContinueOnIterationFailure:    r.continueOnIterationFailure,
		Counter:                       r.counter,
	}
	if r.exportResultFile != "" {
		r.state = scenarioState(executor)
	}
	defer r.writeRunningSnapshots(ctx, r.currentState)()
	return executor.Run(ctx, info)
}

func (r *scenarioRunner) currentState() any {
	if r.state == nil {
		return nil
	}
	return r.state()
}

func scenarioState(executor loadgen.Executor) func() any {
	if state, ok := executor.(interface{ Snapshot() any }); ok {
		return state.Snapshot
	}
	return func() any { return nil }
}

// writeRunningSnapshots periodically rewrites the result file while the scenario runs; stop ends it
// before the final write. Snapshots are best effort: a failed write is logged and the next tick
// retries. `state` is called concurrently with Run, so an executor's Snapshot must be safe for
// concurrent use and return a copy.
func (r *scenarioRunner) writeRunningSnapshots(ctx context.Context, state func() any) (stop func()) {
	if r.exportResultFile == "" || r.exportResultInterval <= 0 {
		return func() {}
	}

	ctx, cancel := context.WithCancel(ctx)
	ticker := time.NewTicker(r.exportResultInterval)

	var wg sync.WaitGroup
	wg.Go(func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				result := newRunResult(runEnd{}, r.snapshotCounts(), state())
				if err := result.write(r.exportResultFile); err != nil {
					r.logger.Warnf("Failed to write running result snapshot: %v", err)
				}
			}
		}
	})

	return func() {
		cancel()
		// Wait for any in-flight snapshot before the final writer can run.
		wg.Wait()
	}
}

func (r *scenarioRunner) snapshotCounts() loadgen.RunCounts {
	if r.counter != nil {
		return r.counter.Snapshot()
	}
	return loadgen.RunCounts{}
}
