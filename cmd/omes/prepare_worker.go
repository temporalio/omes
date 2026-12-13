package main

import (
	"fmt"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/temporalio/omes/clioptions"
	"github.com/temporalio/omes/internal/workerctl"
	"github.com/temporalio/omes/loadgen"
)

func prepareWorkerCmd() *cobra.Command {
	b := workerBuilder{}
	cmd := &cobra.Command{
		Use:   "prepare-worker",
		Short: "Build worker ready to run",
		PreRun: func(cmd *cobra.Command, args []string) {
			b.preRun()
		},
		Run: func(cmd *cobra.Command, args []string) {
			repoDir, err := getRepoDir()
			if err != nil {
				exitOnError(cmd, b.Logger, loadgen.PhaseSetup, fmt.Errorf("failed to get root directory: %w", err))
			}
			baseDir := workerctl.BaseDir(repoDir, b.SdkOptions.Language)
			if _, err := b.Build(cmd.Context(), baseDir); err != nil {
				exitOnError(cmd, b.Logger, loadgen.PhaseSetup, err)
			}
		},
	}
	b.addCLIFlags(cmd.Flags())
	cmd.MarkFlagRequired("dir-name")
	cmd.MarkFlagRequired("language")
	return cmd
}

type workerBuilder struct {
	workerctl.Builder
	loggingOptions clioptions.LoggingOptions
}

func (b *workerBuilder) addCLIFlags(fs *pflag.FlagSet) {
	fs.StringVar(&b.DirName, "dir-name", "", "Directory name for prepared worker")
	fs.StringVar(&b.ProjectName, "project-name", "", "Name of project (builds a project instead of standard worker)")
	b.SdkOptions.AddCLIFlags(fs)
	fs.AddFlagSet(b.loggingOptions.FlagSet())
}

func (b *workerBuilder) preRun() {
	b.Logger = b.loggingOptions.MustCreateLogger()
}
