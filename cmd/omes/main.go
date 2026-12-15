package main

import (
	"os"

	"github.com/spf13/cobra"
	_ "github.com/temporalio/omes/scenarios"         // Register scenarios (side-effect)
	_ "github.com/temporalio/omes/scenarios/project" // Register project scenario
)

func main() {
	var rootCmd = &cobra.Command{
		Use:   "omes",
		Short: "A load generator for Temporal",
	}
	rootCmd.PersistentFlags().Bool("json-errors", false, "Emit a failure record as JSON on stderr")

	rootCmd.AddCommand(cleanupScenarioCmd())
	rootCmd.AddCommand(listScenariosCmd())
	rootCmd.AddCommand(prepareWorkerCmd())
	rootCmd.AddCommand(new(scenarioRunner).command())
	rootCmd.AddCommand(new(workerWithScenarioRunner).command())
	rootCmd.AddCommand(runWorkerCmd())

	// Execute prints the error itself. Printing it again here would land a second
	// copy below the usage text, reading as a second, separate failure.
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}
