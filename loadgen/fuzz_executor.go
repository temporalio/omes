package loadgen

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/golang/protobuf/proto"
	"github.com/temporalio/omes/loadgen/kitchensink"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const NexusActionsOption = "nexus-actions"

const ChildWorkflowMemoOption = "child-workflow-memo"

type FileOrArgs struct {
	// If set, the file to load the input from
	FilePath string
	// If set, args to pass to the Rust input generator. Do not specify output args, as it is
	// expected that the proto output is written to stdout (the default).
	Args []string
}

type FuzzExecutor struct {
	// Must be specified, called once on startup, and determines how TestInputs will be used for
	// iterations of the scenario. If a file is specified, it will be loaded and used as the input
	// for every iteration. If generator args are specified, it will be invoked once per iteration
	// and those inputs will be saved and then fed out to each iteration.
	InitInputs func(context.Context, ScenarioInfo) FileOrArgs

	DefaultConfiguration RunConfiguration
}

// DeclareFuzzExecutorOptions declares the options [FuzzExecutor] itself reads.
// Scenarios using it should call this from their own Options declaration so the
// options validate and appear in `list-scenarios`.
func DeclareFuzzExecutorOptions(o *OptionSet) {
	declareNexusEndpointOption(o)
	o.String("kitchen-sink-gen", "", "Name of, or absolute path to, the kitchen-sink-gen executable.")
}

func (k FuzzExecutor) Run(ctx context.Context, info ScenarioInfo) error {
	if k.InitInputs == nil {
		return fmt.Errorf("InitInputs must be specified")
	}

	// Generated Nexus actions need the endpoint before InitInputs names it. A
	// worker without Nexus actions can run without creating an unused endpoint.
	generateNexus := true
	if info.Options != nil {
		if enabled, err := info.Options.GetBool(NexusActionsOption); err == nil {
			generateNexus = enabled
		}
	}
	if generateNexus {
		if info.OptionString(NexusEndpointOption) == "" {
			if _, err := info.EnsureNexusEndpoint(ctx); err != nil {
				return fmt.Errorf("failed to create nexus endpoint: %w", err)
			}
		}
		info.Logger.Infof("Using nexus endpoint %q", info.NexusEndpointName())
	}

	var testInputs []*kitchensink.TestInput
	// Load or generate inputs
	fileOrArgs := k.InitInputs(ctx, info)
	if fileOrArgs.FilePath != "" {
		fDat, err := os.ReadFile(fileOrArgs.FilePath)
		if err != nil {
			return fmt.Errorf("failed to read test input from file on disk: %w", err)
		}
		asTInput := &kitchensink.TestInput{}
		err = proto.Unmarshal(fDat, asTInput)
		if err != nil {
			return fmt.Errorf("failed to unmarshal test input from file on disk: %w", err)
		}
		testInputs = append(testInputs, asTInput)
		// Generated files contain the endpoint created for their original run.
		// Bind those references to this run's endpoint without changing the saved input.
		rebound := rebindGeneratedNexusEndpoints(asTInput.ProtoReflect(), info.NexusEndpointName())
		if rebound > 0 {
			info.Logger.Infof("Rebound %d generated Nexus endpoint references for replay", rebound)
		}
	} else if fileOrArgs.Args != nil {
		var cmd *exec.Cmd
		// The value of the 'kitchen-sink-gen' option is the name of or absolute
		// path to the executable.
		if executable := info.OptionString("kitchen-sink-gen"); executable != "" {
			cmd = exec.CommandContext(ctx, executable, fileOrArgs.Args...)
		} else {
			projDir := filepath.Join(info.RootPath, "loadgen", "kitchen-sink-gen", "Cargo.toml")
			args := []string{"run", "--manifest-path", projDir, "--"}
			args = append(args, fileOrArgs.Args...)
			cmd = exec.CommandContext(ctx, "cargo", args...)
		}
		cmd.Stderr = os.Stderr
		protoBytes, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("failed to run rust generator (%v): %w", cmd, err)
		}
		asTInput := &kitchensink.TestInput{}
		err = proto.Unmarshal(protoBytes, asTInput)
		if err != nil {
			return fmt.Errorf("failed to unmarshal generated test input: %w", err)
		}
		testInputs = append(testInputs, asTInput)
	} else {
		return fmt.Errorf("InitInputs must specify either a file or args")
	}

	// Create generic executor and run it
	ge := &GenericExecutor{
		Execute: func(ctx context.Context, run *Run) error {
			options := run.DefaultKitchenSinkWorkflowOptions()
			// TODO: Iterations
			testInputClone, ok := proto.Clone(testInputs[0]).(*kitchensink.TestInput)
			if !ok {
				panic("failed to clone test input")
			}
			options.Params = testInputClone
			// Run the workflow while we perform the client actions in the background
			return run.ExecuteKitchenSinkWorkflow(ctx, &options)
		},
	}
	return ge.Run(ctx, info)
}

func rebindGeneratedNexusEndpoints(message protoreflect.Message, endpoint string) int {
	count := 0
	if message.Descriptor().FullName() == "temporal.omes.kitchen_sink.ExecuteNexusOperation" {
		field := message.Descriptor().Fields().ByName("endpoint")
		if old := message.Get(field).String(); strings.HasPrefix(old, "test-nexus-endpoint-") {
			message.Set(field, protoreflect.ValueOfString(endpoint))
			count++
		}
	}
	message.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		if field.IsMap() {
			if field.MapValue().Kind() == protoreflect.MessageKind {
				value.Map().Range(func(_ protoreflect.MapKey, item protoreflect.Value) bool {
					count += rebindGeneratedNexusEndpoints(item.Message(), endpoint)
					return true
				})
			}
			return true
		}
		if field.Kind() != protoreflect.MessageKind {
			return true
		}
		if field.IsList() {
			list := value.List()
			for i := 0; i < list.Len(); i++ {
				count += rebindGeneratedNexusEndpoints(list.Get(i).Message(), endpoint)
			}
		} else {
			count += rebindGeneratedNexusEndpoints(value.Message(), endpoint)
		}
		return true
	})
	return count
}

func (k FuzzExecutor) GetDefaultConfiguration() RunConfiguration {
	return k.DefaultConfiguration
}
