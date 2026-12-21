//go:build !windows

package sandbox

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// handoffSupported: a Unix process can keep its pid and fds across execve.
const handoffSupported = true

// writeHandoffFile writes s to a 0600 temp file that is unlinked before
// anything is written to it, and returns the open file positioned at the
// start: the fd is the only way to reach the session tokens it holds, and it
// disappears with the last process that has it open.
func writeHandoffFile(s *handoffState) (f *os.File, err error) {
	f, err = os.CreateTemp("", "retask-handoff-*")
	if err != nil {
		return nil, fmt.Errorf("hand-over: create state file: %w", err)
	}
	if err := os.Remove(f.Name()); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("hand-over: unlink state file: %w", err)
	}
	if err := encodeHandoff(f, s); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("hand-over: write state: %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("hand-over: rewind state: %w", err)
	}
	return f, nil
}

// execWithHandoff replaces this process image with the (just-upgraded) binary,
// passing it state and the PTY masters. Go opens every fd close-on-exec;
// exactly these are made inheritable. The new image keeps this pid, so every
// agent stays its child. It returns only if the exec fails.
func execWithHandoff(state *os.File, ptys []*os.File) (err error) {
	path, argv, env, err := restartArgv()
	if err != nil {
		return err
	}
	files := append([]*os.File{state}, ptys...)
	for _, f := range files {
		if _, err := unix.FcntlInt(f.Fd(), unix.F_SETFD, 0); err != nil {
			restoreCloseOnExec(files)
			return fmt.Errorf("hand-over: make fd %d inheritable: %w", f.Fd(), err)
		}
	}
	env = append(withoutEnv(env, handoffEnv), handoffEnv+"="+strconv.Itoa(int(state.Fd())))
	if err := syscall.Exec(path, argv, env); err != nil { //nolint:gosec
		restoreCloseOnExec(files)
		return fmt.Errorf("hand-over: exec %s: %w", path, err)
	}
	return nil // unreached: a successful Exec never returns
}

func restoreCloseOnExec(files []*os.File) {
	for _, f := range files {
		syscall.CloseOnExec(int(f.Fd()))
	}
}

// readHandoff picks up a hand-over left by the previous process image.
// present reports whether one was announced at all. The variable is removed
// first, so it reaches neither session agents nor a later restart, and every
// inherited fd is made close-on-exec again at once, before anything can spawn
// a child that would inherit it.
//
// If the state cannot be read, the PTYs it named cannot be adopted; they are
// found by scanning for inherited terminals and closed (see
// closeInheritedTerminals), and err says why.
func readHandoff(sandboxID string) (resume *handoffResume, present bool, err error) {
	v, ok := os.LookupEnv(handoffEnv)
	if !ok {
		return nil, false, nil
	}
	_ = os.Unsetenv(handoffEnv)

	fd, perr := strconv.Atoi(v)
	if perr != nil || fd <= 2 {
		// Never treat stdin/stdout/stderr (or garbage) as the state.
		return nil, true, fmt.Errorf("hand-over: invalid %s=%q", handoffEnv, v)
	}
	if err := checkHandoffFD(fd); err != nil {
		// Not a hand-over (a stale or hand-set variable): leave the fd and
		// every inherited terminal alone, and start normally.
		return nil, true, fmt.Errorf("hand-over: %s=%d: %w", handoffEnv, fd, err)
	}
	syscall.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), "retask-handoff")
	defer f.Close() //nolint:errcheck

	state, err := decodeHandoff(f, sandboxID)
	if err != nil {
		closeInheritedTerminals()
		return nil, true, fmt.Errorf("hand-over: %w", err)
	}
	resume = &handoffResume{State: state, PTYs: make(map[string]*os.File, len(state.Sessions))}
	for _, s := range state.Sessions {
		if s.FD <= 2 {
			continue // never a PTY master; a corrupt entry must not grab stdio
		}
		syscall.CloseOnExec(s.FD)
		resume.PTYs[s.ID] = os.NewFile(uintptr(s.FD), "pty-"+s.ID)
	}
	return resume, true, nil
}

// fdOpen reports whether f still holds an open file descriptor.
func fdOpen(f *os.File) (open bool) {
	fd := f.Fd()
	if fd == ^uintptr(0) {
		return false // already closed
	}
	_, err := unix.FcntlInt(fd, unix.F_GETFD, 0)
	return err == nil
}

// checkHandoffFD reports whether fd can be a state file written by
// writeHandoffFile: a regular file of this user's with no name left on disk.
// Anything else (a pipe, a terminal, a file someone else could have prepared)
// is not read: reading a pipe could block startup forever.
func checkHandoffFD(fd int) (err error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return errors.New("not a regular file")
	case st.Nlink != 0:
		return errors.New("file still has a name on disk")
	case st.Uid != uint32(os.Getuid()): //nolint:gosec
		return errors.New("file owned by another user")
	}
	return nil
}

// closeInheritedTerminals closes every terminal fd above stderr and makes
// every other fd close-on-exec. It runs only when a hand-over was announced
// but its state could not be read: at that point in startup the only
// terminals this process holds beyond stdio are the PTY masters the previous
// image passed on, and with nobody to read them their agents could never
// finish, so they are closed (their agents get SIGHUP), as the design
// requires for an unreadable hand-over.
func closeInheritedTerminals() {
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		return
	}
	for _, e := range entries {
		fd, err := strconv.Atoi(e.Name())
		if err != nil || fd <= 2 {
			continue
		}
		if term.IsTerminal(fd) {
			_ = syscall.Close(fd)
			continue
		}
		syscall.CloseOnExec(fd)
	}
}
