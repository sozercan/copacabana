// Command copa-worker runs the scan, build and verify steps inside Jobs created by copa-rollout-controller. Each step
// takes its task as one JSON argument.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/sozercan/copacabana/internal/attest"
	"github.com/sozercan/copacabana/internal/registry"
	"github.com/sozercan/copacabana/internal/worker"
)

func main() {
	w := worker.Worker{
		Registry:    registry.New(os.Getenv("COPA_INSECURE_REGISTRIES")),
		TrivyServer: os.Getenv("COPA_TRIVY_SERVER"),
		TrivyBin:    "trivy",
		BuildKit:    worker.BuildKitSocket,
		WorkDir:     "/work",
		Keys:        "/keys",
	}
	steps := map[string]func(context.Context, string) ([]byte, error){
		"scan": step(w.Scan), "build": step(w.Build), "verify": step(w.Verify),
	}
	args := append(os.Args[1:], "", "")
	if args[0] == "keygen" {
		flags := flag.NewFlagSet("keygen", flag.ExitOnError)
		dir := flags.String("out", ".", "output directory")
		if err := errors.Join(flags.Parse(os.Args[2:]), attest.GenerateKey(*dir)); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	if steps[args[0]] == nil {
		fmt.Fprintln(os.Stderr, "usage: copa-worker scan|build|verify TASK, or copa-worker keygen --out DIR")
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	result, err := steps[args[0]](ctx, args[1])
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		msg := err.Error()
		result, _ = json.Marshal(worker.Failure{Error: msg[:min(len(msg), 3500)]})
	}
	fmt.Println(string(result))
	// Best effort: outside a pod the file may not exist.
	_ = os.WriteFile(worker.TerminationLog, result, 0o600)
	if err != nil {
		os.Exit(1)
	}
}

// step decodes a step's task and encodes its result.
func step[T, R any](run func(context.Context, T) (*R, error)) func(context.Context, string) ([]byte, error) {
	return func(ctx context.Context, raw string) ([]byte, error) {
		var task T
		if err := json.Unmarshal([]byte(raw), &task); err != nil {
			return nil, fmt.Errorf("parsing the task: %w", err)
		}
		result, err := run(ctx, task)
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	}
}
