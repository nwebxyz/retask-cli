//go:build !windows

package sandbox

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	agentfleet "github.com/hoaitan/agentfleet"
	"golang.org/x/term"
)

// ptyExitDrainGrace is how long a PTY stays open after its agent exits, so
// the session can still read the agent's last output before the master is
// closed. Reads normally end sooner, on EIO, once the agent's side closes.
const ptyExitDrainGrace = 2 * time.Second

// ptyReadState tracks where the reader is, so a hand-over can tell when no
// output is in transit between the PTY and the session's writer.
type ptyReadState int

const (
	readIdle       ptyReadState = iota
	readInSyscall               // blocked in read(2): has consumed nothing yet
	readDelivering              // returned output the caller has not yet passed on
	readParked                  // paused: will never read again
)

// ptyAgent runs a session's agent in a PTY. It is agentfleet.PtyAgent plus
// what a hot-swap upgrade needs: its reads can be paused at a clean point,
// and its PTY master and pid are exposed so they can be passed to the next
// process across execve, where adoptPtyAgent picks them up.
type ptyAgent struct {
	cmd  *exec.Cmd // nil when adopted
	cfg  agentfleet.AgentConfig
	ptmx *os.File

	// adopted agents were started by a previous process image. When
	// alreadyExited, that process saw the agent exit (and reaped it), so there
	// is nothing left to wait for, only output to drain.
	adopted       bool
	alreadyExited bool

	mu      sync.Mutex
	proc    *os.Process
	procPid int
	paused  bool
	state   ptyReadState
	readSeq uint64
	exited  bool
	code    int
	closed  bool

	park chan struct{} // never closed: paused readers block on it for good
	done chan struct{}
	once sync.Once
}

func newPtyAgent(command []string, cfg agentfleet.AgentConfig) *ptyAgent {
	return &ptyAgent{
		cmd:  exec.Command(command[0], command[1:]...), //nolint:gosec
		cfg:  cfg,
		code: -1,
		park: make(chan struct{}),
		done: make(chan struct{}),
	}
}

// adoptPtyAgent wraps a PTY master and agent pid inherited from the previous
// process image. pid is still this process's child (execve keeps the pid), so
// its exit status can be collected. exited means the previous process already
// saw it exit.
func adoptPtyAgent(ptmx *os.File, pid int, exited bool) *ptyAgent {
	a := &ptyAgent{
		ptmx:          ptmx,
		adopted:       true,
		alreadyExited: exited,
		code:          -1,
		park:          make(chan struct{}),
		done:          make(chan struct{}),
	}
	if !exited {
		// FindProcess never fails on Unix. On Linux it holds a pidfd, so a later
		// Signal cannot reach an unrelated process that reused the pid.
		a.proc, _ = os.FindProcess(pid)
	}
	a.procPid = pid
	return a
}

// Start launches the agent, or, for an adopted agent, only starts watching
// for its exit: an adopted PTY is never resized or otherwise touched.
func (a *ptyAgent) Start(rows, cols int) error {
	if a.adopted {
		if a.alreadyExited {
			a.markExited(-1)
			return nil
		}
		go a.watch(func() int {
			st, err := a.proc.Wait()
			if err != nil {
				return -1 // already reaped by the previous image: exited, status unknown
			}
			return st.ExitCode()
		})
		return nil
	}

	ptmx, pts, err := pty.Open()
	if err != nil {
		return err
	}
	if err := pty.Setsize(ptmx, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)}); err != nil { //nolint:gosec
		_ = ptmx.Close()
		_ = pts.Close()
		return err
	}
	// Raw slave, exactly as agentfleet.PtyAgent sets it up.
	_, _ = term.MakeRaw(int(pts.Fd()))

	a.cmd.Stdin = pts
	a.cmd.Stdout = pts
	a.cmd.Stderr = pts
	if a.cfg.ReplaceEnv {
		// Never nil: a nil cmd.Env means "inherit the parent's env".
		a.cmd.Env = append([]string{}, a.cfg.Env...)
	} else if len(a.cfg.Env) > 0 {
		a.cmd.Env = append(os.Environ(), a.cfg.Env...)
	}
	a.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 1}

	if err := a.cmd.Start(); err != nil {
		_ = ptmx.Close()
		_ = pts.Close()
		return err
	}
	_ = pts.Close()

	a.mu.Lock()
	a.ptmx = ptmx
	a.proc = a.cmd.Process
	a.procPid = a.cmd.Process.Pid
	a.mu.Unlock()

	go a.watch(func() int {
		_ = a.cmd.Wait()
		if a.cmd.ProcessState == nil {
			return -1
		}
		return a.cmd.ProcessState.ExitCode()
	})
	return nil
}

// watch waits for the agent to exit and records it.
func (a *ptyAgent) watch(wait func() int) {
	a.markExited(wait())
}

// markExited records the exit. Unless paused, it reports Done and closes the
// PTY after the drain grace. While paused, the PTY and Done are left alone:
// the next process owns the PTY now and reports the exit itself.
func (a *ptyAgent) markExited(code int) {
	a.mu.Lock()
	a.exited = true
	a.code = code
	paused := a.paused
	a.mu.Unlock()
	if paused {
		return
	}
	a.once.Do(func() { close(a.done) })
	time.AfterFunc(ptyExitDrainGrace, a.closePTY)
}

// closePTY closes the master, unless a hand-over has paused the session in
// the meantime: then the fd is about to be passed on and must stay open.
func (a *ptyAgent) closePTY() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.paused || a.closed || a.ptmx == nil {
		return
	}
	a.closed = true
	_ = a.ptmx.Close()
}

func (a *ptyAgent) file() (f *os.File, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ptmx, a.ptmx != nil && !a.closed
}

func (a *ptyAgent) Write(p []byte) (int, error) {
	f, ok := a.file()
	if !ok {
		return 0, os.ErrClosed
	}
	return f.Write(p)
}

// Read reads agent output. Once paused it parks forever instead of reading,
// and an error that arrives while paused (the agent exited) also parks rather
// than ending the session: the next process reads the rest and reports it.
func (a *ptyAgent) Read(p []byte) (int, error) {
	a.mu.Lock()
	if a.paused {
		a.parkLocked()
	}
	if a.ptmx == nil || a.closed {
		a.state = readIdle
		a.mu.Unlock()
		return 0, os.ErrClosed
	}
	f := a.ptmx
	a.state = readInSyscall
	a.mu.Unlock()

	n, err := f.Read(p)

	a.mu.Lock()
	if n > 0 {
		a.readSeq++
		a.state = readDelivering
		a.mu.Unlock()
		return n, err
	}
	if err != nil && a.paused {
		a.parkLocked()
	}
	a.state = readIdle
	a.mu.Unlock()
	return n, err
}

// parkLocked marks the reader parked, releases a.mu and blocks forever.
func (a *ptyAgent) parkLocked() {
	a.state = readParked
	a.mu.Unlock()
	<-a.park
}

func (a *ptyAgent) Resize(rows, cols int) error {
	f, ok := a.file()
	if !ok {
		return os.ErrClosed
	}
	return pty.Setsize(f, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)}) //nolint:gosec
}

// Stop asks the agent to exit (SIGTERM, or SIGKILL if that cannot be sent).
// It does nothing once the agent has exited, so a reused pid is never hit.
func (a *ptyAgent) Stop() error {
	a.mu.Lock()
	proc, exited := a.proc, a.exited
	a.mu.Unlock()
	if proc == nil || exited {
		return nil
	}
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		return proc.Kill()
	}
	return nil
}

func (a *ptyAgent) Done() <-chan struct{} { return a.done }

func (a *ptyAgent) pauseReads() {
	a.mu.Lock()
	a.paused = true
	a.mu.Unlock()
}

func (a *ptyAgent) handoffReadiness() (readSeq uint64, ready bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.readSeq, a.state != readDelivering
}

func (a *ptyAgent) ptyFile() *os.File {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ptmx
}

func (a *ptyAgent) pid() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.procPid
}

func (a *ptyAgent) hasExited() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.exited
}

func (a *ptyAgent) exitCode() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.code
}

// newSessionAgent returns the agent for a new session and its hand-over view.
func newSessionAgent(command []string, cfg agentfleet.AgentConfig) (ag agentfleet.Agent, hp handoffPTY) {
	a := newPtyAgent(command, cfg)
	return a, a
}

// adoptSessionAgent wraps a PTY and pid inherited across a hand-over.
func adoptSessionAgent(ptmx *os.File, pid int, exited bool) (ag agentfleet.Agent, hp handoffPTY) {
	a := adoptPtyAgent(ptmx, pid, exited)
	return a, a
}
