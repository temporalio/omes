package loadgen

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type iterationTracker struct {
	sync.Mutex
	seen []int
}

func newIterationTracker() *iterationTracker {
	return &iterationTracker{seen: make([]int, 0)}
}

func (i *iterationTracker) track(iteration int) {
	i.Lock()
	defer i.Unlock()
	i.seen = append(i.seen, iteration)
}

func (i *iterationTracker) assertSeen(t *testing.T, iterations int) {
	i.Lock()
	defer i.Unlock()
	for iter := 1; iter <= iterations; iter++ {
		require.Contains(t, i.seen, iter)
	}
}

func execute(executor *GenericExecutor, runConfig RunConfiguration) error {
	return executeContext(context.Background(), executor, runConfig)
}

func executeContext(ctx context.Context, executor *GenericExecutor, runConfig RunConfiguration) error {
	logger := zap.Must(zap.NewDevelopment())
	defer logger.Sync()
	info := ScenarioInfo{
		MetricsHandler: client.MetricsNopHandler,
		Logger:         logger.Sugar(),
		Configuration:  runConfig,
	}
	return executor.Run(ctx, info)
}

func TestRunHappyPathIterations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := newIterationTracker()
		err := execute(&GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				tracker.track(run.Iteration)
				return nil
			}},
			RunConfiguration{Iterations: 5},
		)
		require.NoError(t, err)
		tracker.assertSeen(t, 5)
	})
}

func TestRunRetriesNamespaceNotActive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		counter := &RunCounter{}
		notActive := &serviceerror.NamespaceNotActive{Message: "namespace is not active"}
		otherNotActive := &serviceerror.NamespaceNotActive{Message: "namespace is still not active"}
		var workflowIDs []string
		start := time.Now()
		err := executeInfo(&GenericExecutor{
			Execute: func(_ context.Context, run *Run) error {
				workflowIDs = append(workflowIDs, run.DefaultStartWorkflowOptions().ID)
				switch len(workflowIDs) {
				case 1:
					return fmt.Errorf("starting workflow: %w", notActive)
				case 2:
					return errors.Join(notActive, fmt.Errorf("other schedule: %w", errors.Join(otherNotActive)))
				default:
					return nil
				}
			},
		}, ScenarioInfo{
			RunID:       "run",
			ExecutionID: "exec",
			Configuration: RunConfiguration{
				Iterations: 1, MaxIterationAttempts: 1, NamespaceNotActiveRetryWindow: time.Second, Counter: counter,
			},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"w-run-exec-1", "w-run-exec-1-a1", "w-run-exec-1-a2"}, workflowIDs)
		require.Equal(t, 2*namespaceNotActiveRetryBackoff, time.Since(start))
		require.Equal(t, RunCounts{
			Iterations: &IterationCounts{Started: 1, Succeeded: 1, NamespaceNotActiveRetries: 2},
			Failures:   []IterationFailure{},
		}, counter.Snapshot())
	})
}

func TestRunNamespaceNotActiveUsesOrdinaryBudget(t *testing.T) {
	notActive := &serviceerror.NamespaceNotActive{Message: "namespace is not active"}
	permissionDenied := serviceerror.NewPermissionDenied("schedule forbidden", "")
	for _, tc := range []struct {
		name   string
		window time.Duration
		cause  error
	}{
		{name: "disabled", cause: notActive},
		{name: "mixed join", window: time.Second, cause: errors.Join(notActive, fmt.Errorf("other schedule: %w", errors.Join(permissionDenied)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := &RunCounter{}
			attempts := 0
			err := execute(&GenericExecutor{
				Execute: func(context.Context, *Run) error {
					attempts++
					if attempts == 1 {
						return tc.cause
					}
					return nil
				},
			}, RunConfiguration{
				Iterations: 1, MaxIterationAttempts: 1, NamespaceNotActiveRetryWindow: tc.window, Counter: counter,
			})
			require.ErrorIs(t, err, tc.cause)
			require.Equal(t, 1, attempts)
			require.Equal(t, &IterationCounts{Started: 1, Failed: 1}, counter.Snapshot().Iterations)
		})
	}
}

func TestRunNamespaceNotActiveRetryWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		counter := &RunCounter{}
		notActive := &serviceerror.NamespaceNotActive{Message: "namespace is not active"}
		window := namespaceNotActiveRetryBackoff + time.Millisecond
		start := time.Now()
		err := execute(&GenericExecutor{
			Execute: func(context.Context, *Run) error { return notActive },
		}, RunConfiguration{
			Iterations: 1, MaxIterationAttempts: 3, NamespaceNotActiveRetryWindow: window, Counter: counter,
		})
		require.ErrorIs(t, err, notActive)
		require.Equal(t, namespaceNotActiveRetryBackoff, time.Since(start))
		require.Equal(t, RunCounts{
			Iterations:       &IterationCounts{Started: 1, Failed: 1, NamespaceNotActiveRetries: 1},
			Failures:         []IterationFailure{{Iteration: 1, Attempt: 2, Error: "iteration 1 failed: namespace is not active"}},
			FailureSummaries: []FailureSummary{SummarizeFailure(PhaseRun, "execute-iteration", notActive)},
		}, counter.Snapshot())
	})
}

func TestRunOrdinaryRetryAfterNamespaceNotActive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		counter := &RunCounter{}
		notActive := &serviceerror.NamespaceNotActive{Message: "namespace is not active"}
		attempts := 0
		start := time.Now()
		err := executeInfo(&GenericExecutor{
			Execute: func(context.Context, *Run) error {
				attempts++
				switch attempts {
				case 1:
					return notActive
				case 2:
					return errors.New("ordinary failure")
				default:
					return nil
				}
			},
		}, ScenarioInfo{
			RunID:       "run",
			ExecutionID: "exec",
			Configuration: RunConfiguration{
				Iterations: 1, MaxIterationAttempts: 2, NamespaceNotActiveRetryWindow: time.Second, Counter: counter,
			},
		})
		require.NoError(t, err)
		require.Equal(t, namespaceNotActiveRetryBackoff+BaseIterationRetryBackoff, time.Since(start))
		require.Equal(t, RunCounts{
			Iterations: &IterationCounts{Started: 1, Succeeded: 1, Recovered: 1, NamespaceNotActiveRetries: 1},
			Failures:   []IterationFailure{},
			Recoveries: []IterationRecovery{{Iteration: 1, Attempt: 3, WorkflowIDs: []string{"w-run-exec-1", "w-run-exec-1-a1"}, Error: "ordinary failure"}},
		}, counter.Snapshot())
	})
}

func TestRunNamespaceNotActiveAfterOrdinaryFailureRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		counter := &RunCounter{}
		notActive := &serviceerror.NamespaceNotActive{Message: "namespace is not active"}
		attempts := 0
		err := executeInfo(&GenericExecutor{
			Execute: func(context.Context, *Run) error {
				attempts++
				switch attempts {
				case 1:
					return errors.New("ordinary failure")
				case 2:
					return notActive
				default:
					return nil
				}
			},
		}, ScenarioInfo{
			RunID:       "run",
			ExecutionID: "exec",
			Configuration: RunConfiguration{
				Iterations: 1, MaxIterationAttempts: 2, NamespaceNotActiveRetryWindow: time.Second, Counter: counter,
			},
		})
		require.NoError(t, err)
		require.Equal(t, RunCounts{
			Iterations: &IterationCounts{Started: 1, Succeeded: 1, Recovered: 1, NamespaceNotActiveRetries: 1},
			Failures:   []IterationFailure{},
			Recoveries: []IterationRecovery{{Iteration: 1, Attempt: 3, WorkflowIDs: []string{"w-run-exec-1", "w-run-exec-1-a1"}, Error: notActive.Error()}},
		}, counter.Snapshot())
	})
}

func TestRunStopsDuringNamespaceNotActiveBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		counter := &RunCounter{}
		failure := errors.New("earlier iteration failed")
		notActive := &serviceerror.NamespaceNotActive{Message: "namespace is not active"}
		err := execute(&GenericExecutor{
			Execute: func(_ context.Context, run *Run) error {
				if run.Iteration == 1 {
					return failure
				}
				return notActive
			},
		}, RunConfiguration{
			Iterations:                    2,
			MaxConcurrent:                 1,
			ContinueOnIterationFailure:    true,
			NamespaceNotActiveRetryWindow: time.Second,
			Timeout:                       namespaceNotActiveRetryBackoff / 2,
			Counter:                       counter,
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, failure)
		require.NotErrorAs(t, err, new(*serviceerror.NamespaceNotActive), "the abandoned attempt's error must not surface")
		// The result is the same whether the scheduler consumes the abandoned completion or drains it.
		require.Equal(t, 1, strings.Count(err.Error(), context.DeadlineExceeded.Error()))
		require.Equal(t, RunCounts{
			Iterations:       &IterationCounts{Started: 2, Failed: 1, NamespaceNotActiveRetries: 1},
			Failures:         []IterationFailure{{Iteration: 1, Attempt: 1, Error: "iteration 1 failed: earlier iteration failed"}},
			FailureSummaries: []FailureSummary{SummarizeFailure(PhaseRun, "execute-iteration", failure)},
			TimedOut:         true,
		}, counter.Snapshot())
	})
}

func TestRunWaitsForOnCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		callbackStarted := make(chan struct{})
		releaseCallback := make(chan struct{})
		runDone := make(chan error, 1)

		go func() {
			runDone <- execute(&GenericExecutor{
				Execute: func(ctx context.Context, run *Run) error {
					return nil
				}},
				RunConfiguration{
					Iterations: 1,
					OnCompletion: func(ctx context.Context, run *Run) {
						close(callbackStarted)
						<-releaseCallback
					},
				},
			)
		}()

		<-callbackStarted

		synctest.Wait()

		returned := false
		select {
		case <-runDone:
			returned = true
		default:
		}
		close(releaseCallback)

		require.False(t, returned, "executor returned before OnCompletion finished")
		require.NoError(t, <-runDone)
	})
}

func TestRunCancellationWaitsForCallbacks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		callbackStarted := make(chan struct{})
		releaseCallback := make(chan struct{})
		callbackFinished := make(chan struct{})
		runDone := make(chan error, 1)
		go func() {
			runDone <- executeContext(ctx, &GenericExecutor{
				Execute: func(context.Context, *Run) error { return nil },
			}, RunConfiguration{
				Iterations: 1,
				OnCompletion: func(context.Context, *Run) {
					close(callbackStarted)
					<-releaseCallback
					close(callbackFinished)
				},
			})
		}()
		<-callbackStarted
		cancel()
		synctest.Wait()
		var runErr error
		returned := false
		select {
		case runErr = <-runDone:
			returned = true
		default:
		}
		close(releaseCallback)
		if !returned {
			runErr = <-runDone
		}
		require.False(t, returned, "Run returned while its completion callback was still running")
		require.ErrorIs(t, runErr, context.Canceled)
		select {
		case <-callbackFinished:
		default:
			t.Fatal("Run returned before the completion callback finished")
		}
	})
}

// Statistics follow the executor's existing classification: an iteration that times out, or whose
// retry is cut short, counts as failed.
func TestRunCancellationClassifiesIterationErrors(t *testing.T) {
	for _, tc := range []struct {
		name           string
		iterationError error
		// cancelOnAttempt cancels the run during that attempt, just before it returns iterationError (0: never).
		cancelOnAttempt int
		configuration   RunConfiguration
		want            RunCounts
	}{
		{
			name:            "context stop",
			iterationError:  context.Canceled,
			cancelOnAttempt: 1,
			configuration:   RunConfiguration{Iterations: 1},
			want: RunCounts{
				Iterations: &IterationCounts{Started: 1},
				Failures:   []IterationFailure{},
			},
		},
		{
			name:            "service stop",
			iterationError:  fmt.Errorf("waiting for workflow: %w", serviceerror.NewCanceled("stopped")),
			cancelOnAttempt: 1,
			configuration:   RunConfiguration{Iterations: 1},
			want: RunCounts{
				Iterations: &IterationCounts{Started: 1},
				Failures:   []IterationFailure{},
			},
		},
		{
			name:           "service cancellation while running",
			iterationError: serviceerror.NewCanceled("workflow canceled"),
			configuration:  RunConfiguration{Iterations: 1},
			want: RunCounts{
				Iterations: &IterationCounts{Started: 1, Failed: 1},
				Failures:   []IterationFailure{{Iteration: 1, Attempt: 1, Error: "iteration 1 failed: workflow canceled"}},
			},
		},
		{
			name:            "failure during stop",
			iterationError:  errors.New("workflow failed"),
			cancelOnAttempt: 1,
			configuration:   RunConfiguration{Iterations: 1},
			want: RunCounts{
				Iterations: &IterationCounts{Started: 1, Failed: 1},
				Failures:   []IterationFailure{{Iteration: 1, Attempt: 1, Error: "iteration 1 failed: workflow failed"}},
			},
		},
		{
			name:           "timeout",
			iterationError: context.DeadlineExceeded,
			configuration:  RunConfiguration{Iterations: 1, MaxIterationAttempts: 2, Timeout: time.Second},
			want: RunCounts{
				Iterations: &IterationCounts{Started: 1, Failed: 1},
				Failures:   []IterationFailure{{Iteration: 1, Attempt: 1, Error: "iteration 1 encountered error: context deadline exceeded"}},
				TimedOut:   true,
			},
		},
		{
			name:            "interrupted retry",
			iterationError:  errors.New("transient failure"),
			cancelOnAttempt: 1,
			configuration:   RunConfiguration{Iterations: 1, MaxIterationAttempts: 2},
			want: RunCounts{
				Iterations: &IterationCounts{Started: 1, Failed: 1},
				Failures:   []IterationFailure{{Iteration: 1, Attempt: 1, Error: "iteration 1 encountered error: transient failure"}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var failed atomic.Int64
				configuration := tc.configuration
				counter := &RunCounter{}
				configuration.Counter = counter
				configuration.OnIterationFailure = func(context.Context, *Run, error) { failed.Add(1) }
				err := executeContext(ctx, &GenericExecutor{
					Execute: func(ctx context.Context, run *Run) error {
						if tc.configuration.Timeout > 0 {
							<-ctx.Done()
						}
						if run.attemptCount+1 == tc.cancelOnAttempt {
							cancel()
						}
						return tc.iterationError
					},
				}, configuration)
				require.Error(t, err)
				require.Equal(t, tc.want.Iterations.Failed, failed.Load())
				counts := counter.Snapshot()
				if tc.want.Iterations.Failed > 0 {
					tc.want.FailureSummaries = []FailureSummary{SummarizeFailure(PhaseRun, "execute-iteration", tc.iterationError)}
				}
				// Classification only; TestGenericExecutorRunCounterEffectiveDefaults covers default iteration counts.
				require.Equal(t, tc.want, counts)
			})
		})
	}
}

func TestRunErrorWaitsForInFlightCallbacks(t *testing.T) {
	for _, timeout := range []time.Duration{0, time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				callbackStarted := make(chan struct{})
				releaseCallback := make(chan struct{})
				failIteration := make(chan struct{})
				runDone := make(chan error, 1)
				failure := errors.New("iteration failed")
				go func() {
					runDone <- execute(&GenericExecutor{
						Execute: func(ctx context.Context, run *Run) error {
							if run.Iteration == 1 {
								return nil
							}
							if timeout > 0 {
								<-ctx.Done()
								return ctx.Err()
							}
							<-failIteration
							return failure
						},
					}, RunConfiguration{
						Iterations: 2,
						Timeout:    timeout,
						OnCompletion: func(context.Context, *Run) {
							close(callbackStarted)
							<-releaseCallback
						},
					})
				}()
				<-callbackStarted
				close(failIteration)
				if timeout > 0 {
					time.Sleep(timeout)
				}
				synctest.Wait()
				var runErr error
				returned := false
				select {
				case runErr = <-runDone:
					returned = true
				default:
				}
				close(releaseCallback)
				if !returned {
					runErr = <-runDone
				}
				require.False(t, returned, "Run returned before an in-flight callback finished")
				if timeout > 0 {
					require.ErrorIs(t, runErr, context.DeadlineExceeded)
				} else {
					require.ErrorIs(t, runErr, failure)
				}
			})
		})
	}
}

func TestRunFailIterations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := newIterationTracker()
		concurrency := 3
		err := execute(&GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				tracker.track(run.Iteration)
				if run.Iteration == 2 {
					return errors.New("deliberate fail from test")
				}
				return nil
			}},
			RunConfiguration{MaxConcurrent: concurrency, Iterations: 50},
		)
		require.ErrorContains(t, err, "run finished with error")
		tracker.assertSeen(t, 2)
	})
}

func TestRunHappyPathDuration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := newIterationTracker()
		err := execute(&GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				tracker.track(run.Iteration)
				time.Sleep(time.Millisecond * 20)
				return nil
			}},
			RunConfiguration{Duration: 100 * time.Millisecond},
		)
		require.NoError(t, err)
		tracker.assertSeen(t, DefaultMaxConcurrentIterations*2)
	})
}

func TestRunFailDuration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := newIterationTracker()
		err := execute(&GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				tracker.track(run.Iteration)
				if run.Iteration == 2 {
					return errors.New("deliberate fail from test")
				}
				return nil
			}},
			RunConfiguration{Duration: 200 * time.Millisecond},
		)
		require.ErrorContains(t, err, "run finished with error")
		tracker.assertSeen(t, 2)
	})
}

func TestRunDurationWithTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := newIterationTracker()
		err := execute(&GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				tracker.track(run.Iteration)
				<-ctx.Done()
				return nil
			}},
			RunConfiguration{
				Duration: 100 * time.Millisecond,
				Timeout:  10 * time.Millisecond,
			},
		)
		require.Error(t, err)
		require.ErrorContains(t, err, "timed out")
		tracker.assertSeen(t, 5)
	})
}

func TestRunIterationsWithTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := newIterationTracker()
		err := execute(&GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				tracker.track(run.Iteration)
				<-ctx.Done()
				return nil
			}},
			RunConfiguration{
				Iterations: 5,
				Timeout:    10 * time.Millisecond,
			},
		)
		require.Error(t, err)
		require.ErrorContains(t, err, "timed out")
		tracker.assertSeen(t, 2)
	})
}

func TestRunDurationWithoutTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := newIterationTracker()
		startTime := time.Now()
		err := execute(&GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				tracker.track(run.Iteration)
				time.Sleep(time.Millisecond * 20)
				return nil
			}},
			RunConfiguration{Duration: 1 * time.Millisecond},
		)
		require.Equal(t, time.Millisecond*20, time.Since(startTime))
		require.NoError(t, err)
		tracker.assertSeen(t, DefaultMaxConcurrentIterations)
	})
}

func TestRunIterationsWithoutTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := newIterationTracker()
		startTime := time.Now()
		err := execute(&GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				tracker.track(run.Iteration)
				time.Sleep(time.Millisecond * 20)
				return nil
			}},
			RunConfiguration{Iterations: 5},
		)
		require.Equal(t, time.Millisecond*20, time.Since(startTime))
		require.NoError(t, err)
		tracker.assertSeen(t, 5)
	})
}

func TestRunIterationsWithRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		startTime := time.Now()
		tracker := newIterationTracker()
		err := execute(&GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				tracker.track(run.Iteration)
				return nil
			}},
			RunConfiguration{
				Iterations:             4,
				MaxConcurrent:          1,
				MaxIterationsPerSecond: 4.0,
			},
		)
		require.NoError(t, err)
		require.Equal(t, time.Second, time.Since(startTime))
		tracker.assertSeen(t, 4)
	})
}

func TestRunFailureHandling(t *testing.T) {
	t.Run("RateLimitedFailureStopsScheduling", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			failure := errors.New("operator check failed")
			failureTimes := make(chan time.Time, 3)
			var started atomic.Int64

			err := execute(&GenericExecutor{
				StopNewIterations: make(chan struct{}),
				Execute: func(context.Context, *Run) error {
					started.Add(1)
					return failure
				},
			}, RunConfiguration{
				MaxConcurrent:                 3,
				MaxIterationsPerSecond:        1.0 / 60,
				DoNotRegisterSearchAttributes: true,
				OnIterationFailure: func(context.Context, *Run, error) {
					failureTimes <- time.Now()
				},
			})

			require.ErrorIs(t, err, failure)
			require.Equal(t, time.Duration(0), time.Since(<-failureTimes), "must report failure without waiting for another rate tick")
			require.Equal(t, int64(1), started.Load(), "must not launch more tests after terminal failure")
		})
	})

	t.Run("PreservesFailureWhenCallbackCancels", func(t *testing.T) {
		for _, continueOnFailure := range []bool{false, true} {
			name := "stop-on-failure"
			if continueOnFailure {
				name = "continue-on-failure"
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					failure := errors.New("cleanup RPC failed")

					err := executeContext(ctx, &GenericExecutor{
						Execute: func(context.Context, *Run) error {
							return failure
						},
					}, RunConfiguration{
						Iterations:                    1,
						MaxConcurrent:                 1,
						ContinueOnIterationFailure:    continueOnFailure,
						DoNotRegisterSearchAttributes: true,
						OnIterationFailure: func(context.Context, *Run, error) {
							cancel()
						},
					})

					require.ErrorIs(t, err, context.Canceled)
					require.ErrorIs(t, err, failure, "cancellation must not replace the iteration error")
				})
			})
		}
	})

	t.Run("PreservesHandledFailureOnCancellation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			failure := errors.New("operator check failed")
			failed := make(chan struct{})
			done := make(chan error, 1)

			go func() {
				done <- executeContext(ctx, &GenericExecutor{
					StopNewIterations: make(chan struct{}),
					Execute: func(context.Context, *Run) error {
						return failure
					},
				}, RunConfiguration{
					MaxConcurrent:                 1,
					MaxIterationsPerSecond:        1.0 / 60,
					ContinueOnIterationFailure:    true,
					DoNotRegisterSearchAttributes: true,
					OnIterationFailure: func(context.Context, *Run, error) {
						close(failed)
					},
				})
			}()
			<-failed
			// Let the scheduler consume the failure and wait for its next rate tick.
			synctest.Wait()
			cancel()
			err := <-done

			require.ErrorIs(t, err, context.Canceled)
			require.ErrorIs(t, err, failure, "consuming a tolerated failure must not hide it on cancellation")
		})
	})
}

func TestExecutorRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		totalTracker := newIterationTracker()
		successTracker := newIterationTracker()

		err := execute(&GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				totalTracker.track(run.Iteration)
				if len(totalTracker.seen) < 3 {
					return errors.New("transient failure")
				}
				successTracker.track(run.Iteration)
				return nil
			}},
			RunConfiguration{
				Iterations:           1,
				MaxIterationAttempts: 5,
			},
		)

		require.NoError(t, err)
		require.Equal(t, []int{1, 1, 1}, totalTracker.seen, "expected 3 attempts before success")
		require.Equal(t, []int{1}, successTracker.seen, "expected 1 success")
	})
}

func TestRunContinueOnIterationFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var completed, failed []int

		err := execute(&GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				if run.Iteration%2 == 0 {
					return errors.New("deliberate fail from test")
				}
				return nil
			}},
			RunConfiguration{
				Iterations:                 6,
				MaxConcurrent:              1,
				ContinueOnIterationFailure: true,
				OnCompletion: func(ctx context.Context, run *Run) {
					mu.Lock()
					defer mu.Unlock()
					completed = append(completed, run.Iteration)
				},
				OnIterationFailure: func(ctx context.Context, run *Run, err error) {
					mu.Lock()
					defer mu.Unlock()
					failed = append(failed, run.Iteration)
				},
			},
		)

		// Every iteration runs (tolerated failures don't abort), but the verdict is
		// unchanged: the run still fails because iterations failed.
		require.Error(t, err)
		require.Contains(t, err.Error(), "3 of 6 iterations failed")
		mu.Lock()
		defer mu.Unlock()
		require.ElementsMatch(t, []int{1, 3, 5}, completed)
		require.ElementsMatch(t, []int{2, 4, 6}, failed)
	})
}

func TestRunReportsNonCancellationFailureAfterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		failureReported := make(chan struct{}, 1)
		err := executeContext(ctx, &GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				cancel()
				return errors.New("deliberate fail from test")
			},
		}, RunConfiguration{
			Iterations:                 1,
			ContinueOnIterationFailure: true,
			OnIterationFailure: func(ctx context.Context, run *Run, err error) {
				failureReported <- struct{}{}
			},
		})
		require.Error(t, err)

		synctest.Wait()

		reported := false
		select {
		case <-failureReported:
			reported = true
		default:
		}
		require.True(t, reported, "non-cancellation error should be reported as a failure")
	})
}

// TestRunStoppedIterationsAreNotCountedAsFailures pins that iterations abandoned
// by a caller stopping the run are left out of the tallies, so a clean stop is
// not reported as a burst of failures.
func TestRunStoppedIterationsAreNotCountedAsFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var failed, completed []int

		const concurrent = 5
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var inFlight int
		err := executeContext(ctx, &GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				mu.Lock()
				inFlight++
				full := inFlight == concurrent
				mu.Unlock()

				// Stop the run once every slot is occupied, so every in-flight
				// iteration ends on the stop rather than on its own outcome.
				if full {
					cancel()
				}
				<-ctx.Done()
				return ctx.Err()
			},
		}, RunConfiguration{
			Iterations:                 100,
			MaxConcurrent:              concurrent,
			ContinueOnIterationFailure: true,
			OnCompletion: func(ctx context.Context, run *Run) {
				mu.Lock()
				defer mu.Unlock()
				completed = append(completed, run.Iteration)
			},
			OnIterationFailure: func(ctx context.Context, run *Run, err error) {
				mu.Lock()
				defer mu.Unlock()
				failed = append(failed, run.Iteration)
			},
		})

		// Stopping a run is still an error for the caller to interpret; what must
		// not happen is the stop being reported as failed iterations.
		require.Error(t, err)
		require.NotContains(t, err.Error(), "iterations failed",
			"a stopped run must not report the end-of-run failure verdict")

		mu.Lock()
		defer mu.Unlock()
		require.Empty(t, failed, "iterations abandoned by the stop must not be counted as failures")
		require.Empty(t, completed, "nor as successes — they did not finish")
	})
}

func TestExecutorRetriesLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		totalTracker := newIterationTracker()

		err := execute(&GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				totalTracker.track(run.Iteration)
				return errors.New("persistent failure")
			}},
			RunConfiguration{
				Iterations:           1,
				MaxIterationAttempts: 5,
			},
		)

		require.Error(t, err)
		require.Contains(t, err.Error(), "persistent failure")
		require.Equal(t, []int{1, 1, 1, 1, 1}, totalTracker.seen, "expected 5 attempts")
	})
}

func TestRunTerminalFailureReporting(t *testing.T) {
	for _, tc := range []struct {
		name               string
		tolerate, callback bool
		wantLogs           int
	}{
		{name: "propagated"},
		{name: "tolerated without callback", tolerate: true, wantLogs: 1},
		{name: "tolerated with callback", tolerate: true, callback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			cause := errors.New("terminal failure cause")
			config := RunConfiguration{Iterations: 1, MaxConcurrent: 1, MaxIterationAttempts: 1, ContinueOnIterationFailure: tc.tolerate}
			var callbackErr error
			if tc.callback {
				config.OnIterationFailure = func(_ context.Context, _ *Run, err error) { callbackErr = err }
			}
			executor := GenericExecutor{Execute: func(context.Context, *Run) error { return cause }}
			err := executor.Run(t.Context(), ScenarioInfo{Configuration: config, MetricsHandler: client.MetricsNopHandler, Logger: zap.New(core).Sugar()})
			require.Error(t, err)
			if !tc.tolerate {
				require.ErrorIs(t, err, cause)
			}
			if tc.callback {
				require.ErrorIs(t, callbackErr, cause)
			}
			require.Equal(t, tc.wantLogs, logs.FilterMessageSnippet(cause.Error()).Len())
		})
	}
}
