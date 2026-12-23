package clioptions

import (
	"github.com/spf13/pflag"
	"time"
)

// WorkerOptions for setting up worker parameters
type WorkerOptions struct {
	BuildID                        string
	DeploymentName                 string
	DeploymentBuildID              string
	DefaultVersioningBehavior      string
	MaxConcurrentActivityPollers   int
	MaxConcurrentWorkflowPollers   int
	MaxConcurrentNexusPollers      int
	ActivityPollerAutoscaleMax     int // overrides MaxConcurrentActivityPollers
	ActivityPollerAutoscaleMin     int
	ActivityPollerAutoscaleInitial int
	WorkflowPollerAutoscaleMax     int // overrides MaxConcurrentWorkflowPollers
	WorkflowPollerAutoscaleMin     int
	WorkflowPollerAutoscaleInitial int
	MaxConcurrentActivities        int
	MaxConcurrentWorkflowTasks     int
	WorkerActivitiesPerSecond      float64
	MaxHeartbeatThrottleInterval   time.Duration
	ErrOnUnimplemented             bool
	SessionStableIdentity          string
	MultiSession                   bool
	Identity                       string
	ControlQueue                   bool
	HeartbeatInterval              time.Duration
	ActivitiesOnly                 bool

	fs         *pflag.FlagSet
	usedPrefix string
}

// FlagSet adds the relevant flags to populate the options struct and returns a pflag.FlagSet.
func (m *WorkerOptions) FlagSet() *pflag.FlagSet {
	return m.FlagSetWithPrefix("worker-")
}

// FlagSetWithPrefix adds worker flags using the provided prefix. The stock
// OMES CLI keeps the historic "worker-" prefix, while the Go harness mirrors
// the Python harness worker flags without that prefix.
func (m *WorkerOptions) FlagSetWithPrefix(prefix string) *pflag.FlagSet {
	if m.fs != nil {
		if prefix != m.usedPrefix {
			panic("prefix mismatch")
		}
		return m.fs
	}
	m.usedPrefix = prefix
	m.fs = pflag.NewFlagSet("worker_options", pflag.ExitOnError)
	m.fs.StringVar(&m.BuildID, "build-id", "", "DEPRECATED: Build ID for legacy Build-ID-based worker versioning. Temporal Server will soon stop supporting the Rules-Based Versioning APIs that back this flag - use --deployment-name and --deployment-build-id instead. Mutually exclusive with --deployment-name")
	m.fs.StringVar(&m.DeploymentName, "deployment-name", "", "Worker Deployment name. When set, enables Worker Deployment Versioning and must be combined with --deployment-build-id")
	m.fs.StringVar(&m.DeploymentBuildID, "deployment-build-id", "", "Build ID within the Worker Deployment. Required when --deployment-name is set")
	m.fs.StringVar(&m.DefaultVersioningBehavior, "default-versioning-behavior", "", "Default versioning behavior for workflows that don't set one at registration. One of: pinned, auto-upgrade. Defaults to auto-upgrade when --deployment-name is set")
	m.fs.IntVar(&m.MaxConcurrentActivityPollers, prefix+"max-concurrent-activity-pollers", 0, "Max concurrent activity pollers")
	m.fs.IntVar(&m.MaxConcurrentWorkflowPollers, prefix+"max-concurrent-workflow-pollers", 0, "Max concurrent workflow pollers")
	m.fs.IntVar(&m.MaxConcurrentNexusPollers, prefix+"max-concurrent-nexus-pollers", 0, "Max concurrent Nexus pollers (Go worker only; must be positive; unset uses the SDK default)")
	m.fs.IntVar(&m.MaxConcurrentActivities, prefix+"max-concurrent-activities", 0, "Max concurrent activities")
	m.fs.IntVar(&m.MaxConcurrentWorkflowTasks, prefix+"max-concurrent-workflow-tasks", 0, "Max concurrent workflow tasks")
	m.fs.IntVar(&m.ActivityPollerAutoscaleMax, prefix+"activity-poller-autoscale-max", 0, "Max for activity poller autoscaling (overrides max-concurrent-activity-pollers")
	m.fs.IntVar(&m.WorkflowPollerAutoscaleMax, prefix+"workflow-poller-autoscale-max", 0, "Max for workflow poller autoscaling (overrides max-concurrent-workflow-pollers")
	m.fs.IntVar(&m.ActivityPollerAutoscaleMin, prefix+"activity-poller-autoscale-min", 0, "Min for activity poller autoscaling (Go worker only)")
	m.fs.IntVar(&m.ActivityPollerAutoscaleInitial, prefix+"activity-poller-autoscale-initial", 0, "Initial count for activity poller autoscaling (Go worker only)")
	m.fs.IntVar(&m.WorkflowPollerAutoscaleMin, prefix+"workflow-poller-autoscale-min", 0, "Min for workflow poller autoscaling (Go worker only)")
	m.fs.IntVar(&m.WorkflowPollerAutoscaleInitial, prefix+"workflow-poller-autoscale-initial", 0, "Initial count for workflow poller autoscaling (Go worker only)")
	m.fs.Float64Var(&m.WorkerActivitiesPerSecond, prefix+"activities-per-second", 0, "Per-worker activity rate limit")
	m.fs.DurationVar(&m.MaxHeartbeatThrottleInterval, prefix+"max-heartbeat-throttle-interval", 0, "Maximum heartbeat RPC batching interval (Go only; 0 uses the SDK default)")
	m.fs.BoolVar(&m.ErrOnUnimplemented, prefix+"err-on-unimplemented", false, "Fail on unimplemented actions (e.g. concurrent client actions and standalone Nexus/activity operations) instead of skipping them")
	m.fs.StringVar(&m.SessionStableIdentity, prefix+"session-stable-identity", "", "Run as a single-session worker with this stable identity (Python worker only)")
	m.fs.BoolVar(&m.MultiSession, prefix+"multi-session", false, "Run as a multi-session worker (Python worker only)")
	m.fs.StringVar(&m.Identity, prefix+"identity", "", "Worker identity (Python worker only; unset uses the SDK default)")
	m.fs.BoolVar(&m.ControlQueue, prefix+"control-queue", false, "Also run a worker on task queue <task-queue>-ctl-<identity> whose only activity, die, sends SIGTERM to the worker process; requires the identity flag (Python worker only)")
	m.fs.DurationVar(&m.HeartbeatInterval, prefix+"heartbeat-interval", 0, "Worker heartbeat interval (Python worker only; unset uses the SDK default)")
	m.fs.BoolVar(&m.ActivitiesOnly, prefix+"activities-only", false, "Register only activities, so the worker takes no workflow tasks (kitchen-sink Python worker only)")
	return m.fs
}
