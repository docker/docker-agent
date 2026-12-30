package tuitest

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// echoModel is a tiny model used to unit-test the harness without pulling in
// the real TUI. It echoes typed runes into a buffer, clears on Enter, and
// renders the buffer prefixed with "echo: ". A delayed command lets us prove
// WaitFor polls asynchronously delivered frames.
type echoModel struct {
	buf     string
	delayed string
	working bool
}

func (m *echoModel) Init() tea.Cmd { return nil }

type delayedMsg struct{ text string }

func (m *echoModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.Code {
		case tea.KeyEnter:
			m.buf = ""
		case 'x':
			m.working = true
			// Pressing x schedules a message that lands a bit later, so a
			// WaitFor must poll rather than read a single synchronous frame.
			return m, tea.Tick(20*time.Millisecond, func(time.Time) tea.Msg {
				return delayedMsg{text: "later"}
			})
		default:
			m.buf += msg.Text
		}
	case delayedMsg:
		m.working = false
		m.delayed = msg.text
	case tea.MouseClickMsg:
		m.buf = "clicked"
	case tea.MouseMotionMsg:
		m.delayed = "moved"
	}
	return m, nil
}

func (m *echoModel) View() tea.View {
	view := tea.NewView("echo: " + m.buf + " " + m.delayed)
	if m.working {
		view.ProgressBar = tea.NewProgressBar(tea.ProgressBarIndeterminate, 0)
	}
	return view
}

func TestDriver_TypeAndAssert(t *testing.T) {
	d := New(t, &echoModel{}, 80, 24)
	d.Type("hi").Assert(Contains("echo: hi"))
}

func TestDriver_EnterClearsBuffer(t *testing.T) {
	d := New(t, &echoModel{}, 80, 24)
	d.Type("hello").
		Assert(Contains("hello")).
		Enter().
		Assert(Absent("hello"))
}

func TestDriver_WaitForPollsAsyncFrames(t *testing.T) {
	d := New(t, &echoModel{}, 80, 24, WithTimeout(2*time.Second))
	// The delayed message only arrives via tea.Tick, so a synchronous Assert
	// would miss it — WaitFor must poll until the frame updates.
	d.Press('x').WaitFor(Contains("later"))
}

type testProgram struct {
	programStarter

	send func(tea.Msg)
}

func (p testProgram) Send(msg tea.Msg) { p.send(msg) }

type recordingTB struct{ testing.TB }

func (recordingTB) Fatalf(format string, args ...any) {
	panic(fmt.Sprintf(format, args...))
}

func TestDriver_WaitForRequiresCapturedFrame(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit bool
		want string
	}{
		{"timeout", false, "timed out after 1s waiting"},
		{"exit", true, "program exited while waiting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := &Driver{
					tb:          recordingTB{t},
					program:     testProgram{send: func(tea.Msg) {}},
					frames:      &frameStore{},
					waitTimeout: time.Second,
					runDone:     make(chan struct{}),
				}
				if tc.exit {
					close(d.runDone)
				}
				require.PanicsWithValue(t,
					"tuitest: "+tc.want+" for NOT frame to contain \"Loading\"\n--- last frame ---\n",
					func() { d.WaitFor(Not(Contains("Loading"))) },
				)
			})
		})
	}
}

func TestDriver_WaitForChecksCapturedFrameBeforeRefreshing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frames := &frameStore{}
		frames.push("composer on two rows", false)
		var capture sync.Once
		d := &Driver{
			tb: t,
			program: testProgram{send: func(msg tea.Msg) {
				capture.Do(func() {
					frames.push("composer on one row", false)
					close(msg.(syncMsg).done)
				})
			}},
			frames:      frames,
			waitTimeout: time.Second,
			runDone:     make(chan struct{}),
		}
		d.WaitFor(Contains("composer on two rows"))
	})
}

func TestDriver_WaitForIdle(t *testing.T) {
	d := New(t, &echoModel{}, 80, 24)
	d.Press('x').WaitForIdle().Assert(Contains("later"))
}

// quitModel quits the program on 'q'. It guards against sendSync deadlocking
// when the sent message terminates the program before the barrier sentinel
// is processed.
type quitModel struct{ echoModel }

func (m *quitModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if key, ok := msg.(tea.KeyPressMsg); ok && key.Code == 'q' {
		return m, tea.Quit
	}
	// echoModel.Update mutates the embedded value in place.
	_, cmd := m.echoModel.Update(msg)
	return m, cmd
}

func TestDriver_SendSyncReturnsWhenMessageQuitsProgram(t *testing.T) {
	d := New(t, &quitModel{}, 80, 24, WithTimeout(2*time.Second))
	d.Press('q') // must not hang or fail even though no frame follows
}

type countingEchoModel struct {
	echoModel

	views atomic.Int32
}

func (m *countingEchoModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	_, cmd := m.echoModel.Update(msg)
	return m, cmd
}

func (m *countingEchoModel) View() tea.View {
	m.views.Add(1)
	return m.echoModel.View()
}

func TestDriver_TypeBatchesRender(t *testing.T) {
	origLive := *liveFrames
	origDump := *dumpFrames
	t.Cleanup(func() {
		*liveFrames = origLive
		*dumpFrames = origDump
	})
	*liveFrames = false
	*dumpFrames = false

	m := &countingEchoModel{}
	d := New(t, m, 80, 24)
	d.Type("hello")
	assert.Equal(t, int32(1), m.views.Load())
	assert.Contains(t, d.frames.latest(), "echo: hello")
}

func TestDriver_TypeReturnsWhenKeyQuitsProgram(t *testing.T) {
	d := New(t, &quitModel{}, 80, 24, WithTimeout(2*time.Second))
	d.Type("aqb")
}

func TestDriver_TypeTimesOutWhenIntermediateUpdateStalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		unblock := make(chan struct{})
		defer close(unblock)

		var sends int
		d := &Driver{
			tb: recordingTB{t},
			program: testProgram{send: func(tea.Msg) {
				sends++
				if sends > 1 {
					// Simulate Bubble Tea's Send blocking while an earlier key's Update stalls.
					<-unblock
				}
			}},
			frames:      &frameStore{},
			waitTimeout: time.Second,
			runDone:     make(chan struct{}),
		}
		require.PanicsWithValue(t,
			"tuitest: timed out after 1s waiting for Type(\"ab\") to be processed",
			func() { d.Type("ab") },
		)
	})
}

// shutdownModel records whether the harness released its resources, and
// whether the program had already stopped when it did.
type shutdownModel struct {
	echoModel

	shutdownCalls   int
	programWasDone  bool
	programDone     <-chan struct{}
	shutdownEntered chan struct{}
}

func (m *shutdownModel) Shutdown() {
	m.shutdownCalls++
	select {
	case <-m.programDone:
		m.programWasDone = true
	default:
	}
	close(m.shutdownEntered)
}

func TestDriver_CleanupShutsDownModelAfterProgramStops(t *testing.T) {
	m := &shutdownModel{shutdownEntered: make(chan struct{})}
	var d *Driver
	t.Run("driven", func(t *testing.T) {
		d = New(t, m, 80, 24)
		m.programDone = d.runDone
		d.Type("hi").Assert(Contains("echo: hi"))
	})

	// t.Run returns only after the subtest's cleanups ran.
	select {
	case <-m.shutdownEntered:
	default:
		t.Fatal("Shutdown was not called by the driver's cleanup")
	}
	if m.shutdownCalls != 1 {
		t.Fatalf("Shutdown called %d times, want 1", m.shutdownCalls)
	}
	if !m.programWasDone {
		t.Fatal("Shutdown ran before the program had stopped")
	}
}

func TestDriver_MouseHelpers(t *testing.T) {
	d := New(t, &echoModel{}, 80, 24)
	d.Type("target")

	x, y := d.MustFindText("target")
	if x != len("echo: ") || y != 0 {
		t.Fatalf("MustFindText returned (%d,%d), want (%d,0)", x, y, len("echo: "))
	}

	d.MoveMouseToText("target").WaitFor(Contains("moved"))
	d.ClickText("target").WaitFor(Contains("clicked"))
}

func TestDriver_ClipboardAssertions(t *testing.T) {
	d := New(t, &echoModel{}, 80, 24)
	d.clipboard.mu.Lock()
	d.clipboard.values = append(d.clipboard.values, "hello clipboard")
	d.clipboard.mu.Unlock()

	d.WaitForClipboard("clipboard").AssertClipboard(Contains("hello"))
}

func TestMatchers(t *testing.T) {
	t.Parallel()

	const frame = "the quick brown fox"
	cases := []struct {
		name string
		m    Matcher
		want bool
	}{
		{"contains hit", Contains("quick"), true},
		{"contains miss", Contains("slow"), false},
		{"containsAll hit", ContainsAll("quick", "fox"), true},
		{"containsAll miss", ContainsAll("quick", "cat"), false},
		{"absent hit", Absent("cat"), true},
		{"absent miss", Absent("fox"), false},
		{"matches hit", Matches("br[ow]+n"), true},
		{"matches miss", Matches("^fox"), false},
		{"not inverts", Not(Contains("cat")), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.m.match(frame); got != tc.want {
				t.Errorf("%s.match(%q) = %v, want %v", tc.m.describe(), frame, got, tc.want)
			}
		})
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestDebugFramesDump(t *testing.T) {
	origLive := *liveFrames
	origDump := *dumpFrames
	t.Cleanup(func() {
		*liveFrames = origLive
		*dumpFrames = origDump
	})
	*liveFrames = false
	*dumpFrames = true

	d := New(t, &echoModel{}, 80, 24)
	d.Type("x").WaitFor(Contains("later"))
	d.stop()

	sink, ok := d.sink.(*debugSink)
	require.True(t, ok)
	dir := sink.dumpDir
	assert.Equal(t, t.ArtifactDir(), filepath.Dir(dir))

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading frame dump dir: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("frame dump dir is empty")
	}

	last, err := os.ReadFile(filepath.Join(dir, entries[len(entries)-1].Name()))
	if err != nil {
		t.Fatalf("reading last frame: %v", err)
	}
	if !bytes.Contains(last, []byte("later")) {
		t.Fatalf("last dumped frame = %q, want to contain delayed text", last)
	}
}

func TestDebugLiveFrames(t *testing.T) {
	origLive := *liveFrames
	origDump := *dumpFrames
	liveMu.Lock()
	origWriter := liveWriter
	var out lockedBuffer
	liveWriter = &out
	liveMu.Unlock()
	t.Cleanup(func() {
		*liveFrames = origLive
		*dumpFrames = origDump
		liveMu.Lock()
		defer liveMu.Unlock()
		liveWriter = origWriter
	})
	*liveFrames = true
	*dumpFrames = false

	d := New(t, &echoModel{}, 80, 24)
	d.Type("hi")

	got := out.String()
	if !strings.Contains(got, "--- tuitest frame") {
		t.Fatalf("live output = %q, want frame header", got)
	}
	if !strings.Contains(got, "echo: hi") {
		t.Fatalf("live output = %q, want latest frame content", got)
	}
}

func TestDebugFrameDumpsAreIsolated(t *testing.T) {
	origLive := *liveFrames
	origDump := *dumpFrames
	t.Cleanup(func() {
		*liveFrames = origLive
		*dumpFrames = origDump
	})
	*liveFrames = false
	*dumpFrames = true

	otherArtifact := filepath.Join(t.ArtifactDir(), "other.txt")
	require.NoError(t, os.WriteFile(otherArtifact, []byte("keep"), 0o600))

	first, ok := newDebugSink(t).(*debugSink)
	require.True(t, ok)
	first.frame("first frame")
	require.NoError(t, first.err())

	second, ok := newDebugSink(t).(*debugSink)
	require.True(t, ok)
	second.frame("second frame")
	require.NoError(t, second.err())

	assert.NotEqual(t, first.dumpDir, second.dumpDir)
	for _, sink := range []*debugSink{first, second} {
		assert.Equal(t, t.ArtifactDir(), filepath.Dir(sink.dumpDir))
	}
	for path, want := range map[string]string{
		otherArtifact:                             "keep",
		filepath.Join(first.dumpDir, "0001.txt"):  "first frame",
		filepath.Join(second.dumpDir, "0001.txt"): "second frame",
	} {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, want, string(got))
	}
}

func TestAssertGolden_UpdateThenCompare(t *testing.T) {
	// Point the golden at this package's testdata dir (created on demand).
	orig := *updateGolden
	t.Cleanup(func() { *updateGolden = orig })

	name := "unit_golden"
	path := filepath.Join(goldenDir, name+".golden")
	t.Cleanup(func() { _ = os.Remove(path) })

	*updateGolden = true
	assertGolden(t, name, "frame-A")

	*updateGolden = false
	assertGolden(t, name, "frame-A") // matches → no failure
}
