package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/temporalio/omes/internal/workerctl"
	"github.com/temporalio/omes/loadgen"
)

func runWorkerCmd() *cobra.Command {
	var r workerRunner
	cmd := &cobra.Command{
		Use:   "run-worker",
		Short: "Run a worker",
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if err := applyEnvFallbacks(cmd.Flags(), "OMES_"); err != nil {
				return err
			}
			if err := requireFlagsOrEnv(cmd.Flags(), "OMES_", "language", "run-id"); err != nil {
				return err
			}
			r.preRun()
			return nil
		},
		Run: func(cmd *cobra.Command, args []string) {
			ctx, cancel := withCancelOnInterrupt(cmd.Context())
			defer cancel()
			exitOnError(cmd, r.Logger, loadgen.PhaseRun, r.run(ctx))
		},
	}
	r.addCLIFlags(cmd.Flags())
	return cmd
}

type workerRunner struct {
	workerctl.Runner
	builder workerBuilder
}

func (r *workerRunner) addCLIFlags(fs *pflag.FlagSet) {
	r.builder.addCLIFlags(fs)
	fs.StringVar(&r.AppName, "app", "", "Worker app entrypoint to run")
	r.ScenarioID.AddCLIFlags(fs)
	fs.BoolVar(&r.RetainTempDir, "retain-temp-dir", false,
		"If set, retain the temp directory created if one wasn't given")
	fs.DurationVar(&r.GracefulShutdownDuration, "graceful-shutdown-duration", 30*time.Second,
		"Time to wait for worker to respond to interrupt before killing it")
	fs.BoolVar(&r.EmbeddedServer, "embedded-server", false, "Set to run in a local embedded server")
	fs.StringVar(&r.EmbeddedServerAddress, "embedded-server-address", "", "Address to bind local embedded server to")
	fs.IntVar(&r.TaskQueueIndexSuffixStart, "task-queue-suffix-index-start", 0, "Inclusive start for task queue suffix range")
	fs.IntVar(&r.TaskQueueIndexSuffixEnd, "task-queue-suffix-index-end", 0, "Inclusive end for task queue suffix range")
	fs.StringVar(&r.WorkerProfile, "worker-profile", "", "Worker configuration profile to apply in the worker harness")
	fs.AddFlagSet(r.ClientOptions.FlagSet())
	fs.AddFlagSet(r.MetricsOptions.FlagSet("worker-"))
	fs.AddFlagSet(r.WorkerOptions.FlagSet())
}

func (r *workerRunner) preRun() {
	r.builder.preRun()
	r.Runner.Builder = r.builder.Builder
	r.TaskQueueName = loadgen.TaskQueueForRun(r.ScenarioID.RunID)
}

func (r *workerRunner) run(ctx context.Context) error {
	repoDir, err := getRepoDir()
	if err != nil {
		return loadgen.InOperation(loadgen.PhaseSetup, "find-project-root", fmt.Errorf("failed to get root directory: %w", err))
	}
	return r.Run(ctx, workerctl.BaseDir(repoDir, r.SdkOptions.Language))
}

func withCancelOnInterrupt(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}
