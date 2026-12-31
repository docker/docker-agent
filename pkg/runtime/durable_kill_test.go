package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/tools"
)

// killPoint is where in its run a worker process waits to be killed.
type killPoint string

const (
	killAtModel    killPoint = "model"    // part of the second answer is stored
	killInCharge   killPoint = "charge"   // in a tool that is not idempotent
	killInIndex    killPoint = "index"    // in an idempotent tool
	killAtRecorded killPoint = "recorded" // charge has its result, deploy is running
	killAtFinished killPoint = "finished" // charge's hook has run too, deploy is running
)

const (
	killPointEnv = "DURABLE_KILL_POINT"
	killDirEnv   = "DURABLE_KILL_DIR"
	killDeadline = time.Minute
)

func (p killPoint) signal() string { return "reached " + string(p) }

// killScene is what the processes of a test share: a directory with the
// session database and, outside of it, the side effects of the tools.
type killScene struct {
	dir string
	// at is where this process waits to be killed. The test's own process
	// has none and never waits.
	at killPoint
}

// reach tells the parent that the process is at point, and stays there.
func (s killScene) reach(point killPoint) {
	if s.at != point {
		return
	}
	fmt.Fprintln(os.Stdout, point.signal())
	select {}
}

// whileDeployRuns says whether the process is to be killed during a batch.
func (s killScene) whileDeployRuns() bool {
	return s.at == killAtRecorded || s.at == killAtFinished
}

func (s killScene) openStore(t *testing.T) session.Store {
	t.Helper()
	store, err := sqlitestore.New(t.Context(), filepath.Join(s.dir, "session.db"))
	require.NoError(t, err)
	return store
}

func (s killScene) effectsFile() string { return filepath.Join(s.dir, "effects") }

// note records a side effect where a killed process cannot take it back.
func (s killScene) note(effect string) error {
	f, err := os.OpenFile(s.effectsFile(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(f, effect)
	return errors.Join(err, f.Close())
}

// effects counts the side effects of all processes so far.
func (s killScene) effects(t *testing.T) map[string]int {
	t.Helper()
	data, err := os.ReadFile(s.effectsFile())
	if !errors.Is(err, fs.ErrNotExist) {
		require.NoError(t, err)
	}
	counts := make(map[string]int)
	for effect := range strings.FieldsSeq(string(data)) {
		counts[effect]++
	}
	return counts
}

// runtime builds the runtime every process of the scene runs.
func (s killScene) runtime(t *testing.T, store session.Store, model *transcriptProvider) *DurableRuntime {
	t.Helper()
	deploying := make(chan struct{})
	tool := func(name string, idempotent bool, work func(ctx context.Context)) tools.Tool {
		return tools.Tool{
			Name:        name,
			Parameters:  map[string]any{},
			Annotations: tools.ToolAnnotations{IdempotentHint: idempotent},
			Handler: func(ctx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
				if err := s.note(name); err != nil {
					return nil, err
				}
				work(ctx)
				return tools.ResultSuccess(name + " done"), nil
			},
		}
	}
	root := rootAgent(model,
		agent.WithTools(
			tool("charge", false, func(context.Context) {
				s.reach(killInCharge)
				if s.whileDeployRuns() {
					<-deploying
				}
			}),
			tool("index", true, func(context.Context) { s.reach(killInIndex) }),
			tool("deploy", false, func(ctx context.Context) {
				if s.whileDeployRuns() {
					close(deploying)
					<-ctx.Done()
				}
			}),
		),
		agent.WithHooks(&latest.HooksConfig{
			PostToolUse: []latest.HookMatcherConfig{{
				Matcher: "charge",
				Hooks:   []latest.HookDefinition{{Type: "builtin", Command: "test_note_post_charge"}},
			}},
		}),
	)
	rt := durableRuntime(t, store, root)
	require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_note_post_charge",
		func(context.Context, *hooks.Input, []string) (*hooks.Output, error) {
			return nil, s.note("post_charge")
		}))
	rt.hooks.buildExecutors()
	return rt
}

// holdingStore stops the process right after a checkpoint is saved in which
// the charge call has got as far as the process is to be killed at.
type holdingStore struct {
	session.Store
	session.RunStore

	scene killScene
}

func (s *holdingStore) SaveRun(ctx context.Context, sessionID string, data []byte) error {
	if err := s.RunStore.SaveRun(ctx, sessionID, data); err != nil {
		return err
	}
	var cp checkpoint
	if err := json.Unmarshal(data, &cp); err != nil {
		return err
	}
	switch cp.Calls["call_charge"].Progress {
	case toolexec.CallRecorded:
		s.scene.reach(killAtRecorded)
	case toolexec.CallFinished:
		s.scene.reach(killAtFinished)
	}
	return nil
}

// callTools is an answer that calls each of the named tools.
func callTools(names ...string) chat.MessageStream {
	answer := newStreamBuilder()
	for _, name := range names {
		answer.AddToolCallName("call_"+name, name).AddToolCallArguments("call_"+name, `{}`)
	}
	return answer.AddToolCallStopWithUsage(1, 1).Build()
}

// TestDurableKillWorker is not a test: it is the process the tests below
// kill. It takes up the run on record, or starts one if there is none.
func TestDurableKillWorker(t *testing.T) {
	scene := killScene{dir: os.Getenv(killDirEnv), at: killPoint(os.Getenv(killPointEnv))}
	if scene.at == "" {
		t.Skip("runs only as the child process of the kill tests")
	}
	store := scene.openStore(t)
	defer store.Close()
	model := &transcriptProvider{}
	rt := scene.runtime(t, &holdingStore{Store: store, RunStore: store.(session.RunStore), scene: scene}, model)

	if runs := recordedRuns(t, store); len(runs) > 0 {
		continued(t, rt, runs[0].SessionID)
		t.Fatalf("the continued run ended without reaching %q", scene.at)
	}

	calls := []string{"charge"}
	switch {
	case scene.at == killInIndex:
		calls = []string{"index"}
	case scene.whileDeployRuns():
		calls = []string{"charge", "deploy"}
	}
	asked := false
	model.answer = func(ctx context.Context) chat.MessageStream {
		if asked {
			return &cutOffStream{cancelled: ctx.Done()}
		}
		asked = true
		return callTools(calls...)
	}
	sess := session.New(session.WithUserMessage("build it"), session.WithNonInteractive(true), session.WithToolsApproved(true))
	for ev := range rt.RunStream(t.Context(), sess) {
		if _, answering := ev.(*AgentChoiceEvent); answering {
			scene.reach(killAtModel)
		}
	}
	t.Fatalf("the run ended without reaching %q", scene.at)
}

// killAt runs a worker process on dir until it reports to be at point, and
// kills it there.
func killAt(t *testing.T, dir string, point killPoint) {
	t.Helper()
	seedSQLiteFile(t, filepath.Join(dir, "session.db"))
	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), killDeadline)
	defer cancel()
	// The worker has a timeout of its own, in case this process dies first.
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestDurableKillWorker$", "-test.timeout="+killDeadline.String())
	// A killed process leaves its temporary files: they go with the test's.
	tmp := t.TempDir()
	cmd.Env = append(os.Environ(), killPointEnv+"="+string(point), killDirEnv+"="+dir,
		"TMPDIR="+tmp, "TMP="+tmp, "TEMP="+tmp)
	cmd.WaitDelay = 5 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())

	var output []string
	reached := false
	for lines := bufio.NewScanner(stdout); !reached && lines.Scan(); {
		output = append(output, lines.Text())
		reached = lines.Text() == point.signal()
	}
	killErr := cmd.Process.Kill()
	waitErr := cmd.Wait()

	require.True(t, reached, "the worker never got to %q: %v\n%s\n%s", point, waitErr, strings.Join(output, "\n"), &stderr)
	require.NoError(t, killErr)
	if goruntime.GOOS != "windows" {
		require.Equal(t, -1, cmd.ProcessState.ExitCode(), "the worker is ended by the signal, not by itself")
	}
}

func TestDurableRunSurvivesAKill(t *testing.T) {
	t.Parallel()
	tests := []struct {
		at killPoint
		// partial is what the unfinished step left in the store.
		partial []string
		// calls are the tools the model called, results what it is told of them.
		calls, results []string
		// killed and total count the side effects at the kill and at the end.
		killed, total map[string]int
	}{
		{
			at:      killAtModel,
			partial: []string{"tool: charge done", "assistant: The answer is"},
			calls:   []string{"charge"},
			results: []string{"charge done"},
			killed:  map[string]int{"charge": 1},
			total:   map[string]int{"charge": 1},
		},
		{
			at:      killInCharge,
			calls:   []string{"charge"},
			results: []string{toolexec.InterruptedResult},
			killed:  map[string]int{"charge": 1},
			total:   map[string]int{"charge": 1},
		},
		{
			at:      killInIndex,
			calls:   []string{"index"},
			results: []string{"index done"},
			killed:  map[string]int{"index": 1},
			total:   map[string]int{"index": 2},
		},
		{
			at:      killAtRecorded,
			partial: []string{"tool: charge done"},
			calls:   []string{"charge", "deploy"},
			results: []string{"charge done", toolexec.InterruptedResult},
			killed:  map[string]int{"charge": 1, "deploy": 1, "post_charge": 0},
			total:   map[string]int{"charge": 1, "deploy": 1, "post_charge": 1},
		},
		{
			at:      killAtFinished,
			partial: []string{"tool: charge done"},
			calls:   []string{"charge", "deploy"},
			results: []string{"charge done", toolexec.InterruptedResult},
			killed:  map[string]int{"charge": 1, "deploy": 1, "post_charge": 1},
			total:   map[string]int{"charge": 1, "deploy": 1, "post_charge": 1},
		},
	}
	for _, tt := range tests {
		t.Run(string(tt.at), func(t *testing.T) {
			t.Parallel()
			scene := killScene{dir: t.TempDir()}
			assertEffects := func(want map[string]int, when string) {
				got := scene.effects(t)
				for effect, times := range want {
					assert.Equal(t, times, got[effect], "%s %s", effect, when)
				}
			}

			killAt(t, scene.dir, tt.at)

			store := scene.openStore(t)
			defer store.Close()
			runs := recordedRuns(t, store)
			require.Len(t, runs, 1)
			assert.False(t, runs[0].Suspended)
			assert.Zero(t, runs[0].Crashes)
			sessionID := runs[0].SessionID
			assertEffects(tt.killed, "when killed")
			asked := []string{"user: build it", "assistant: "}
			assert.Equal(t, append(asked[:2:2], tt.partial...), stored(t, store, sessionID), "what the killed process left")

			model := &transcriptProvider{}
			continued(t, scene.runtime(t, store, model), sessionID)

			assertEffects(tt.total, "in total")
			for _, result := range tt.results {
				asked = append(asked, "tool: "+result)
			}
			requests := model.received()
			require.Len(t, requests, 1)
			assert.Equal(t, asked, sent(requests[0]))
			assert.Equal(t, append(asked, "assistant: done"), stored(t, store, sessionID))
			var answered []string
			for _, msg := range requests[0] {
				if msg.Role == chat.MessageRoleTool {
					answered = append(answered, strings.TrimPrefix(msg.ToolCallID, "call_"))
				}
			}
			assert.Equal(t, tt.calls, answered, "each result is the one of its call")
			assert.Empty(t, recordedRuns(t, store))
		})
	}
}

func TestDurableRunKilledAtTheSameStepIsGivenUp(t *testing.T) {
	t.Parallel()
	// The documented limit, not maxRunCrashes: changing it is to be noticed.
	const crashes = 5
	scene := killScene{dir: t.TempDir()}
	var sessionID string
	for i := range crashes {
		killAt(t, scene.dir, killInIndex)

		store := scene.openStore(t)
		runs := recordedRuns(t, store)
		require.NoError(t, store.Close())
		require.Len(t, runs, 1)
		assert.Equal(t, i, runs[0].Crashes, "a crash counts once the run is taken up again")
		sessionID = runs[0].SessionID
	}

	store := scene.openStore(t)
	defer store.Close()
	model := &transcriptProvider{}
	_, events, err := scene.runtime(t, store, model).ContinueStream(t.Context(), sessionID)

	require.Error(t, err)
	assert.Nil(t, events)
	assert.Empty(t, model.received())
	assert.Equal(t, map[string]int{"index": crashes}, scene.effects(t))
	assert.Equal(t, []string{"user: build it", "assistant: "}, stored(t, store, sessionID))
	assert.Empty(t, recordedRuns(t, store))
}
