package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/temporalio/omes/loadgen"
)

func TestExitOnErrorJSONErrors(t *testing.T) {
	if os.Getenv("OMES_TEST_EXIT_ON_ERROR") == "1" {
		os.Args = append(os.Args[:1], os.Args[3:]...)
		main()
		return
	}

	for _, tc := range []struct {
		name   string
		args   []string
		legacy string
		want   loadgen.FailureRecord
	}{
		{
			name:   "usage failure",
			args:   []string{"--iterations", "1", "--duration", "1s"},
			legacy: "--iterations and --duration cannot be combined; use --iterations to run a fixed number of times, or --duration to keep starting iterations for a period\n",
			want:   loadgen.FailureRecord{Phase: "setup", Operation: "validate-input", Class: "invalid"},
		},
		{
			name:   "fatal failure",
			args:   []string{"--tls-key-path", "unused"},
			legacy: "failed dialing: failed to load TLS config: got TLS key with no cert",
			want:   loadgen.FailureRecord{Phase: "setup", Operation: "dial", Class: "other"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stderr := func(flags ...string) string {
				args := []string{"-test.run=^TestExitOnErrorJSONErrors$", "--", "run-scenario",
					"--scenario", "workflow_with_single_noop_activity", "--run-id", "test-run"}
				args = append(args, tc.args...)
				cmd := exec.CommandContext(t.Context(), os.Args[0], append(args, flags...)...)
				cmd.Env = append(os.Environ(), "OMES_TEST_EXIT_ON_ERROR=1")
				stdout, err := cmd.Output()
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
				require.Equal(t, 1, exitErr.ExitCode())
				require.Empty(t, stdout)
				return string(exitErr.Stderr)
			}

			without := stderr()
			require.Contains(t, without, tc.legacy)
			require.NotContains(t, without, `"textHash"`)

			line, legacy, ok := strings.Cut(stderr("--json-errors"), "\n")
			require.True(t, ok)
			require.Contains(t, legacy, tc.legacy)
			require.NotContains(t, legacy, `"textHash"`)
			require.NotContains(t, line, tc.legacy)
			var record loadgen.FailureRecord
			require.NoError(t, json.Unmarshal([]byte(line), &record))
			require.Regexp(t, `^[0-9a-f]{16}$`, record.TextHash)
			want := tc.want
			want.TextHash = record.TextHash
			require.Equal(t, want, record)
		})
	}
}
