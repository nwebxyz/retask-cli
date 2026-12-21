//go:build windows

package sandbox

import "os"

// handoffSupported: Windows has no execve, so a restart cannot keep the
// process (and with it the sessions' terminals). Sessions are not handed
// over; auto-upgrade keeps today's spawn-and-exit restart.
const handoffSupported = false

func writeHandoffFile(_ *handoffState) (f *os.File, err error) {
	return nil, errHandoffUnsupported
}

func execWithHandoff(_ *os.File, _ []*os.File) (err error) {
	return errHandoffUnsupported
}

func fdOpen(f *os.File) (open bool) { return f != nil }

// readHandoff never finds a hand-over on Windows: none is ever written.
func readHandoff(_ string) (resume *handoffResume, present bool, err error) {
	return nil, false, nil
}
