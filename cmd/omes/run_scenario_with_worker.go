package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/temporalio/omes/clioptions"
	"github.com/temporalio/omes/internal/workerctl"
	"github.com/temporalio/omes/loadgen"
)

func runScenarioWithWorkerCmd() *cobra.Command {
	var r workerWithScenarioRunner
	cmd := &cobra.Command{
		Use:   "run-scenario-with-worker",
		Short: "Run a worker and a scenario",
		PreRun: func(cmd *cobra.Command, args []string) {
			r.preRun()
		},
		Run: func(cmd *cobra.Command, args []string) {
			ctx, cancel := withCancelOnInterrupt(cmd.Context())
			defer cancel()
			exitOnError(r.Logger, r.run(ctx))
		},
	}
	r.addCLIFlags(cmd.Flags())
	cmd.MarkFlagRequired("scenario")
	cmd.MarkFlagRequired("language")
	return cmd
}

type workerWithScenarioRunner struct {
	workerRunner
	scenarioRunConfig
	metricsOptions clioptions.MetricsOptions
}

func (r *workerWithScenarioRunner) addCLIFlags(fs *pflag.FlagSet) {
	r.workerRunner.addCLIFlags(fs)
	r.scenarioRunConfig.addCLIFlags(fs)
	fs.AddFlagSet(r.metricsOptions.FlagSet(""))
}

func (r *workerWithScenarioRunner) preRun() {
	r.workerRunner.preRun()
}

func (r *workerWithScenarioRunner) run(ctx context.Context) (retErr error) {
	srunner := scenarioRunner{
		logger:            r.Logger,
		scenario:          r.ScenarioID,
		scenarioRunConfig: r.scenarioRunConfig,
		metricsOptions:    r.metricsOptions,
	}
	defer srunner.finish(ctx, &retErr)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if r.SdkOptions.Language == clioptions.LangRust {
		if options, changed := disableSelfTargetedNexus(r.ScenarioID.Scenario, r.scenarioOptions); changed {
			r.Logger.Infof("Rust workers cannot handle Nexus operations; defaulting --option %s=false",
				loadgen.NexusEnabledOption)
			// Keep the runner's copied options in sync with the Rust defaults.
			r.scenarioOptions = options
			srunner.scenarioOptions = options
		}
		if r.ScenarioID.Scenario == "fuzzer" {
			r.scenarioOptions = rustFuzzerOptions(r.scenarioOptions)
			srunner.scenarioOptions = r.scenarioOptions
		}
	}
	if r.SdkOptions.Language == clioptions.LangRuby && r.ScenarioID.Scenario == "fuzzer" &&
		!slices.ContainsFunc(r.scenarioOptions, func(option string) bool {
			key, _, _ := strings.Cut(option, "=")
			return key == loadgen.NexusActionsOption
		}) {
		r.Logger.Info("Ruby Kitchen Sink does not support Nexus; defaulting --option nexus-actions=false")
		r.scenarioOptions = append(r.scenarioOptions, loadgen.NexusActionsOption+"=false")
		srunner.scenarioOptions = r.scenarioOptions
	}
	if r.ScenarioID.Scenario == "fuzzer" &&
		!r.WorkerOptions.FlagSet().Changed("worker-err-on-unimplemented") {
		if err := r.WorkerOptions.FlagSet().Set("worker-err-on-unimplemented", "true"); err != nil {
			return err
		}
	}

	// Reject bad input before building and starting a worker, which for some
	// languages takes minutes. Judging that needs only the scenario name and run
	// config, so this runner deliberately carries no client options yet.
	if _, _, err := srunner.validateInput(); err != nil {
		return err
	}

	// Start worker and wait on error or started
	workerErrCh := make(chan error, 1)
	workerStartCh := make(chan struct{})
	r.OnWorkerStarted = func() { close(workerStartCh) }
	go func() {
		repoDir, err := getRepoDir()
		if err != nil {
			workerErrCh <- fmt.Errorf("failed to get root directory: %w", err)
			return
		}
		workerErrCh <- r.Run(ctx, workerctl.BaseDir(repoDir, r.SdkOptions.Language))
	}()
	select {
	case err := <-workerErrCh:
		return fmt.Errorf("worker did not start: %w", err)
	case <-workerStartCh:
	}

	// Run scenario. The client options are read only now that the worker has
	// started, since starting an embedded server rewrites the server address.
	srunner.clientOptions = r.ClientOptions
	scenarioErr := srunner.runScenario(ctx)
	cancel()

	// Wait for worker complete
	workerErr := <-workerErrCh
	if scenarioErr != nil {
		if workerErr != nil {
			return fmt.Errorf("worker failed with: %v, scenario failed with: %w", workerErr, scenarioErr)
		}
		return fmt.Errorf("scenario failed: %w", scenarioErr)
	} else if workerErr != nil {
		return fmt.Errorf("worker failed: %w", workerErr)
	}
	return nil
}

func rustFuzzerOptions(options []string) []string {
	hasOption := func(name string) bool {
		return slices.ContainsFunc(options, func(option string) bool {
			key, _, _ := strings.Cut(option, "=")
			return key == name
		})
	}
	options = slices.Clone(options)
	if !hasOption(loadgen.ChildWorkflowMemoOption) {
		options = append(options, loadgen.ChildWorkflowMemoOption+"=false")
	}
	if !hasOption(loadgen.NexusActionsOption) && !hasOption(loadgen.NexusEndpointOption) {
		options = append(options, loadgen.NexusActionsOption+"=false")
	}
	return options
}

// disableSelfTargetedNexus turns off Nexus load for a scenario whose default
// endpoint targets the worker under test, unless the user chose Nexus options
// explicitly. Workers that cannot handle Nexus operations would otherwise hang.
func disableSelfTargetedNexus(scenarioName string, options []string) ([]string, bool) {
	scenario := loadgen.GetScenario(scenarioName)
	if scenario == nil || !slices.ContainsFunc(scenario.DeclaredOptions(), func(o loadgen.DeclaredOption) bool {
		return o.Name == loadgen.NexusEnabledOption
	}) {
		return options, false
	}
	for _, option := range options {
		key, _, _ := strings.Cut(option, "=")
		if key == loadgen.NexusEnabledOption || key == loadgen.NexusEndpointOption {
			return options, false
		}
	}
	return append(slices.Clone(options), loadgen.NexusEnabledOption+"=false"), true
}
