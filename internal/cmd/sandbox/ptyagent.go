package sandbox

import "os"

// handoffPTY is what a hot-swap hand-over needs from a session's terminal:
// stop consuming its output at a clean point, then pass the PTY master and the
// agent's pid to the next process. Sessions whose terminal cannot be handed
// over (Windows) have a nil handoffPTY.
type handoffPTY interface {
	// pauseReads stops the session from consuming any more PTY output. A read
	// already waiting in the kernel still delivers what it gets; every later
	// read parks forever, leaving the output in the PTY for the next process.
	pauseReads()
	// handoffReadiness reports how many reads have returned output so far, and
	// whether no output is currently on its way from a read to the session's
	// writer. A hand-over may only snapshot the writer's buffer when ready.
	handoffReadiness() (readSeq uint64, ready bool)
	// ptyFile is the PTY master, kept open for the next process.
	ptyFile() *os.File
	// pid is the agent's process id.
	pid() int
	// hasExited reports whether the agent process has exited.
	hasExited() bool
	// exitCode is the agent's exit status, or -1 when unknown.
	exitCode() int
}
