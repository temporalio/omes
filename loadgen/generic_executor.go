package loadgen

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.uber.org/zap"
)

type GenericExecutor struct {
	// Execute runs one iteration and must respond to cancellation and bound cleanup.
	// Run waits for all running tests and their callbacks before returning.
	Execute func(context.Context, *Run) error

	// StopNewIterations, when closed, stops launching new tests and lets running tests finish.
	// Without an iteration or duration limit, run until it closes or cancellation occurs.
	StopNewIterations <-chan struct{}
}

type genericRun struct {
	executor *GenericExecutor
	info     ScenarioInfo
	config   RunConfiguration
	logger   *zap.SugaredLogger
	// Timer capturing E2E execution of each scenario run iteration.
	executeTimer client.MetricsTimer
	// Iteration outcome tallies, used for the end-of-run summary. failed counts
	// only terminal failures tolerated via ContinueOnIterationFailure.
	completed atomic.Int64
	failed    atomic.Int64
}

func (g *GenericExecutor) Run(ctx context.Context, info ScenarioInfo) error {
	r, err := g.newRun(info)
	if err != nil {
		return err
	}
	return r.Run(ctx)
}

func (g *GenericExecutor) newRun(info ScenarioInfo) (*genericRun, error) {
	// When StopNewIterations is set, don't apply the default iteration limit.
	// This lets the caller decide when to stop the load.
	useDefaultIterationLimit := g.StopNewIterations == nil
	info.Configuration.applyDefaults(useDefaultIterationLimit)
	info.Configuration.Counter.runStarted()
	if err := info.Configuration.Validate(); err != nil {
		return nil, fmt.Errorf("invalid scenario: %w", err)
	}
	return &genericRun{
		executor: g,
		info:     info,
		config:   info.Configuration,
		logger:   info.Logger,
		executeTimer: info.MetricsHandler.WithTags(
			map[string]string{"scenario": info.ScenarioName}).Timer("omes_execute_histogram"),
	}, nil
}

// Run schedules concurrent iterations according to the run configuration.
// Each goroutine executes one iteration, including any retries.
func (g *genericRun) Run(ctx context.Context) (retErr error) {
	ctx, cancelRun := context.WithCancel(ctx)
	var inFlight sync.WaitGroup
	doneCh := make(chan error, g.config.MaxConcurrent)
	var lastHandledError error
	// On exit, cancel unfinished work and wait for cleanup and completion callbacks.
	// Add errors from canceled tests to the returned error after waiting for cleanup.
	defer func() {
		g.config.Counter.runFinished(ctx.Err())
		cancelRun()
		// Callers read final counters as soon as Run returns.
		inFlight.Wait()
		if lastHandledError != nil && !errors.Is(retErr, lastHandledError) {
			retErr = errors.Join(retErr, lastHandledError)
		}
		// Preserve results that cancellation prevented the scheduler from consuming.
		for len(doneCh) > 0 {
			retErr = errors.Join(retErr, <-doneCh)
		}
	}()

	if !g.info.Configuration.DoNotRegisterSearchAttributes {
		err := g.info.RegisterDefaultSearchAttributes(ctx)
		if err != nil {
			return InOperation(PhaseSetup, "register-search-attributes", err)
		}
	}

	// If set, timeout overrides the default context.
	if g.config.Timeout > 0 {
		g.logger.Debugf("Will timeout after %v", g.config.Timeout)
		timeoutCtx, cancel := context.WithTimeout(ctx, g.config.Timeout)
		ctx = timeoutCtx
		defer cancel()
	}

	// Canceling durationCtx stops new tests; canceling ctx also stops running tests.
	durationCtx := ctx
	if g.config.Duration > 0 {
		var cancel context.CancelFunc
		durationCtx, cancel = context.WithTimeout(ctx, g.config.Duration)
		defer cancel()
	}
	if g.executor.StopNewIterations != nil {
		var stopScheduling context.CancelFunc
		durationCtx, stopScheduling = withStopNewIterations(durationCtx, g.executor.StopNewIterations)
		defer stopScheduling()
	}

	startTime := time.Now()
	var runErr error
	var currentlyRunning int
	finishIteration := func(err error) {
		currentlyRunning--
		if err != nil {
			// Keep the latest failure without accumulating a long run's error history.
			lastHandledError = err
			if !g.config.ContinueOnIterationFailure {
				runErr = err
			}
		}
	}
	waitOne := func(contextToWaitOn context.Context) {
		select {
		case err := <-doneCh:
			finishIteration(err)
		case <-contextToWaitOn.Done():
		}
	}

	if g.config.Iterations > 0 {
		g.logger.Debugf("Will run %v iterations", g.config.Iterations)
	} else {
		g.logger.Debugf("Will start iterations for %v", g.config.Duration)
	}

	var rateLimiter <-chan time.Time
	if g.config.MaxIterationsPerSecond > 0 {
		g.logger.Debugf("Will run at rate of %v iteration(s) per second", g.config.MaxIterationsPerSecond)
		ticker := time.NewTicker(time.Duration(float64(time.Second) / g.config.MaxIterationsPerSecond))
		defer ticker.Stop()
		rateLimiter = ticker.C
	}

	// Run all until we've gotten an error or reached iteration limit or timeout
	for i := g.info.Configuration.StartFromIteration; runErr == nil && durationCtx.Err() == nil &&
		(g.config.Iterations == 0 || i < g.config.Iterations); i++ {

		// If there is a rate limit, enforce it
		if rateLimiter != nil {
			nextStartAllowed := false
			for !nextStartAllowed && runErr == nil && durationCtx.Err() == nil {
				select {
				case <-rateLimiter:
					nextStartAllowed = true
				case err := <-doneCh:
					finishIteration(err)
				case <-durationCtx.Done():
				}
			}
			if runErr != nil || durationCtx.Err() != nil {
				break
			}
		}

		// If there are already MaxConcurrent running, wait for one
		if currentlyRunning >= g.config.MaxConcurrent {
			waitOne(durationCtx)
			// Exit loop on first error, or if scenario duration has elapsed
			if runErr != nil || durationCtx.Err() != nil {
				break
			}
		}

		// Run concurrently
		g.logger.Debugf("Running iteration %v", i)
		currentlyRunning++
		g.config.Counter.iterationStarted()
		run := g.info.NewRun(i + 1)
		// Count the test before launching it so shutdown waits for it.
		inFlight.Add(1)
		go func() {
			// Mark it done only after callbacks and error reporting finish.
			defer inFlight.Done()
			var err error
			var retryAbandoned bool
			iterStart := time.Now()

			defer func() {
				elapsed := time.Since(iterStart)
				g.executeTimer.Record(elapsed)

				iterErr := err

				// An iteration cut short because the run is stopping is left out of
				// both tallies.
				//
				// Both conditions are needed: the run's context is also done once a
				// run simply finishes, and an iteration can fail with its own
				// cancellation while the run is healthy.
				stopping := retryAbandoned || ctx.Err() != nil && (errors.Is(iterErr, context.Canceled) ||
					errors.As(iterErr, new(*serviceerror.Canceled)))

				g.config.Counter.iterationFinished(run.Iteration, run.attemptCount, iterErr, stopping)

				switch {
				case stopping:
					g.logger.Debugf("Iteration %v abandoned: run is stopping", run.Iteration)
				case iterErr == nil:
					run.Duration = elapsed
					g.completed.Add(1)
					if run.ordinaryRetries() > 0 {
						g.logger.Warnf("Iteration %v recovered on attempt %v; failed attempts %v: %v",
							run.Iteration, run.attemptCount+1, run.failedAttemptIDs, run.lastAttemptErr)
						g.config.Counter.iterationRecovered(run.Iteration, run.attemptCount+1, run.failedAttemptIDs, run.lastAttemptErr)
					}
					if g.config.OnCompletion != nil {
						g.config.OnCompletion(ctx, run)
					}
				default:
					g.failed.Add(1)
					if g.config.OnIterationFailure != nil {
						g.config.OnIterationFailure(ctx, run, iterErr)
					} else if g.config.ContinueOnIterationFailure {
						g.logger.Error(iterErr)
					}
				}

				// Notify the waiter after callbacks finish so Run cannot return before they do.
				// The buffer holds every outstanding result, even after scheduling stops.
				doneCh <- iterErr
			}()

		retryLoop:
			for {
				err = g.executor.Execute(ctx, run)
				if err != nil && g.config.HandleExecuteError != nil {
					err = g.config.HandleExecuteError(ctx, run, err)
				}
				if err == nil {
					break
				}

				// Capture the failed attempt's workflow ID before the retry policy advances the attempt.
				failedID := run.DefaultStartWorkflowOptions().ID
				backoff, retry := run.retryPolicy(err, time.Now())
				switch retry {
				case retryIteration, retryNamespaceNotActive:
					// A recovery lists every replayed attempt, though only ordinary retries make the iteration recovered.
					run.failedAttemptIDs = append(run.failedAttemptIDs, failedID)
					run.lastAttemptErr = err
					if retry == retryNamespaceNotActive {
						// Count the retry when it is scheduled, so no lock is taken between the last deadline check and Execute.
						g.config.Counter.namespaceNotActiveRetried()
						break
					}
					err = fmt.Errorf("iteration %v encountered error: %w", run.Iteration, err)
					g.logger.Error(err)
				case stopRetrying:
					err = fmt.Errorf("iteration %v failed: %w", run.Iteration, err)
					break retryLoop
				}

				select {
				case <-time.After(backoff):
					// wait for backoff, then try again
				case <-ctx.Done():
					if retry == retryIteration {
						break retryLoop
					}
				}
				if retry == retryNamespaceNotActive {
					if ctx.Err() != nil {
						// The scheduler reports the context error. Keep it from replacing an earlier iteration failure.
						err = nil
						retryAbandoned = true
						break retryLoop
					}
					if !time.Now().Before(run.namespaceNotActiveDeadline) {
						err = fmt.Errorf("iteration %v failed: %w", run.Iteration, err)
						break retryLoop
					}
				}
			}
		}()
	}

	// Wait for all to be done or an error to occur. We will wait past the overall duration for
	// executions to complete. It is expected that whatever is running omes may choose to enforce
	// a hard timeout if waiting for started executions to complete exceeds a certain threshold.
	g.logger.Infof("Run cooldown: stopped starting new iterations and waiting for %d iterations to complete",
		currentlyRunning)
	for runErr == nil && currentlyRunning > 0 {
		waitOne(ctx)
		if ctx.Err() != nil {
			return fmt.Errorf("timed out while waiting for runs to complete: %w", errors.Join(ctx.Err(), runErr))
		}
	}
	if runErr != nil {
		return fmt.Errorf("run finished with error after %v: %w", time.Since(startTime), runErr)
	}
	if ctx.Err() != nil {
		return fmt.Errorf("run stopped: %w", ctx.Err())
	}
	// ContinueOnIterationFailure changed only when the run stops (it ran to
	// completion instead of aborting on the first failure); the verdict is
	// unchanged — any terminal iteration failure fails the run. Per-iteration
	// outcomes were tallied into the snapshot, so the caller can read the
	// success/failure counts and apply its own policy on top.
	if failed := g.failed.Load(); failed > 0 {
		completed := g.completed.Load()
		g.logger.Infof("Run completed in %v: %d iterations succeeded, %d failed",
			time.Since(startTime), completed, failed)
		return fmt.Errorf("run completed with %d of %d iterations failed", failed, completed+failed)
	}
	g.logger.Infof("Run completed in %v", time.Since(startTime))
	return nil
}

// withStopNewIterations cancels the returned context when stopNewIterations closes.
// The caller must call cancel on exit to stop the watcher goroutine.
func withStopNewIterations(ctx context.Context, stopNewIterations <-chan struct{}) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	select {
	case <-stopNewIterations:
		cancel()
	default:
		go func() {
			select {
			case <-stopNewIterations:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	return ctx, cancel
}
