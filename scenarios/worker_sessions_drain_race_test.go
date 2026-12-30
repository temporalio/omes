package scenarios

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// testWorkerSessionsDrainRace signals the workflows across the kill; the scenario fails unless every session activity
// ran once on the spare worker, the activity count matches the queued ones plus the signals received, and a task a
// race signal made was pushed to the killed worker and moved to the spare one. No workflow queues an activity, so every
// task pushed to the killed worker comes from a signal.
func testWorkerSessionsDrainRace(t *testing.T, env workerSessionsTestEnv) {
	options := map[string]string{
		workerSessionsDrainWorkflowsFlag:      "5",
		workerSessionsDrainQueuedFlag:         "0",
		workerSessionsDrainRaceSignalersFlag:  "2",
		workerSessionsDrainRaceSignalRateFlag: "20",
		workerSessionsDrainRaceSignalLeadFlag: "1s",
		workerSessionsDrainRaceSignalForFlag:  "500ms",
	}
	maps.Copy(options, env.killOptions())
	_, _, result := runWorkerSessionsTest(t, env, "worker_sessions_drain", &workerSessionsDrainExecutor{}, options)
	logs := result.ObservedLogs.FilterMessageSnippet("Drain race:").All()
	require.Len(t, logs, 1)
	require.Contains(t, logs[0].Message, "stuck workflows 0 []; problems 0")
}

// drainRaceHistory builds a synthetic history for checkDrainRace and drainedActivityFromHistory: event times are
// offsets from base.
type drainRaceHistory struct {
	base   time.Time
	events []*historypb.HistoryEvent
}

func newDrainRaceHistory(base time.Time) *drainRaceHistory {
	h := &drainRaceHistory{base: base}
	h.add(0, &historypb.HistoryEvent{Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
		WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{}}})
	return h
}

func (h *drainRaceHistory) add(at time.Duration, event *historypb.HistoryEvent) int64 {
	event.EventId = int64(len(h.events) + 1)
	event.EventTime = timestamppb.New(h.base.Add(at))
	h.events = append(h.events, event)
	return event.EventId
}

func (h *drainRaceHistory) workflowTask(at time.Duration, kind enumspb.TaskQueueKind, identity string) *drainRaceHistory {
	started := h.scheduleWorkflowTask(at, kind).startWorkflowTask(at, identity)
	return h.completeWorkflowTask(at, started, identity)
}

func (h *drainRaceHistory) completeWorkflowTask(at time.Duration, started int64, identity string) *drainRaceHistory {
	h.add(at, &historypb.HistoryEvent{Attributes: &historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes{
		WorkflowTaskCompletedEventAttributes: &historypb.WorkflowTaskCompletedEventAttributes{StartedEventId: started, Identity: identity}}})
	return h
}

func (h *drainRaceHistory) scheduleWorkflowTask(at time.Duration, kind enumspb.TaskQueueKind) *drainRaceHistory {
	h.add(at, &historypb.HistoryEvent{Attributes: &historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes{
		WorkflowTaskScheduledEventAttributes: &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Kind: kind}}}})
	return h
}

func (h *drainRaceHistory) startWorkflowTask(at time.Duration, identity string) int64 {
	return h.add(at, &historypb.HistoryEvent{Attributes: &historypb.HistoryEvent_WorkflowTaskStartedEventAttributes{
		WorkflowTaskStartedEventAttributes: &historypb.WorkflowTaskStartedEventAttributes{Identity: identity}}})
}

func (h *drainRaceHistory) timeOutWorkflowTask(at time.Duration, started int64) *drainRaceHistory {
	h.add(at, &historypb.HistoryEvent{Attributes: &historypb.HistoryEvent_WorkflowTaskTimedOutEventAttributes{
		WorkflowTaskTimedOutEventAttributes: &historypb.WorkflowTaskTimedOutEventAttributes{StartedEventId: started}}})
	return h
}

func (h *drainRaceHistory) scheduleActivity(at time.Duration) int64 {
	return h.add(at, &historypb.HistoryEvent{Attributes: &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{
		ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{SessionOptions: newWorkflowSession()}}})
}

func (h *drainRaceHistory) startActivity(at time.Duration, scheduled int64, identity string) *drainRaceHistory {
	return h.startActivityAttempt(at, scheduled, identity, 1)
}

func (h *drainRaceHistory) startActivityAttempt(at time.Duration, scheduled int64, identity string, attempt int32) *drainRaceHistory {
	h.add(at, &historypb.HistoryEvent{Attributes: &historypb.HistoryEvent_ActivityTaskStartedEventAttributes{
		ActivityTaskStartedEventAttributes: &historypb.ActivityTaskStartedEventAttributes{ScheduledEventId: scheduled, Identity: identity, Attempt: attempt}}})
	return h
}

func (h *drainRaceHistory) completeActivity(at time.Duration, scheduled int64) *drainRaceHistory {
	h.add(at, &historypb.HistoryEvent{Attributes: &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{
		ActivityTaskCompletedEventAttributes: &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: scheduled}}})
	return h
}

func (h *drainRaceHistory) signal(at time.Duration) *drainRaceHistory {
	h.add(at, &historypb.HistoryEvent{Attributes: &historypb.HistoryEvent_WorkflowExecutionSignaledEventAttributes{
		WorkflowExecutionSignaledEventAttributes: &historypb.WorkflowExecutionSignaledEventAttributes{SignalName: doActionsSignal}}})
	return h
}

func TestCheckDrainRace(t *testing.T) {
	names := workerSessionsDrainNames{Killed: []string{"killed"}, Spare: []string{"spare"}, Workflows: []string{"queued", "signalled"}}
	base := time.Unix(1000, 0).UTC()
	exited := base.Add(10 * time.Second)
	bound := func() *drainRaceHistory {
		return newDrainRaceHistory(base).workflowTask(time.Second, enumspb.TASK_QUEUE_KIND_NORMAL, names.Killed[0])
	}
	// queuedAndMoved: the killed worker queued the activity, the drain unbound the workflow at 9.5s, the spare one ran it.
	queuedAndMoved := func() *drainRaceHistory {
		h := bound()
		scheduled := h.scheduleActivity(2 * time.Second)
		return h.workflowTask(9500*time.Millisecond, enumspb.TASK_QUEUE_KIND_NORMAL, names.Spare[0]).
			startActivity(12*time.Second, scheduled, names.Spare[0]).completeActivity(13*time.Second, scheduled)
	}

	t.Run("moved", func(t *testing.T) {
		// The signal's workflow task went to the killed worker's queue and moved to the spare one, which ran its activity.
		signalled := bound().signal(9*time.Second).workflowTask(10*time.Second, enumspb.TASK_QUEUE_KIND_STICKY, names.Spare[0])
		scheduled := signalled.scheduleActivity(10 * time.Second)
		signalled.startActivity(11*time.Second, scheduled, names.Spare[0]).completeActivity(12*time.Second, scheduled)

		check := checkDrainRace(names, 1, [][]*historypb.HistoryEvent{queuedAndMoved().events, signalled.events}, exited)
		require.Empty(t, check.problems)
		require.Equal(t, 2, check.activities)
		require.Equal(t, 1, check.signals)
		require.Len(t, check.adds, 2)
		require.Equal(t, base.Add(9500*time.Millisecond), check.drainStart, "the unbind came before the exit")
		require.Equal(t, base.Add(9500*time.Millisecond), check.adds[0].moved, "an activity moves at its workflow's unbind")
	})

	activityTwice := bound()
	scheduled := activityTwice.scheduleActivity(2 * time.Second)
	activityTwice.startActivity(11*time.Second, scheduled, names.Spare[0]).startActivity(12*time.Second, scheduled, names.Spare[0]).
		completeActivity(13*time.Second, scheduled)
	activityOnKilled := bound()
	scheduled = activityOnKilled.scheduleActivity(2 * time.Second)
	activityOnKilled.startActivity(3*time.Second, scheduled, names.Killed[0]).completeActivity(4*time.Second, scheduled)
	secondAttempt := bound()
	scheduled = secondAttempt.scheduleActivity(2 * time.Second)
	secondAttempt.startActivityAttempt(11*time.Second, scheduled, names.Spare[0], 2).completeActivity(12*time.Second, scheduled)
	for name, tc := range map[string]struct {
		histories []*drainRaceHistory
		want      []string
	}{
		"nothing ran": {
			histories: []*drainRaceHistory{bound(), bound()},
			want:      []string{"queued: 0 session activities, want 1", "no session activity ran", "no task pushed"},
		},
		"activity started twice": {
			histories: []*drainRaceHistory{activityTwice, bound()},
			want:      []string{"started 2 times"},
		},
		"activity on the killed worker": {
			histories: []*drainRaceHistory{activityOnKilled, bound()},
			want:      []string{"started by killed"},
		},
		"second attempt": {
			histories: []*drainRaceHistory{secondAttempt, bound()},
			want:      []string{"attempt 2"},
		},
		"killed worker starts a workflow task after the drain began": {
			histories: []*drainRaceHistory{queuedAndMoved().workflowTask(14*time.Second, enumspb.TASK_QUEUE_KIND_STICKY, names.Killed[0]), bound()},
			want:      []string{"the killed worker started a workflow task"},
		},
		"no task a signal made moved": {
			histories: []*drainRaceHistory{queuedAndMoved(), bound()},
			want:      []string{"no task a race signal made"},
		},
		"signal without an activity": {
			histories: []*drainRaceHistory{queuedAndMoved(), bound().signal(9 * time.Second)},
			want:      []string{"signalled: 0 session activities, want 1 (1 race signals)"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			histories := make([][]*historypb.HistoryEvent, len(tc.histories))
			for i, h := range tc.histories {
				histories[i] = h.events
			}
			check := checkDrainRace(names, 1, histories, exited)
			for _, want := range tc.want {
				require.True(t, slices.ContainsFunc(check.problems, func(problem string) bool { return strings.Contains(problem, want) }),
					"want a problem with %q, have %v", want, check.problems)
			}
		})
	}
}
