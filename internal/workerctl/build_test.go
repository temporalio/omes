package workerctl

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestUsePnpmInsteadOfCorepack(t *testing.T) {
	pnpmDir := t.TempDir()
	pnpmName := "pnpm"
	if runtime.GOOS == "windows" {
		pnpmName += ".cmd"
	}
	pnpmPath := filepath.Join(pnpmDir, pnpmName)
	if err := os.WriteFile(pnpmPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", pnpmDir)

	tests := []struct {
		name     string
		corepack string
	}{
		{
			name:     "absolute path",
			corepack: "corepack",
		},
		{
			name:     "Windows command path",
			corepack: "corepack.cmd",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cmd := &exec.Cmd{
				Path: filepath.Join(t.TempDir(), test.corepack),
				Args: []string{"corepack", "pnpm", "install", "--frozen-lockfile"},
			}
			if err := usePnpmInsteadOfCorepack(context.Background(), cmd); err != nil {
				t.Fatal(err)
			}

			if cmd.Path != pnpmPath {
				t.Errorf("expected executable %q, got %q", pnpmPath, cmd.Path)
			}
			wantArgs := []string{pnpmPath, "install", "--frozen-lockfile"}
			if !slices.Equal(cmd.Args, wantArgs) {
				t.Errorf("expected arguments %q, got %q", wantArgs, cmd.Args)
			}
		})
	}
}

func TestUsePnpmInsteadOfCorepackAbsent(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	cmd := exec.Command("corepack", "pnpm", "install")

	err := usePnpmInsteadOfCorepack(context.Background(), cmd)
	if err == nil {
		t.Fatal("expected error when pnpm is not on PATH")
	}
	if !strings.Contains(err.Error(), "pnpm") {
		t.Errorf("expected pnpm lookup error, got %v", err)
	}
}

func TestUsePnpmInsteadOfCorepackIgnoresOtherCommands(t *testing.T) {
	tests := []struct {
		name string
		cmd  *exec.Cmd
	}{
		{
			name: "unrelated command",
			cmd:  exec.Command("npm", "install"),
		},
		{
			name: "corepack without pnpm",
			cmd:  exec.Command("corepack", "yarn", "install"),
		},
		{
			name: "corepack without arguments",
			cmd:  exec.Command("corepack"),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := test.cmd.Path
			args := slices.Clone(test.cmd.Args)

			if err := usePnpmInsteadOfCorepack(context.Background(), test.cmd); err != nil {
				t.Fatal(err)
			}
			if test.cmd.Path != path {
				t.Errorf("expected executable %q, got %q", path, test.cmd.Path)
			}
			if !slices.Equal(test.cmd.Args, args) {
				t.Errorf("expected arguments %q, got %q", args, test.cmd.Args)
			}
		})
	}
}

func TestDotNetSDKRemovedStartContext(t *testing.T) {
	writeFile := func(t *testing.T, relPath, content string) string {
		t.Helper()
		dir := t.TempDir()
		fullPath := filepath.Join(dir, relPath)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	t.Run("source checkout declares class", func(t *testing.T) {
		dir := writeFile(t, "src/Temporalio/Nexus/TemporalOperationHandler.cs", "public class TemporalOperationStartContext {}")
		removed, err := dotNetSDKRemovedStartContext(dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if removed {
			t.Error("expected false when class TemporalOperationStartContext is declared")
		}
	})

	t.Run("source checkout declares class in arbitrary cs file", func(t *testing.T) {
		dir := writeFile(t, "src/Temporalio/Other/Context.cs", "public class TemporalOperationStartContext {}")
		removed, err := dotNetSDKRemovedStartContext(dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if removed {
			t.Error("expected false when class TemporalOperationStartContext is declared in another file")
		}
	})

	t.Run("source checkout removed class", func(t *testing.T) {
		dir := writeFile(t, "src/Temporalio/Nexus/TemporalOperationHandler.cs", "// TemporalOperationStartContext was removed\npublic class TemporalOperationHandler {}")
		removed, err := dotNetSDKRemovedStartContext(dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !removed {
			t.Error("expected true when only comment mentions TemporalOperationStartContext")
		}
	})

	t.Run("source checkout ignores obj dir", func(t *testing.T) {
		dir := writeFile(t, "src/Temporalio/obj/Generated.cs", "public class TemporalOperationStartContext {}")
		removed, err := dotNetSDKRemovedStartContext(dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !removed {
			t.Error("expected true when class only appears under obj/")
		}
	})

	t.Run("source checkout missing src dir returns error", func(t *testing.T) {
		if _, err := dotNetSDKRemovedStartContext(t.TempDir()); err == nil {
			t.Error("expected error when src/Temporalio does not exist")
		}
	})

	versionTests := []struct {
		version string
		want    bool
	}{
		{version: "1.23.0", want: false},
		{version: "v1.23.1", want: false},
		{version: "1.24.0-alpha.1", want: true},
		{version: "1.24.0", want: true},
		{version: "v1.24.0", want: true},
		{version: "2.0.0", want: true},
	}
	for _, tc := range versionTests {
		t.Run("package version "+tc.version, func(t *testing.T) {
			got, err := dotNetSDKRemovedStartContext(tc.version)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("dotNetSDKRemovedStartContext(%q) = %v, want %v", tc.version, got, tc.want)
			}
		})
	}
}
