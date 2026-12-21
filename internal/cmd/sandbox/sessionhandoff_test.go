//go:build !windows

package sandbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/creack/pty"
	agentfleet "github.com/hoaitan/agentfleet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeHandoffPTY stands in for a session terminal in hand-over tests.
type fakeHandoffPTY struct {
	mu      sync.Mutex
	paused  bool
	seq     uint64
	ready   bool
	file    *os.File
	procPid int
	exited  bool
}

func (f *fakeHandoffPTY) pauseReads() { f.mu.Lock(); f.paused = true; f.mu.Unlock() }
func (f *fakeHandoffPTY) handoffReadiness() (uint64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seq, f.ready
}
func (f *fakeHandoffPTY) ptyFile() *os.File { return f.file }
func (f *fakeHandoffPTY) pid() int          { return f.procPid }
func (f *fakeHandoffPTY) hasExited() bool   { return f.exited }
func (f *fakeHandoffPTY) exitCode() int     { return -1 }
func (f *fakeHandoffPTY) isPaused() bool    { f.mu.Lock(); defer f.mu.Unlock(); return f.paused }

func newFakeHandoffPTY(t *testing.T) *fakeHandoffPTY {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "pty")
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	return &fakeHandoffPTY{file: f, procPid: 4242, seq: 7, ready: true}
}

// newHandoffTestManager is a SessionManager with a real fleet (no attach
// socket or log file) and fast reconnects.
func newHandoffTestManager(dial wsDialer) *SessionManager {
	cfg := sessionFleetConfig(5)
	cfg.Fleet.SocketDir = ""
	cfg.Fleet.LogDir = ""
	sm := newSessionManager("sb-1", "ws://test", agentfleet.NewFleet(cfg.Fleet), cfg.Fleet, cfg.Agent,
		nil, "ws-1", "Mac", "", "", nil, true, 1024)
	sm.dial = dial
	sm.reconnectInitial = time.Millisecond
	sm.reconnectMax = time.Millisecond
	return sm
}

func TestSessionsStartingReportsInFlightCreate(t *testing.T) {
	sm := newReconnectTestManager(nil)
	assert.False(t, sm.sessionsStarting())
	sm.creating["s"] = struct{}{}
	assert.True(t, sm.sessionsStarting())
}

func TestSessionWriterSnapshotDoesNotDrain(t *testing.T) {
	w := newSessionWriter(context.Background(), nil, 1024)
	_, _ = w.Write([]byte("abc"))

	assert.Equal(t, []byte("abc"), w.snapshot())
	assert.Equal(t, 3, w.buffered(), "a snapshot must leave the backlog for a retry")
}

func TestHandoffSnapshotCollectsSessionState(t *testing.T) {
	sm := newReconnectTestManager(nil)
	fp := newFakeHandoffPTY(t)
	w := newSessionWriter(context.Background(), nil, 1024)
	_, _ = w.Write([]byte("abc"))
	e := newSessionEntry(nil, w, nil, "tok", 120, 40)
	e.pty, e.name, e.command = fp, "n", "claude"
	e.startedAt = time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	sm.sessions["s"] = e
	sm.sessions["no-pty"] = newSessionEntry(nil, newSessionWriter(context.Background(), nil, 0), nil, "t", 0, 0)

	sessions, ptys, seqs, ready := sm.handoffSnapshot()

	require.Len(t, sessions, 1, "a session with no hand-over terminal is skipped")
	assert.Equal(t, handoffSession{
		ID: "s", Name: "n", Command: "claude", Token: "tok", Cols: 120, Rows: 40,
		Pid: 4242, FD: int(fp.file.Fd()), StartedAt: e.startedAt, Buffered: []byte("abc"),
	}, sessions[0])
	assert.Equal(t, []*os.File{fp.file}, ptys)
	assert.Equal(t, uint64(7), seqs["s"])
	assert.True(t, ready)
}

func TestHandoffSnapshotNotReadyWhileDelivering(t *testing.T) {
	sm := newReconnectTestManager(nil)
	fp := newFakeHandoffPTY(t)
	fp.ready = false
	e := newTestEntry(nil)
	e.pty = fp
	sm.sessions["s"] = e

	_, _, _, ready := sm.handoffSnapshot()
	assert.False(t, ready, "output on its way to the writer would be missing from the snapshot")
}

func TestHandoffUnchangedDetectsNewReads(t *testing.T) {
	sm := newReconnectTestManager(nil)
	fp := newFakeHandoffPTY(t)
	e := newTestEntry(nil)
	e.pty = fp
	sm.sessions["s"] = e

	_, _, seqs, _ := sm.handoffSnapshot()
	assert.True(t, sm.handoffUnchanged(seqs))
	fp.mu.Lock()
	fp.seq = 8
	fp.mu.Unlock()
	assert.False(t, sm.handoffUnchanged(seqs), "a read since the snapshot means the snapshot is stale")
}

// laneServer is a test session-lane endpoint that records the output frames
// it receives and how the lane was closed.
type laneServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	output strings.Builder
	status websocket.StatusCode
	closed chan struct{}
}

func newLaneServer(t *testing.T) *laneServer {
	t.Helper()
	ls := &laneServer{closed: make(chan struct{}), status: -2}
	ls.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		for {
			_, raw, err := c.Read(context.Background())
			if err != nil {
				ls.mu.Lock()
				ls.status = websocket.CloseStatus(err)
				ls.mu.Unlock()
				close(ls.closed)
				return
			}
			var msg struct{ Type, Data string }
			if json.Unmarshal(raw, &msg) == nil && msg.Type == "data" {
				b, _ := base64.StdEncoding.DecodeString(msg.Data)
				ls.mu.Lock()
				ls.output.Write(b)
				ls.mu.Unlock()
			}
		}
	}))
	t.Cleanup(ls.srv.Close)
	return ls
}

func (ls *laneServer) url() string { return "ws" + strings.TrimPrefix(ls.srv.URL, "http") }

func (ls *laneServer) dial(ctx context.Context, _ string) (*websocket.Conn, error) {
	c, _, err := websocket.Dial(ctx, ls.url(), nil)
	return c, err
}

func TestPauseForHandoffDropsLaneWithoutNormalClosure(t *testing.T) {
	ls := newLaneServer(t)
	conn, err := ls.dial(context.Background(), "")
	require.NoError(t, err)
	sm := newReconnectTestManager(nil)
	fp := newFakeHandoffPTY(t)
	e := newSessionEntry(nil, newSessionWriter(context.Background(), conn, 1024), conn, "tok", 0, 0)
	e.pty = fp
	sm.sessions["s"] = e

	sm.pauseForHandoff(100 * time.Millisecond)

	assert.True(t, fp.isPaused(), "the terminal must stop being read")
	assert.Nil(t, e.currentConn(), "the lane must be detached")
	select {
	case <-ls.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the lane was not dropped")
	}
	ls.mu.Lock()
	defer ls.mu.Unlock()
	assert.NotEqual(t, websocket.StatusNormalClosure, ls.status,
		"code 1000 tells the relay the PTY exited and ends the session for good")
}

func TestAdoptRegistersSessionsForReattach(t *testing.T) {
	cmd := exec.Command("cat")
	ptmx, err := pty.Start(cmd)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	var mu sync.Mutex
	var dialed []string
	sm := newHandoffTestManager(func(_ context.Context, url string) (*websocket.Conn, error) {
		mu.Lock()
		dialed = append(dialed, url)
		mu.Unlock()
		return nil, errors.New("no relay in this test")
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sm.adopt(ctx, &handoffResume{
		State: &handoffState{Sessions: []handoffSession{{
			ID: "s-adopt", Token: "tok-a", Cols: 80, Rows: 24, Pid: cmd.Process.Pid,
			FD: int(ptmx.Fd()), Buffered: []byte("xyz"),
		}}},
		PTYs: map[string]*os.File{"s-adopt": ptmx},
	})

	require.True(t, sm.Reattach(ctx, "s-adopt", 0, 0), "an adopted session is running here, not gone")
	mu.Lock()
	require.NotEmpty(t, dialed)
	assert.Contains(t, dialed[0], "token=tok-a", "re-dial with the token carried over")
	mu.Unlock()
	sm.mu.Lock()
	e := sm.sessions["s-adopt"]
	sm.mu.Unlock()
	require.NotNil(t, e)
	assert.True(t, e.adopted)
	assert.Equal(t, 3, e.writer.buffered(), "carried-over output waits for the lane")
}

func TestAdoptedExitedSessionFlushesThenClosesNormally(t *testing.T) {
	cmd := exec.Command("sh", "-c", "echo tail")
	ptmx, err := pty.Start(cmd)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	ls := newLaneServer(t)
	sm := newHandoffTestManager(ls.dial)
	sm.reconnectInitial = time.Hour // only the relay's reconnect_session (Reattach) dials
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sm.adopt(ctx, &handoffResume{
		State: &handoffState{Sessions: []handoffSession{{
			ID: "s-exit", Token: "tok", Pid: cmd.Process.Pid, FD: int(ptmx.Fd()),
			Exited: true, Buffered: []byte("final words "),
		}}},
		PTYs: map[string]*os.File{"s-exit": ptmx},
	})
	require.True(t, sm.Reattach(ctx, "s-exit", 0, 0))

	select {
	case <-ls.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the lane was never closed")
	}
	ls.mu.Lock()
	assert.Contains(t, ls.output.String(), "final words", "output carried over must reach the relay")
	assert.Contains(t, ls.output.String(), "tail", "output left in the PTY must reach the relay")
	assert.Equal(t, websocket.StatusNormalClosure, ls.status, "the session ends as a normal exit, not session_gone")
	ls.mu.Unlock()
	assert.Eventually(t, func() bool { return !sm.isActive("s-exit") }, 2*time.Second, 10*time.Millisecond)
}

func TestAdoptedExitedSessionReapsAfterFinalLaneWait(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 0")
	ptmx, err := pty.Start(cmd)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	sm := newHandoffTestManager(func(context.Context, string) (*websocket.Conn, error) {
		return nil, errors.New("relay unreachable")
	})
	sm.finalLaneWait = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sm.adopt(ctx, &handoffResume{
		State: &handoffState{Sessions: []handoffSession{{ID: "s-gone", Token: "tok", Pid: cmd.Process.Pid, FD: int(ptmx.Fd()), Exited: true}}},
		PTYs:  map[string]*os.File{"s-gone": ptmx},
	})

	assert.Eventually(t, func() bool { return !sm.isActive("s-gone") }, 5*time.Second, 10*time.Millisecond,
		"with no lane to flush to, the session is reaped after the wait")
}

// An adopted session whose agent exited keeps its entry while it waits for a
// lane, but its PTY is closed after the drain grace. Handing over its dead fd
// would make the exec fail and take every other agent down with it.
func TestHandoffSnapshotSkipsClosedPTY(t *testing.T) {
	sm := newReconnectTestManager(nil)
	fp := newFakeHandoffPTY(t)
	require.NoError(t, fp.file.Close())
	e := newTestEntry(nil)
	e.pty = fp
	sm.sessions["s-dead"] = e

	sessions, ptys, seqs, ready := sm.handoffSnapshot()
	assert.Empty(t, sessions)
	assert.Empty(t, ptys)
	assert.NotContains(t, seqs, "s-dead")
	assert.True(t, ready)
}

// handOverProbe runs handOver with the state write and the exec faked.
type handOverProbe struct {
	sm        *SessionManager
	writes    int
	execs     []handoffState
	execErrs  []error // returned by successive execs; then errExecStop
	rollbacks int
}

var errExecStop = errors.New("exec faked out")

func newHandOverProbe(t *testing.T) *handOverProbe {
	t.Helper()
	p := &handOverProbe{sm: newReconnectTestManager(nil)}
	fp := newFakeHandoffPTY(t)
	w := newSessionWriter(context.Background(), nil, 1024)
	_, _ = w.Write([]byte("scrollback"))
	e := newSessionEntry(nil, w, nil, "tok", 80, 24)
	e.pty = fp
	p.sm.sessions["s"] = e

	savedWrite, savedExec := writeHandoffState, execHandoff
	t.Cleanup(func() { writeHandoffState, execHandoff = savedWrite, savedExec })
	execHandoff = func(f *os.File, _ []*os.File) error {
		st, err := decodeHandoff(f, "sb-1")
		require.NoError(t, err)
		_, _ = f.Seek(0, 0) // a retried exec hands over the same file
		p.execs = append(p.execs, *st)
		if len(p.execErrs) >= len(p.execs) {
			return p.execErrs[len(p.execs)-1]
		}
		return errExecStop
	}
	return p
}

func (p *handOverProbe) run(rollback func() error) error {
	return handOver(p.sm, handoffState{Format: handoffFormat, SandboxID: "sb-1"}, rollback, nil)
}

func TestHandOverRetriesWithoutBuffersWhenWriteFails(t *testing.T) {
	p := newHandOverProbe(t)
	writeHandoffState = func(s *handoffState) (*os.File, error) {
		p.writes++
		for _, sess := range s.Sessions {
			if len(sess.Buffered) > 0 {
				return nil, errors.New("no space left on device")
			}
		}
		return writeHandoffFile(s)
	}

	assert.ErrorIs(t, p.run(nil), errExecStop)
	require.Len(t, p.execs, 1, "a full disk must cost the scrollback, not the agents")
	require.Len(t, p.execs[0].Sessions, 1)
	assert.Empty(t, p.execs[0].Sessions[0].Buffered)
	assert.Equal(t, "tok", p.execs[0].Sessions[0].Token)
}

func TestHandOverRollsBackAndExecsOldBinaryWhenExecFails(t *testing.T) {
	p := newHandOverProbe(t)
	p.execErrs = []error{errors.New("exec format error")}
	rollback := func() error { p.rollbacks++; return nil }

	assert.ErrorIs(t, p.run(rollback), errExecStop)
	assert.Equal(t, 1, p.rollbacks, "put the running version back in place")
	require.Len(t, p.execs, 2, "then hand the sessions to it instead")
	assert.Equal(t, p.execs[0].Sessions, p.execs[1].Sessions)
}

func TestHandOverGivesUpWhenRollbackFails(t *testing.T) {
	p := newHandOverProbe(t)
	execErr := errors.New("exec format error")
	p.execErrs = []error{execErr}

	err := p.run(func() error { return errors.New("rename failed") })
	assert.ErrorIs(t, err, execErr)
	assert.Len(t, p.execs, 1, "never exec a binary that may be half rolled back")
}

func TestFreezeStartsFailsWhileSessionCreating(t *testing.T) {
	sm := newReconnectTestManager(nil)
	sm.creating["s"] = struct{}{}
	assert.False(t, sm.freezeStarts(), "a half-created session can be neither handed over nor stopped cleanly")
	delete(sm.creating, "s")
	assert.True(t, sm.freezeStarts())
}

// countingDial counts session-lane dials and fails them, ending any create().
func countingDial() (dial wsDialer, count func() int) {
	var mu sync.Mutex
	n := 0
	dial = func(context.Context, string) (*websocket.Conn, error) {
		mu.Lock()
		n++
		mu.Unlock()
		return nil, errors.New("no relay in this test")
	}
	return dial, func() int { mu.Lock(); defer mu.Unlock(); return n }
}

func TestStartWhileFrozenWaitsForThaw(t *testing.T) {
	dial, dials := countingDial()
	sm := newReconnectTestManager(dial)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.True(t, sm.freezeStarts())

	sm.Start(ctx, "s-new", "tok", "n", nil, "", "", 80, 24)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 0, dials(), "no session may start while an upgrade is under way")
	assert.False(t, sm.sessionsStarting(), "a held-back session is not mid-creation")

	sm.thawStarts()
	assert.Eventually(t, func() bool { return dials() > 0 }, 2*time.Second, 5*time.Millisecond,
		"once the upgrade is called off, the held-back session starts")
}

func TestStartWhileFrozenIsLeftToTheRelayOnRestart(t *testing.T) {
	dial, dials := countingDial()
	sm := newReconnectTestManager(dial)
	ctx, cancel := context.WithCancel(context.Background())
	require.True(t, sm.freezeStarts())

	sm.Start(ctx, "s-new", "tok", "n", nil, "", "", 80, 24)
	cancel() // connect winds down for the restart
	sm.thawStarts()
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 0, dials(), "the relay re-sends new_session to the new process (it never established)")
}
