package plugin_test

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	pluginv1 "github.com/chadit/CairnOS/internal/api/gen/cairnos/plugin/v1"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/pkg/plugin"
	"github.com/chadit/CairnOS/pkg/runner"
)

// helperRunnerEnv picks the runner TestHelperPlugin serves. Unset keeps the
// mock the Serve stop tests talk to.
const helperRunnerEnv = "CAIRNOS_TEST_SDK_RUNNER"

// The two outcome runners: one that only implements Execute, and one that
// also streams, so both server paths answer the same outcomes.
const (
	runnerOutcomes          = "outcomes"
	runnerStreamingOutcomes = "streaming-outcomes"
)

// outcomeParam names the outcome a task asks for; any other value succeeds.
const (
	outcomeParam      = "outcome"
	outcomePlain      = "plain"
	outcomeClassified = "classified"
	outcomeSuccess    = "success"
)

// plainFailure is the unclassified error text, which has to reach the wire
// with nothing added to it. The classified outcome carries its own code and
// message the same way.
const (
	plainFailure      = "plain failure"
	classifiedCode    = "outcomes.limited"
	classifiedMessage = "slow down"
)

// streamedChunk is the one chunk the streaming runner sends before its
// outcome, and metaSource the Meta key its success carries.
const (
	streamedChunk = "working"
	metaSource    = "source"
)

// serveHelperRunner serves the runner helperRunnerEnv names.
func serveHelperRunner() error {
	switch os.Getenv(helperRunnerEnv) {
	case runnerOutcomes:
		return plugin.Serve(outcomeRunner{})
	case runnerStreamingOutcomes:
		return plugin.Serve(streamingOutcomeRunner{})
	default:
		return plugin.Serve(builtins.NewMock())
	}
}

// outcomeRunner answers each task with the outcome its params ask for.
type outcomeRunner struct{}

func (outcomeRunner) Name() string { return runnerOutcomes }

func (outcomeRunner) Validate(*runner.Task) error { return nil }

func (outcomeRunner) Execute(_ context.Context, task *runner.Task) (runner.Result, error) {
	switch task.Params[outcomeParam] {
	case outcomePlain:
		return runner.Result{}, errors.New(plainFailure)
	case outcomeClassified:
		return runner.Result{}, &runner.Error{
			Class: runner.ClassRateLimited, Code: classifiedCode, Message: classifiedMessage, RetryAfter: 1500 * time.Millisecond,
		}
	default:
		return runner.Result{
			Output: map[string]any{"answer": 42},
			Usage:  runner.Usage{InputTokens: 3, CostUSD: 0.5},
			Meta:   map[string]string{metaSource: runnerOutcomes},
		}, nil
	}
}

// streamingOutcomeRunner sends one chunk, then answers like outcomeRunner.
type streamingOutcomeRunner struct{ outcomeRunner }

func (s streamingOutcomeRunner) ExecuteStream(ctx context.Context, task *runner.Task, out chan<- runner.Chunk) (runner.Result, error) {
	out <- runner.Chunk{Time: time.Now(), Data: streamedChunk}

	return s.Execute(ctx, task)
}

// TestExecuteTerminalEventCarriesTheOutcomeAsReturned reads the raw event that
// closes an Execute stream. A plain error's text and a classified error's
// fields reach the wire as the runner returned them, on the plain and the
// streaming path alike.
func TestExecuteTerminalEventCarriesTheOutcomeAsReturned(t *testing.T) {
	t.Parallel()

	outcomes := []struct {
		want    *pluginv1.ExecuteEvent
		outcome string
	}{
		{
			outcome: outcomePlain,
			want: &pluginv1.ExecuteEvent{Event: &pluginv1.ExecuteEvent_Error{Error: &pluginv1.ClassifiedError{
				Class: pluginv1.ErrorClass_ERROR_CLASS_PERMANENT, Code: runnerOutcomes + ".error", Message: plainFailure,
			}}},
		},
		{
			outcome: outcomeClassified,
			want: &pluginv1.ExecuteEvent{Event: &pluginv1.ExecuteEvent_Error{Error: &pluginv1.ClassifiedError{
				Class: pluginv1.ErrorClass_ERROR_CLASS_RATE_LIMITED, Code: classifiedCode, Message: classifiedMessage, RetryAfterMs: 1500,
			}}},
		},
		{
			outcome: outcomeSuccess,
			want: &pluginv1.ExecuteEvent{Event: &pluginv1.ExecuteEvent_Result{Result: &pluginv1.Result{
				OutputJson: `{"answer":42}`,
				Usage:      &pluginv1.Usage{InputTokens: 3, CostUsd: 0.5},
				Meta:       map[string]string{metaSource: runnerOutcomes},
			}}},
		},
	}

	paths := []struct {
		name       string
		runner     string
		wantEvents int
	}{
		{name: "execute", runner: runnerOutcomes, wantEvents: 1},
		{name: "execute stream", runner: runnerStreamingOutcomes, wantEvents: 2},
	}

	for _, path := range paths {
		t.Run(path.name, func(t *testing.T) {
			t.Parallel()

			conn, stop := startOutcomePlugin(t, path.runner)
			client := pluginv1.NewRunnerPluginClient(conn)

			for _, tt := range outcomes {
				events := executeEvents(t, client, tt.outcome)

				if len(events) != path.wantEvents {
					t.Fatalf("%s: %d events, want %d", tt.outcome, len(events), path.wantEvents)
				}

				if last := events[len(events)-1]; !proto.Equal(last, tt.want) {
					t.Fatalf("%s: terminal event = %v, want %v", tt.outcome, last, tt.want)
				}
			}

			stop()
		})
	}
}

// startOutcomePlugin runs this test binary as a plugin serving runnerName. The
// returned stop closes its stdin and waits for a clean exit; it has to run in
// the test body, because the test context ends, and kills the plugin, before
// cleanups run.
func startOutcomePlugin(t *testing.T, runnerName string) (*grpc.ClientConn, func()) {
	t.Helper()

	proc, socket, output := pluginCommand(t)
	proc.Env = append(proc.Env, helperRunnerEnv+"="+runnerName)

	stdin, err := proc.StdinPipe()
	if err != nil {
		t.Fatalf("open plugin stdin: %v", err)
	}

	if err := proc.Start(); err != nil {
		t.Fatalf("start plugin: %v", err)
	}

	stop := func() {
		if err := stdin.Close(); err != nil {
			t.Fatalf("close plugin stdin: %v", err)
		}

		requireCleanExit(t, proc, output, "stdin closed")
	}

	return dialPlugin(t, socket), stop
}

// executeEvents runs one task asking for outcome and returns every event the
// stream carried, in order.
func executeEvents(t *testing.T, client pluginv1.RunnerPluginClient, outcome string) []*pluginv1.ExecuteEvent {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), describeTimeout)
	defer cancel()

	request := &pluginv1.ExecuteRequest{Task: &pluginv1.Task{ParamsJson: `{"outcome":"` + outcome + `"}`, Resolved: true}}

	stream, err := client.Execute(ctx, request, grpc.WaitForReady(true))
	if err != nil {
		t.Fatalf("execute %s: %v", outcome, err)
	}

	var events []*pluginv1.ExecuteEvent

	for {
		event, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			return events
		}

		if recvErr != nil {
			t.Fatalf("receive %s event: %v", outcome, recvErr)
		}

		events = append(events, event)
	}
}
