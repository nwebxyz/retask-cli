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
