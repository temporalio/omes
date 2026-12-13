package loadgen

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
)

func TestIterationCountsNamespaceNotActiveRetriesJSON(t *testing.T) {
	counts := IterationCounts{Started: 1, Succeeded: 1}
	encoded, err := json.Marshal(counts)
	require.NoError(t, err)
	require.JSONEq(t, `{"started":1,"succeeded":1,"failed":0}`, string(encoded))

	counts.NamespaceNotActiveRetries = 2
	encoded, err = json.Marshal(counts)
	require.NoError(t, err)
	require.JSONEq(t, `{"started":1,"succeeded":1,"failed":0,"namespaceNotActiveRetries":2}`, string(encoded))
}

func TestGenericExecutorRunCounter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		configuration := RunConfiguration{
			Iterations: 3, MaxConcurrent: 1, MaxIterationAttempts: 2,
			ContinueOnIterationFailure: true,
		}
		counter := &RunCounter{}
		require.Equal(t, RunCounts{Failures: []IterationFailure{}}, counter.Snapshot())
		configuration.Counter = counter
		attempts := make(map[int]int)

		err := execute(&GenericExecutor{Execute: func(_ context.Context, run *Run) error {
			attempts[run.Iteration]++
			if run.Iteration == 2 || attempts[run.Iteration] == 1 {
				return errors.New("iteration error")
			}
			return nil
		}}, configuration)
		require.Error(t, err)

		counts := counter.Snapshot()
		require.Equal(t, RunCounts{
			Iterations:       &IterationCounts{Started: 3, Succeeded: 2, Failed: 1, Recovered: 2},
			Failures:         []IterationFailure{{Iteration: 2, Attempt: 2, Error: "iteration 2 failed: iteration error"}},
			FailureSummaries: []FailureSummary{SummarizeFailure(PhaseRun, "execute-iteration", errors.New("iteration error"))},
			// Iterations 1 and 3 succeeded on their second attempt; iteration 2 never recovered.
			Recoveries: []IterationRecovery{
				{Iteration: 1, Attempt: 2, WorkflowIDs: []string{"w---1"}, Error: "iteration error"},
				{Iteration: 3, Attempt: 2, WorkflowIDs: []string{"w---3"}, Error: "iteration error"},
			},
		}, counts)
	})
}

func TestGenericExecutorRunCounterFailureLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		configuration := RunConfiguration{Iterations: 101, MaxConcurrent: 1, ContinueOnIterationFailure: true}
		counter := &RunCounter{}
		configuration.Counter = counter
		first := errors.New("first failure")
		last := serviceerror.NewNotFound("missing")

		err := execute(&GenericExecutor{Execute: func(_ context.Context, run *Run) error {
			switch run.Iteration {
			case 1:
				return first
			case 101:
				return last
			default:
				return errors.New("another failure of the same class")
			}
		}}, configuration)
		require.Error(t, err)

		counts := counter.Snapshot()
		require.Equal(t, &IterationCounts{Started: 101, Failed: 101}, counts.Iterations)
		require.Len(t, counts.Failures, 100)
		want := []FailureSummary{SummarizeFailure(PhaseRun, "execute-iteration", first), SummarizeFailure(PhaseRun, "execute-iteration", last)}
		require.Equal(t, want, counts.FailureSummaries)
		counts.FailureSummaries[0] = FailureSummary{}
		require.Equal(t, want, counter.Snapshot().FailureSummaries)
	})
}

func TestGenericExecutorRunCounterEffectiveDefaults(t *testing.T) {
	counter := &RunCounter{}
	require.Equal(t, RunCounts{Failures: []IterationFailure{}}, counter.Snapshot())

	require.NoError(t, execute(
		&GenericExecutor{Execute: func(context.Context, *Run) error { return nil }},
		RunConfiguration{Counter: counter},
	))

	counts := counter.Snapshot()
	require.Equal(t, RunCounts{
		Iterations: &IterationCounts{Started: DefaultIterations, Succeeded: DefaultIterations},
		Failures:   []IterationFailure{},
	}, counts)
}

func TestGenericExecutorRunCounterInitiallyUnavailable(t *testing.T) {
	counter := &RunCounter{}
	require.Nil(t, counter.Snapshot().Iterations)

	require.NoError(t, execute(
		&GenericExecutor{Execute: func(context.Context, *Run) error { return nil }},
		RunConfiguration{Counter: counter},
	))

	require.Equal(t, &IterationCounts{Started: DefaultIterations, Succeeded: DefaultIterations}, counter.Snapshot().Iterations)
}

func TestRunCounterObserver(t *testing.T) {
	observer := &observedIterations{t: t}
	withObserver := NewRunCounter(observer)
	observer.counter = withObserver
	withoutObserver := NewRunCounter(nil)
	var zeroValue RunCounter
	failure := errors.New("failed")
	for _, counter := range []*RunCounter{withObserver, withoutObserver, &zeroValue} {
		counter.runStarted()
		counter.iterationStarted()
		counter.iterationFinished(1, 1, nil, false)
		counter.iterationStarted()
		counter.iterationFinished(2, 1, failure, false)
		counter.iterationStarted()
		counter.iterationFinished(3, 1, context.Canceled, true)
		require.Equal(t, RunCounts{
			Iterations:       &IterationCounts{Started: 3, Succeeded: 1, Failed: 1},
			Failures:         []IterationFailure{{Iteration: 2, Attempt: 1, Error: "failed"}},
			FailureSummaries: []FailureSummary{SummarizeFailure(PhaseRun, "execute-iteration", failure)},
		}, counter.Snapshot())
	}
	require.Equal(t, []string{"started", "finished", "started", "finished", "started"}, observer.events)
	require.Equal(t, []error{nil, failure}, observer.results)
}

type observedIterations struct {
	t       *testing.T
	counter *RunCounter
	events  []string
	results []error
}

// unlocked records the lock contract: the counter calls its observer after releasing its own lock.
func (o *observedIterations) unlocked() {
	o.t.Helper()
	if o.counter == nil {
		return
	}
	require.True(o.t, o.counter.mu.TryLock(), "observer called while the counter holds its lock")
	o.counter.mu.Unlock()
}

func (o *observedIterations) IterationStarted() {
	o.unlocked()
	o.events = append(o.events, "started")
}

func (o *observedIterations) IterationFinished(err error) {
	o.unlocked()
	o.events = append(o.events, "finished")
	o.results = append(o.results, err)
}

func TestRunCounterTruncatesErrors(t *testing.T) {
	counter := &RunCounter{}
	counter.runStarted()

	long := strings.Repeat("é", statisticsMaxErrorBytes)
	counter.iterationFinished(1, 1, errors.New(long), false)

	message := counter.Snapshot().Failures[0].Error
	require.LessOrEqual(t, len(message), statisticsMaxErrorBytes+len("… (truncated)"))
	require.True(t, strings.HasSuffix(message, "… (truncated)"))
	require.True(t, utf8.ValidString(message))
}
