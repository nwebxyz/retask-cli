//go:build !windows

package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	agentfleet "github.com/hoaitan/agentfleet"
	"golang.org/x/sys/unix"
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
	readWaiting                 // in poll(2), waiting for output: consumes nothing, wakes on a pause
	readInSyscall               // in read(2), entered only once output was there: about to consume it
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
	// readDone: Read returned a final error; the reader will not be back.
	readDone bool

	// The wake pipe interrupts a reader waiting in poll(2) when the session
	// is paused or its PTY closed. read(2) itself is only entered once poll
	// reports output, so it never blocks: that is what lets a pause stop all
	// reading at a known point. (Read deadlines cannot: pty.Setsize puts the
	// master in blocking mode, which disables them.) nil if the pipe could
	// not be created; reads then block in read(2) as agentfleet's do.
	wakeR, wakeW *os.File
	wakeFD       int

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
	a.openWakePipe()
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

// openWakePipe creates the pipe that interrupts a waiting reader. On
// failure (out of fds) reads fall back to blocking in read(2).
func (a *ptyAgent) openWakePipe() {
	r, w, err := os.Pipe() // close-on-exec, like every fd Go opens
	if err != nil {
		return
	}
	a.mu.Lock()
	a.wakeR, a.wakeW, a.wakeFD = r, w, int(r.Fd())
	a.mu.Unlock()
}

// wake interrupts a reader waiting in poll(2). Writing to a pipe the reader
// already closed fails harmlessly.
func (a *ptyAgent) wake() {
	a.mu.Lock()
	w := a.wakeW
	a.mu.Unlock()
	if w != nil {
		_, _ = w.Write([]byte{0})
	}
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
	if a.paused || a.closed || a.ptmx == nil {
		a.mu.Unlock()
		return
	}
	a.closed = true
	// A reader waiting in poll holds the fd (see waitReadable), so it is
	// really closed only once that reader has been woken and let go.
	_ = a.ptmx.Close()
	a.mu.Unlock()
	a.wake()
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
//
// It waits for output in poll(2) and enters read(2) only once output is
// there, re-checking for a pause in between; so after pauseReads no read can
// start, and one already started returns at once with output that was already
// there. Output the agent prints after the pause stays in the PTY.
func (a *ptyAgent) Read(p []byte) (int, error) {
	a.mu.Lock()
	if a.paused {
		a.parkLocked()
	}
	if a.ptmx == nil || a.closed || a.readDone {
		a.state = readIdle
		a.mu.Unlock()
		return 0, os.ErrClosed
	}
	f := a.ptmx
	if a.wakeR != nil {
		a.state = readWaiting
		a.mu.Unlock()
		if err := a.waitReadable(f); err != nil {
			return a.finishRead(0, err)
		}
		a.mu.Lock()
		if a.paused {
			a.parkLocked() // woken by the pause, or output came with it: leave it in the PTY
		}
		if a.closed {
			a.state = readIdle
			a.mu.Unlock()
			return a.finishRead(0, os.ErrClosed)
		}
	}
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
	return a.finishRead(n, err)
}

// finishRead passes a read's result on; after a final error it releases the
// wake pipe, since the reader will not be back.
func (a *ptyAgent) finishRead(n int, err error) (int, error) {
	if err == nil {
		return n, nil
	}
	a.mu.Lock()
	a.readDone = true
	r, w := a.wakeR, a.wakeW
	a.wakeR, a.wakeW = nil, nil
	a.mu.Unlock()
	if r != nil {
		_ = r.Close()
		_ = w.Close()
	}
	return n, err
}

// waitReadable waits in poll(2) until the PTY has output (or hung up) or the
// wake pipe is written. It polls through SyscallConn, which holds the PTY fd
// for the duration, so a concurrent Close cannot free the fd number for reuse
// while poll still watches it.
func (a *ptyAgent) waitReadable(f *os.File) (err error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	a.mu.Lock()
	wfd := int32(a.wakeFD) //nolint:gosec
	a.mu.Unlock()
	var perr error
	err = rc.Read(func(fd uintptr) bool {
		fds := []unix.PollFd{
			{Fd: int32(fd), Events: unix.POLLIN}, //nolint:gosec
			{Fd: wfd, Events: unix.POLLIN},
		}
		for {
			_, perr = unix.Poll(fds, -1)
			if !errors.Is(perr, unix.EINTR) {
				return true
			}
		}
	})
	if err != nil {
		return err
	}
	return perr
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
	a.wake()
}

// handoffReadiness: ready once no read can consume output any more, i.e. the
// session is paused and its reader is parked, waiting in poll (it parks as it
// wakes), or not reading at all. A read already in read(2), or output not yet
// passed on, means not yet.
func (a *ptyAgent) handoffReadiness() (readSeq uint64, ready bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch a.state {
	case readParked, readWaiting, readIdle:
		return a.readSeq, a.paused
	default:
		return a.readSeq, false
	}
}

// ptyFile returns the PTY master, or nil once it is closed.
func (a *ptyAgent) ptyFile() *os.File {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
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
