// The upstream TCK drives the real stdio router and command bridge. All
// provider work stays in memory, including cancellation and streamed output.
package main

import (
	"context"
	"os"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acp"
	"github.com/hecatehq/acp-adapter-kit/commandbridge"
	"github.com/hecatehq/acp-adapter-kit/process"
	"github.com/hecatehq/acp-adapter-kit/runtimeacp"
)

func main() {
	info := acp.AdapterInfo{Name: "fixture", Version: "1", Capabilities: acp.Capabilities{MCPHTTP: true, AdditionalDirectories: true}}
	spec := commandbridge.Spec{
		SystemPrompt: true, SystemPromptOverride: true,
		Options: []commandbridge.SelectConfigOption{{
			ID: "model", Name: "Model", Category: "model", DefaultValue: "one",
			Options: []commandbridge.SelectValue{{Value: "one", Name: "One"}, {Value: "two", Name: "Two"}},
		}},
		BuildAuthStatus: func() (process.Spec, error) { return process.Spec{Command: "status"}, nil },
		ParseAuthStatus: func(process.Result, error) string { return "authenticated" },
		BuildPrompt: func(s commandbridge.Session, _ runtimeacp.PromptParams) (process.Spec, error) {
			return process.Spec{Command: "fixture", Dir: s.CWD}, nil
		},
		Runner: commandbridge.RunnerFunc(func(ctx context.Context, _ process.Spec) (process.Result, error) {
			// Leave time for the harness to stop a live command.
			select {
			case <-ctx.Done():
				return process.Result{}, ctx.Err()
			case <-time.After(200 * time.Millisecond):
				return process.Result{Stdout: []byte("OK")}, nil
			}
		}),
	}
	if err := commandbridge.NewProtocolServer(info, spec).Serve(os.Stdin, os.Stdout); err != nil {
		panic(err)
	}
}
