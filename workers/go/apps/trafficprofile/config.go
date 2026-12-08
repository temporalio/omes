package trafficprofile

// Project config format (the project config file, JSON; configs/ are generated from this doc):
//
//	{
//	  "source":       "<free text: where the traffic model comes from>",
//	  "mode":         "<free text: e.g. sample | calibrated>",
//	  "seed":         <int, informational>,
//	  "time_scale":   <float > 0; multiplies timers, durations, external offsets, timeouts>,
//	  "records_path": "<file; one JSON line per client call is appended, see record>",
//	  "schedule":     ["<Type>.<variant>", ...],   // iteration i runs schedule[i % len(schedule)]
//	  "profiles": {
//	    "<Type>.<variant>": {
//	      "type":           "<registered workflow type name>",
//	      "variant":        "<variant name>",
//	      "span_ms":        <int, optional: observed unscaled source span in ms; model.py configure uses it, and the driver waits this long (scaled) before polling for the close>,
//	      "input_bytes":    <int, padding bytes in the workflow input>,
//	      "run_timeout_ms": <int, unscaled; 0 = none; scaled value is floored at 1 s>,
//	      "external": [
//	        {"offset_ms": <int, unscaled>, "kind": "signal" | "update" | "signal_with_start",
//	         "name": "<signal or update name>", "bytes": <int, []byte padding argument>}
//	      ],
//	      "params": { ... workflow specific ... }
//	    }
//	  }
//	}
//
// A "signal_with_start" entry with offset_ms 0 replaces the plain start with SignalWithStartWorkflow.
//
// Records file: one JSON object per line:
//
//	{"ts": "<RFC3339Nano>", "workflow_id": "...", "type": "...", "variant": "...",
//	 "call": "start" | "signal_with_start" | "signal" | "update", "ok": true, "err": ""}

import (
	"encoding/json"
	"fmt"
)

type externalEntry struct {
	OffsetMs int64  `json:"offset_ms"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Bytes    int    `json:"bytes"`
}

type profile struct {
	Type         string          `json:"type"`
	Variant      string          `json:"variant"`
	SpanMs       int64           `json:"span_ms"`
	InputBytes   int             `json:"input_bytes"`
	RunTimeoutMs int64           `json:"run_timeout_ms"`
	External     []externalEntry `json:"external"`
	Params       json.RawMessage `json:"params"`
}

type projectConfig struct {
	Source      string             `json:"source"`
	Mode        string             `json:"mode"`
	Seed        int64              `json:"seed"`
	TimeScale   float64            `json:"time_scale"`
	RecordsPath string             `json:"records_path"`
	Schedule    []string           `json:"schedule"`
	Profiles    map[string]profile `json:"profiles"`
}

func parseConfig(data []byte) (*projectConfig, error) {
	var c projectConfig
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if c.TimeScale <= 0 {
		return nil, fmt.Errorf("time_scale must be > 0, got %v", c.TimeScale)
	}
	if c.RecordsPath == "" {
		return nil, fmt.Errorf("records_path is required")
	}
	if len(c.Schedule) == 0 {
		return nil, fmt.Errorf("schedule is empty")
	}
	known := map[string]bool{}
	for _, r := range registrations {
		known[r.name] = true
	}
	for _, key := range c.Schedule {
		p, ok := c.Profiles[key]
		if !ok {
			return nil, fmt.Errorf("schedule key %q has no profile", key)
		}
		if !known[p.Type] {
			return nil, fmt.Errorf("profile %q: workflow type %q is not registered", key, p.Type)
		}
		for _, e := range p.External {
			switch e.Kind {
			case "signal", "update":
			case "signal_with_start":
				if e.OffsetMs != 0 {
					return nil, fmt.Errorf("profile %q: signal_with_start must have offset_ms 0", key)
				}
			default:
				return nil, fmt.Errorf("profile %q: unknown external kind %q", key, e.Kind)
			}
		}
	}
	return &c, nil
}
