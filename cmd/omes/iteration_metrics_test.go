package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/temporalio/omes/metrics"
)

func TestIterationMetrics(t *testing.T) {
	const gaugeHelp = "# HELP omes_iteration_last_completed_timestamp_seconds \n"
	const failuresHelp = "# HELP omes_iteration_failures_total \n"
	m := &metrics.Metrics{Registry: prometheus.NewRegistry(), Cache: map[string]any{}}
	observer := newIterationMetrics(m.NewHandler(), "example")
	now := time.Unix(100, 0)
	observer.now = func() time.Time { return now }
	endpoint := promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{})
	checkMetrics := func(want string) {
		t.Helper()
		response := httptest.NewRecorder()
		endpoint.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		require.Equal(t, http.StatusOK, response.Code)
		require.Equal(t, want, response.Body.String())
	}

	checkMetrics("")

	observer.IterationStarted()
	checkMetrics(gaugeHelp + `# TYPE omes_iteration_last_completed_timestamp_seconds gauge
omes_iteration_last_completed_timestamp_seconds{scenario="example"} 0
`)

	observer.IterationFinished(nil)
	checkMetrics(gaugeHelp + `# TYPE omes_iteration_last_completed_timestamp_seconds gauge
omes_iteration_last_completed_timestamp_seconds{scenario="example"} 100
`)

	now = time.Unix(200, 0)
	observer.IterationFinished(fmt.Errorf("iteration 2: %w", status.Error(codes.Unavailable, "first error")))
	observer.IterationFinished(status.Error(codes.Unavailable, "second error"))
	observer.IterationFinished(context.DeadlineExceeded)
	checkMetrics(failuresHelp + `# TYPE omes_iteration_failures_total counter
omes_iteration_failures_total{class="timeout",scenario="example"} 1
omes_iteration_failures_total{class="unavailable",scenario="example"} 2
` + gaugeHelp + `# TYPE omes_iteration_last_completed_timestamp_seconds gauge
omes_iteration_last_completed_timestamp_seconds{scenario="example"} 200
`)
}
