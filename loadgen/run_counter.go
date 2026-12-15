package loadgen

import (
	"context"
	"errors"
	"slices"
	"sync"
	"unicode/utf8"
)

const (
	// statisticsMaxFailures bounds the failures kept for reporting; the failed count is not capped.
	statisticsMaxFailures = 100
	// statisticsMaxErrorBytes bounds each kept error message, so memory stays bounded however
	// long the errors are.
	statisticsMaxErrorBytes = 1024
)

// IterationCounts counts each logical iteration once, regardless of retries.
type IterationCounts struct {
	Started   int64 `json:"started"`
	Succeeded int64 `json:"succeeded"`
	Failed    int64 `json:"failed"`
	// Recovered counts succeeded iterations that needed more than one attempt due to ordinary errors.
	Recovered int64 `json:"recovered,omitempty"`
	// NamespaceNotActiveRetries counts retries scheduled, so one iteration can contribute more than once.
	NamespaceNotActiveRetries int64 `json:"namespaceNotActiveRetries,omitempty"`
}

// IterationFailure describes a terminal iteration failure after retries.
type IterationFailure struct {
	Iteration int    `json:"iteration"`
	Attempt   int    `json:"attempt"`
	Error     string `json:"error"`
}

// IterationRecovery describes an iteration that succeeded after failed attempts.
type IterationRecovery struct {
	Iteration int `json:"iteration"`
	// Attempt is the attempt that succeeded.
	Attempt int `json:"attempt"`
	// WorkflowIDs are the workflow IDs of the failed attempts.
	WorkflowIDs []string `json:"workflowIds"`
	// Error is the error of the last failed attempt.
	Error string `json:"error"`
}

// RunCounter counts generic executor outcomes independently of scenario callbacks.
// The zero value is ready to use. Counts stay unavailable (Iterations is nil) until
// a generic executor runs, distinguishing unavailable counts from zero iterations.
type RunCounter struct {
	mu       sync.Mutex
	state    RunCounts
	observer IterationObserver
}

// IterationObserver receives logical iteration events. It must support concurrent calls
// because the executor can start and finish different iterations in parallel.
type IterationObserver interface {
	IterationStarted()
	// IterationFinished receives nil on success and the terminal error on failure.
	// The executor can abandon an iteration during shutdown without reporting a finish.
	IterationFinished(error)
}

func NewRunCounter(observer IterationObserver) *RunCounter {
	return &RunCounter{observer: observer}
}

// RunCounts is a point-in-time copy of what a run counted: iterations, failures and timeout.
type RunCounts struct {
	Iterations *IterationCounts
	Failures   []IterationFailure
	// FailureSummaries keeps the first failure in each class, even after Failures reaches its limit.
	FailureSummaries []FailureSummary
	// Recoveries lists iterations that succeeded after failed attempts (bounded like Failures).
	Recoveries []IterationRecovery
	TimedOut   bool
}

func (s *RunCounter) Snapshot() RunCounts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.clone()
}

// clone copies the snapshot so callers can't alias the collector's counts or failures.
func (s RunCounts) clone() RunCounts {
	s.Failures = append([]IterationFailure{}, s.Failures...)
	s.FailureSummaries = slices.Clone(s.FailureSummaries)
	if s.Recoveries != nil {
		recoveries := make([]IterationRecovery, len(s.Recoveries))
		for i, r := range s.Recoveries {
			r.WorkflowIDs = append([]string{}, r.WorkflowIDs...)
			recoveries[i] = r
		}
		s.Recoveries = recoveries
	}
	if s.Iterations != nil {
		counts := *s.Iterations
		s.Iterations = &counts
	}
	return s
}

// runStarted records that a generic executor counts this run's iterations; until then counts are unavailable.
func (s *RunCounter) runStarted() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Iterations == nil {
		s.state.Iterations = &IterationCounts{}
	}
}

func (s *RunCounter) iterationStarted() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.state.Iterations.Started++
	s.mu.Unlock()
	if s.observer != nil {
		s.observer.IterationStarted()
	}
}

func (s *RunCounter) namespaceNotActiveRetried() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Iterations.NamespaceNotActiveRetries++
}

func (s *RunCounter) iterationFinished(iteration, attempt int, err error, stopping bool) {
	if s == nil || stopping {
		return
	}
	s.recordIterationFinished(iteration, attempt, err)
	if s.observer != nil {
		s.observer.IterationFinished(err)
	}
}

func (s *RunCounter) recordIterationFinished(iteration, attempt int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		s.state.Iterations.Succeeded++
	} else {
		s.state.Iterations.Failed++
		if len(s.state.Failures) < statisticsMaxFailures {
			s.state.Failures = append(s.state.Failures, IterationFailure{Iteration: iteration, Attempt: attempt, Error: truncate(err.Error())})
		}
		record := SummarizeFailure(PhaseRun, "execute-iteration", err)
		if !slices.ContainsFunc(s.state.FailureSummaries, func(previous FailureSummary) bool { return previous.Class == record.Class }) {
			s.state.FailureSummaries = append(s.state.FailureSummaries, record)
		}
	}
}

// iterationRecovered records a succeeded iteration that needed retries. It is called in
// addition to iterationFinished.
func (s *RunCounter) iterationRecovered(iteration, attempt int, workflowIDs []string, lastErr error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Iterations.Recovered++
	if len(s.state.Recoveries) < statisticsMaxFailures {
		var msg string
		if lastErr != nil {
			msg = truncate(lastErr.Error())
		}
		s.state.Recoveries = append(s.state.Recoveries, IterationRecovery{
			Iteration: iteration, Attempt: attempt, WorkflowIDs: append([]string{}, workflowIDs...), Error: msg,
		})
	}
}

func (s *RunCounter) runFinished(err error) {
	if s == nil || !errors.Is(err, context.DeadlineExceeded) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.TimedOut = true
}

func truncate(message string) string {
	if len(message) <= statisticsMaxErrorBytes {
		return message
	}
	cut := statisticsMaxErrorBytes
	for cut > 0 && !utf8.RuneStart(message[cut]) {
		cut--
	}
	return message[:cut] + "… (truncated)"
}
