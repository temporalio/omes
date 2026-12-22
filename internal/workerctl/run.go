package workerctl

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/pflag"
	"github.com/temporalio/features/sdkbuild"
	"github.com/temporalio/omes/clioptions"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/testsuite"
)

const WorkerProfileEnvVar = "OMES_WORKER_PROFILE"

type Runner struct {
	Builder
	AppName                   string
	RetainTempDir             bool
	GracefulShutdownDuration  time.Duration
	EmbeddedServer            bool
	EmbeddedServerAddress     string
	TaskQueueName             string
	TaskQueueIndexSuffixStart int
	TaskQueueIndexSuffixEnd   int
	WorkerProfile             string
	ScenarioID                clioptions.ScenarioID
	ClientOptions             clioptions.ClientOptions
	MetricsOptions            clioptions.MetricsOptions
	WorkerOptions             clioptions.WorkerOptions
	LoggingOptions            clioptions.LoggingOptions
	OnWorkerStarted           func()
}

func (r *Runner) Run(ctx context.Context, baseDir string) error {
	if r.TaskQueueIndexSuffixStart > r.TaskQueueIndexSuffixEnd {
		return fmt.Errorf("cannot have task queue suffix start past end")
	}
	if r.TaskQueueName == "" {
		return fmt.Errorf("task queue name is required")
	}

	// Run an embedded server if requested
	if r.EmbeddedServer || r.EmbeddedServerAddress != "" {
		// Intentionally don't use context, will stop on defer
		if r.ClientOptions.EnableTLS || r.ClientOptions.ClientCertPath != "" || r.ClientOptions.ClientKeyPath != "" {
			return fmt.Errorf("cannot use TLS with embedded server")
		} else if r.ClientOptions.Address != client.DefaultHostPort {
			return fmt.Errorf("cannot supply non-default client address when using embedded server")
		}
		var devServerArgs []string
		if r.ScenarioID.Scenario == "fuzzer" {
			// Generated Nexus callbacks and standalone commands require these
			// server features. Other scenarios select load from advertised
			// capabilities, so leave their embedded server defaults intact.
			devServerArgs = []string{
				"--dynamic-config-value", "nexusoperation.enableStandalone=true",
				"--dynamic-config-value", "history.enableCHASMCallbacks=true",
				"--dynamic-config-value", "history.enableCHASMSignalBacklinks=true",
				"--dynamic-config-value", "history.enableUpdateCallbacks=true",
				"--dynamic-config-value", "activity.enableStandalone=true",
				"--dynamic-config-value", "activity.enableCallbacks=true",
				"--dynamic-config-value", "history.enableStandaloneActivityOperatorCommands=true",
			}
		}
		server, err := testsuite.StartDevServer(context.Background(), testsuite.DevServerOptions{
			ClientOptions: &client.Options{
				HostPort:  r.EmbeddedServerAddress,
				Namespace: r.ClientOptions.Namespace,
			},
			LogLevel:  "error",
			ExtraArgs: devServerArgs,
		})
		if err != nil {
			return fmt.Errorf("failed starting embedded server: %w", err)
		}
		r.ClientOptions.FlagSet().Set("server-address", server.FrontendHostPort())
		r.Logger.Infof("Started embedded local server at: %v", r.ClientOptions.Address)
		defer func() {
			r.Logger.Info("Stopping embedded local server")
			if err := server.Stop(); err != nil {
				r.Logger.Warnf("Failed stopping embedded local server: %v", err)
			}
		}()
	}

	// If there is not a prepared dir, we must build a temporary one and perform
	// the prep. Otherwise we reload the command from the directory.
	var prog sdkbuild.Program
	if r.DirName == "" {
		// Create temp dir
		tempBaseDir := baseDir
		if r.ProjectName != "" {
			tempBaseDir = ProjectDir(baseDir, r.ProjectName)
		}
		tempDir, err := os.MkdirTemp(tempBaseDir, "omes-temp-")
		if err != nil {
			return fmt.Errorf("failed creating temp dir: %w", err)
		}
		if !r.RetainTempDir {
			defer os.RemoveAll(tempDir)
		}
		r.DirName = filepath.Base(tempDir)

		// Build
		if prog, err = r.Build(ctx, baseDir); err != nil {
			return fmt.Errorf("failed building worker: %w", err)
		}
	} else {
		var err error
		if r.ProjectName != "" {
			baseDir = ProjectDir(baseDir, r.ProjectName)
		}
		loadDir := filepath.Join(baseDir, r.DirName)
		prog, err = LoadProgramFromDir(loadDir, baseDir, r.SdkOptions.Language)
		if err != nil {
			return fmt.Errorf("failed preparing: %w", err)
		}
	}

	// Build command args
	var args []string
	switch r.SdkOptions.Language {
	case clioptions.LangPython:
		// Python needs the module name before the harness subcommand.
		args = append(args, "apps.registry")
	case clioptions.LangTypeScript:
		// Node also needs module before the harness subcommand.
		args = append(args, "./tslib/apps/registry.js")
	}
	if r.AppName != "" {
		args = append(args, "--app", r.AppName)
	}
	args = append(args, "worker")

	args = append(args, "--task-queue", r.TaskQueueName)
	if r.TaskQueueIndexSuffixEnd > 0 {
		args = append(args, "--task-queue-suffix-index-start", strconv.Itoa(r.TaskQueueIndexSuffixStart))
		args = append(args, "--task-queue-suffix-index-end", strconv.Itoa(r.TaskQueueIndexSuffixEnd))
	}
	// Note: --language, --version, --scenario, --run-id are NOT passed to workers.
	// The process metrics sidecar (with /info endpoint) is started by run.go, not the worker.
	args = append(args, passthrough(r.ClientOptions.FlagSet(), "")...)
	args = append(args, passthrough(r.LoggingOptions.FlagSet(), "")...)
	args = append(args, workerMetricsArgs(&r.MetricsOptions)...)
	args = append(args, passthrough(r.WorkerOptions.FlagSet(), "worker-")...)

	cmd, err := prog.NewCommand(context.Background(), args...)
	if err != nil {
		return fmt.Errorf("failed creating command: %w", err)
	}
	cmd.Env = withEnv(cmd.Environ(), WorkerProfileEnvVar, r.WorkerProfile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // set process group ID for shutdown

	// Direct logging output to provided logger, if available.
	if r.LoggingOptions.PreparedLogger != nil {
		cmd.Stdout = NewLogWriter(r.LoggingOptions.PreparedLogger)
		cmd.Stderr = NewLogWriter(r.LoggingOptions.PreparedLogger)
	}

	// Start the command. Do not use the context so we can send interrupt.
	r.Logger.Infof("Starting worker with command: %v", redactAuthHeader(cmd.Args))
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start: %w", err)
	}

	// Start process metrics sidecar if configured (monitors worker PID)
	var sidecar *http.Server
	if r.MetricsOptions.WorkerProcessMetricsAddress != "" {
		// Use MetricsVersionTag if set, otherwise fall back to SdkOptions.Version
		sdkVersion := r.MetricsOptions.MetricsVersionTag
		if sdkVersion == "" {
			sdkVersion = r.SdkOptions.Version
		}
		sidecar = clioptions.StartProcessMetricsSidecar(
			r.Logger,
			r.MetricsOptions.WorkerProcessMetricsAddress,
			cmd.Process.Pid,
			sdkVersion,
			r.WorkerOptions.BuildID,
			r.SdkOptions.Language.String(),
		)
		defer sidecar.Shutdown(context.Background())
	}

	if r.OnWorkerStarted != nil {
		r.OnWorkerStarted()
	}

	// Wait until context done or worker done
	errCh := make(chan error, 1)
	go func() { errCh <- cmd.Wait() }()
	select {
	case err := <-errCh:
		if err == nil {
			err = fmt.Errorf("worker completed unexpectedly without error")
		}
		return fmt.Errorf("worker failed: %w", err)
	case <-ctx.Done():
		// Context cancelled, interrupt worker
		r.Logger.Infof("Sending interrupt to worker, PID: %v", cmd.Process.Pid)
		if err = sendInterrupt(cmd.Process); err != nil {
			return fmt.Errorf("failed to send interrupt to worker: %w", err)
		}

		select {
		case err = <-errCh:
			r.Logger.Infof("Worker exited after interrupt: %v", err)
		case <-time.After(r.GracefulShutdownDuration):
			if err = sendKill(cmd.Process); err != nil {
				return fmt.Errorf("failed to send kill to worker: %w", err)
			}
			if err = <-errCh; err == nil {
				err = fmt.Errorf("worker did not shutdown within graceful timeout")
			}
			if err != nil {
				r.Logger.Warnf("Worker exited after kill: %v", err)
			}
		}
		return nil
	}
}

func passthrough(fs *pflag.FlagSet, prefix string) (flags []string) {
	fs.VisitAll(func(f *pflag.Flag) {
		if !f.Changed {
			return
		}
		flags = append(flags, fmt.Sprintf("--%s=%s",
			strings.TrimPrefix(f.Name, prefix),
			f.Value.String(),
		))
	})
	return
}

// redactAuthHeader hides the value of --auth-header, which passthrough forwards and which holds a credential.
func redactAuthHeader(args []string) []string {
	redacted := slices.Clone(args)
	for i, arg := range redacted {
		if strings.HasPrefix(arg, "--auth-header=") {
			redacted[i] = "--auth-header=<redacted>"
		}
	}
	return redacted
}

// workerMetricsArgs forwards only the SDK metrics listener address. Prometheus
// instance management, export and the process sidecar are handled by Omes itself.
func workerMetricsArgs(options *clioptions.MetricsOptions) []string {
	fs := options.FlagSet("worker-")
	workerFlags := pflag.NewFlagSet("worker_sdk_metrics", pflag.ContinueOnError)
	workerFlags.AddFlag(fs.Lookup("worker-prom-listen-address"))
	return passthrough(workerFlags, "worker-")
}

func sendInterrupt(process *os.Process) error {
	if runtime.GOOS == "windows" {
		return process.Kill()
	}
	return process.Signal(syscall.SIGINT)
}

func sendKill(process *os.Process) error {
	// shutting down the process group (ie including all child processes)
	return syscall.Kill(-process.Pid, syscall.SIGKILL)
}

// withEnv returns a copy of environ with name set to value, replacing any
// existing entry for name. An empty value clears the variable entirely so the
// child process does not inherit it from the ambient environment.
func withEnv(environ []string, name string, value string) []string {
	prefix := name + "="
	nextEnv := slices.DeleteFunc(slices.Clone(environ), func(item string) bool {
		return strings.HasPrefix(item, prefix)
	})
	if value != "" {
		nextEnv = append(nextEnv, prefix+value)
	}
	return nextEnv
}
