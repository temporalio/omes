package trafficprofile

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/temporalio/omes/workers/go/harness"
	"go.temporal.io/api/enums/v1"
	sdkclient "go.temporal.io/sdk/client"
)

type record struct {
	TS         string `json:"ts"`
	WorkflowID string `json:"workflow_id"`
	Type       string `json:"type"`
	Variant    string `json:"variant"`
	Call       string `json:"call"`
	OK         bool   `json:"ok"`
	Err        string `json:"err"`
}

type driver struct {
	cfg *projectConfig
	mu  sync.Mutex
	f   *os.File
}

var projectDriver = &driver{}

func (d *driver) init(_ sdkclient.Client, ic harness.ProjectInitContext) error {
	cfg, err := parseConfig(ic.ConfigJSON)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(cfg.RecordsPath), 0o755); err != nil {
		return fmt.Errorf("create records directory: %w", err)
	}
	f, err := os.OpenFile(cfg.RecordsPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open records file: %w", err)
	}
	d.cfg, d.f = cfg, f
	return nil
}

func (d *driver) execute(c sdkclient.Client, ec harness.ProjectExecuteContext) error {
	return d.run(context.Background(), c, ec)
}

func (d *driver) record(wfID string, p profile, call string, err error) {
	r := record{TS: time.Now().UTC().Format(time.RFC3339Nano), WorkflowID: wfID, Type: p.Type, Variant: p.Variant, Call: call, OK: err == nil}
	if err != nil {
		r.Err = err.Error()
	}
	line, _ := json.Marshal(r)
	d.mu.Lock()
	defer d.mu.Unlock()
	_, _ = d.f.Write(append(line, '\n'))
}

func (d *driver) run(ctx context.Context, c sdkclient.Client, ec harness.ProjectExecuteContext) error {
	cfg := d.cfg
	p := cfg.Profiles[cfg.Schedule[int(ec.Iteration%int64(len(cfg.Schedule)))]]
	wfID := fmt.Sprintf("%s-%s-%d", ec.Run.ExecutionID, p.Type, ec.Iteration)
	opts := sdkclient.StartWorkflowOptions{
		ID:                 wfID,
		TaskQueue:          ec.TaskQueue,
		WorkflowRunTimeout: scaledFloor1s(p.RunTimeoutMs, cfg.TimeScale),
	}
	in := Input{TimeScale: cfg.TimeScale, Params: p.Params, Padding: randomBytes(p.InputBytes)}

	ext := slices.Clone(p.External)
	slices.SortStableFunc(ext, func(a, b externalEntry) int { return int(a.OffsetMs - b.OffsetMs) })

	var run sdkclient.WorkflowRun
	var err error
	call := "start"
	if len(ext) > 0 && ext[0].Kind == "signal_with_start" {
		call = "signal_with_start"
		run, err = c.SignalWithStartWorkflow(ctx, wfID, ext[0].Name, randomBytes(ext[0].Bytes), opts, p.Type, in)
		ext = ext[1:]
	} else {
		run, err = c.ExecuteWorkflow(ctx, opts, p.Type, in)
	}
	d.record(wfID, p, call, err)
	if err != nil {
		return err
	}
	begin := time.Now()

	for _, e := range ext {
		if wait := time.Until(begin.Add(scaled(e.OffsetMs, cfg.TimeScale))); wait > 0 {
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		arg := randomBytes(e.Bytes)
		if e.Kind == "update" {
			var h sdkclient.WorkflowUpdateHandle
			h, err = c.UpdateWorkflow(ctx, sdkclient.UpdateWorkflowOptions{
				WorkflowID:   wfID,
				UpdateName:   e.Name,
				Args:         []any{arg},
				WaitForStage: sdkclient.WorkflowUpdateStageCompleted,
			})
			if err == nil {
				err = h.Get(ctx, nil)
			}
		} else {
			err = c.SignalWorkflow(ctx, wfID, "", e.Name, arg)
		}
		d.record(wfID, p, e.Kind, err) // late entries may hit a closed workflow; recorded, not fatal
		if err != nil && stillRunning(ctx, c, wfID) {
			// A workflow still waiting for this entry would never close and hang the run.
			_ = c.TerminateWorkflow(ctx, wfID, "", "traffic driver: "+e.Kind+" "+e.Name+" failed")
			return fmt.Errorf("%s %s: %w", e.Kind, e.Name, err)
		}
	}
	// Sleep through the profile's span before polling: run.Get holds a history long poll
	// that the server expires about every 20 s, and re-polling for the whole run would add
	// driver load larger than the traffic being measured.
	if wait := time.Until(begin.Add(scaled(p.SpanMs, cfg.TimeScale))); wait > 0 {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return run.Get(ctx, nil)
}

func stillRunning(ctx context.Context, c sdkclient.Client, wfID string) bool {
	desc, err := c.DescribeWorkflowExecution(ctx, wfID, "")
	return err == nil && desc.GetWorkflowExecutionInfo().GetStatus() == enums.WORKFLOW_EXECUTION_STATUS_RUNNING
}
