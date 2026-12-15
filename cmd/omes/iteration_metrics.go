package main

import (
	"sync"
	"time"

	"go.temporal.io/sdk/client"

	"github.com/temporalio/omes/loadgen"
)

type iterationMetrics struct {
	handler client.MetricsHandler
	now     func() time.Time

	mu            sync.Mutex
	lastCompleted client.MetricsGauge
}

func newIterationMetrics(handler client.MetricsHandler, scenario string) *iterationMetrics {
	return &iterationMetrics{
		handler: handler.WithTags(map[string]string{"scenario": scenario}),
		now:     time.Now,
	}
}

// IterationStarted registers the completion gauge on the first iteration, so a run that starts iterations but
// never finishes one reads as zero. An executor that does not report iterations never gets the series, so it is
// not mistaken for a stalled run.
func (m *iterationMetrics) IterationStarted() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gauge()
}

// gauge returns the completion gauge, creating it on first use. The caller holds mu.
func (m *iterationMetrics) gauge() client.MetricsGauge {
	if m.lastCompleted == nil {
		m.lastCompleted = m.handler.Gauge("omes_iteration_last_completed_timestamp_seconds")
	}
	return m.lastCompleted
}

func (m *iterationMetrics) IterationFinished(err error) {
	// Serialize sampling and publishing so an older completion can't overwrite a newer timestamp.
	m.mu.Lock()
	m.gauge().Update(float64(m.now().Unix()))
	m.mu.Unlock()

	if err != nil {
		class := loadgen.SummarizeFailure(loadgen.PhaseRun, "iteration", err).Class
		m.handler.WithTags(map[string]string{"class": class}).Counter("omes_iteration_failures_total").Inc(1)
	}
}
