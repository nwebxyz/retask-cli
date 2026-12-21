//go:build !windows

package sandbox

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/creack/pty"
	agentfleet "github.com/hoaitan/agentfleet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func testAgentConfig() agentfleet.AgentConfig {
	return agentfleet.AgentConfig{PTYCols: 80, PTYRows: 24}
}

// startTestPtyAgent spawns command under a ptyAgent and stops it on cleanup.
func startTestPtyAgent(t *testing.T, cfg agentfleet.AgentConfig, command ...string) *ptyAgent {
	t.Helper()
	a := newPtyAgent(command, cfg)
	require.NoError(t, a.Start(cfg.PTYRows, cfg.PTYCols))
	t.Cleanup(func() {
		_ = unix.Kill(a.pid(), unix.SIGKILL)
		_ = a.ptyFile().Close()
	})
	return a
}

// readUntil reads from r with synchronous Read calls until the accumulated
// output contains want, failing the test after timeout.
func readUntil(t *testing.T, r interface{ Read([]byte) (int, error) }, want string, timeout time.Duration) string {
	t.Helper()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			out.Write(buf[:n])
			if strings.Contains(out.String(), want) {
				done <- nil
				return
			}
			if err != nil {
				done <- err
				return
			}
		}
	}()
	select {
	case err := <-done:
		require.NoError(t, err, "read ended before %q; got %q", want, out.String())
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %q", want)
	}
	return out.String()
}

func waitClosed(t *testing.T, ch <-chan struct{}, timeout time.Duration, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("%s did not happen within %s", what, timeout)
	}
}

func TestPtyAgentRunsCommandAndReportsExit(t *testing.T) {
	a := startTestPtyAgent(t, testAgentConfig(), "sh", "-c", "echo hello; exit 3")

	readUntil(t, a, "hello", 3*time.Second)
	waitClosed(t, a.Done(), 3*time.Second, "exit")
	assert.Equal(t, 3, a.exitCode())
	assert.True(t, a.hasExited())
}

func TestPtyAgentReplaceEnv(t *testing.T) {
	cfg := testAgentConfig()
	cfg.Env = []string{"FOO=bar"}
	cfg.ReplaceEnv = true
	a := startTestPtyAgent(t, cfg, "sh", "-c", `echo "[$FOO][$HOME]"`)

	out := readUntil(t, a, "]", 3*time.Second)
	assert.Contains(t, out, "[bar][]", "ReplaceEnv must make Env the whole environment")
}

func TestPtyAgentPauseParksReader(t *testing.T) {
	a := startTestPtyAgent(t, testAgentConfig(), "cat")
	_, err := a.Write([]byte("a\n"))
	require.NoError(t, err)
	readUntil(t, a, "a", 3*time.Second)
	seqBefore, _ := a.handoffReadiness()

	a.pauseReads()
	returned := make(chan struct{})
	go func() {
		buf := make([]byte, 64)
		_, _ = a.Read(buf)
		close(returned)
	}()
	_, err = a.Write([]byte("b\n"))
	require.NoError(t, err)

	select {
	case <-returned:
		t.Fatal("a Read started after pauseReads must park, not consume the PTY")
	case <-time.After(300 * time.Millisecond):
	}
	seq, ready := a.handoffReadiness()
	assert.True(t, ready, "a parked reader is ready for the hand-over")
	assert.Equal(t, seqBefore, seq, "nothing may be read from the PTY once paused")
}

// A reader waiting for output when the pause comes parks without consuming
// anything: what the agent prints afterwards stays in the PTY, for the next
// process image to read. Consuming it here would lose it, since the snapshot
// of the session's buffered output may already be taken.
func TestPtyAgentWaitingReaderParksWithoutConsuming(t *testing.T) {
	a := startTestPtyAgent(t, testAgentConfig(), "cat")

	returned := make(chan struct{})
	go func() {
		buf := make([]byte, 64)
		_, _ = a.Read(buf)
		close(returned)
	}()
	time.Sleep(100 * time.Millisecond) // let the Read wait for output

	a.pauseReads()
	require.Eventually(t, func() bool {
		_, ready := a.handoffReadiness()
		return ready
	}, time.Second, 5*time.Millisecond, "a reader waiting for output must park at once")
	seq, _ := a.handoffReadiness()

	_, err := a.Write([]byte("c\n"))
	require.NoError(t, err)
	time.Sleep(200 * time.Millisecond)

	select {
	case <-returned:
		t.Fatal("a read must not return output that arrived after the pause")
	default:
	}
	seqAfter, _ := a.handoffReadiness()
	assert.Equal(t, seq, seqAfter, "no read may happen after the pause settled")
	assert.Contains(t, readFileUntil(t, a.ptyFile(), "c", 2*time.Second), "c",
		"the output must still be in the PTY for the next process")
}

// readFileUntil reads f directly (as the next process image would) until the
// output contains want or the timeout passes.
func readFileUntil(t *testing.T, f *os.File, want string, timeout time.Duration) (got string) {
	t.Helper()
	out := make(chan string, 1)
	go func() {
		var acc strings.Builder
		buf := make([]byte, 256)
		for !strings.Contains(acc.String(), want) {
			n, err := f.Read(buf)
			acc.Write(buf[:n])
			if err != nil {
				break
			}
		}
		out <- acc.String()
	}()
	select {
	case got = <-out:
		return got
	case <-time.After(timeout):
		t.Fatalf("timed out reading %q from the PTY", want)
		return ""
	}
}

func TestPtyAgentPausedExitKeepsPTYOpen(t *testing.T) {
	// The child prints nothing before exiting: on macOS a process that exits
	// with output nobody has read waits in exit until that output is drained,
	// which during a hand-over is the next process's first read.
	a := startTestPtyAgent(t, testAgentConfig(), "sh", "-c", "read x")

	a.pauseReads()
	_, err := a.Write([]byte("x\n"))
	require.NoError(t, err)

	require.Eventually(t, a.hasExited, 2*time.Second, 10*time.Millisecond, "the child should exit")
	select {
	case <-a.Done():
		t.Fatal("Done must stay open while paused: the next process reports the exit")
	case <-time.After(ptyExitDrainGrace + 200*time.Millisecond):
	}
	_, err = unix.FcntlInt(a.ptyFile().Fd(), unix.F_GETFD, 0)
	assert.NoError(t, err, "the PTY must stay open for the next process to drain")
}

func TestPtyAgentPauseSettlesUnderFlood(t *testing.T) {
	a := startTestPtyAgent(t, testAgentConfig(), "sh", "-c", "while :; do echo xxxxxxxxxxxxxxxxxxxxxxxx; done")

	var total atomic.Int64
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := a.Read(buf)
			total.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()
	require.Eventually(t, func() bool { return total.Load() > 0 }, 2*time.Second, 10*time.Millisecond)

	a.pauseReads()
	require.Eventually(t, func() bool {
		_, ready := a.handoffReadiness()
		return ready
	}, 500*time.Millisecond, 5*time.Millisecond, "the pause must settle even while the agent floods output")

	seq, _ := a.handoffReadiness()
	n := total.Load()
	time.Sleep(200 * time.Millisecond)
	seqAfter, _ := a.handoffReadiness()
	assert.Equal(t, seq, seqAfter, "no read may complete after the pause settled")
	assert.Equal(t, n, total.Load(), "no byte may be consumed after the pause settled")
}

func TestAdoptedPtyAgentReadsAndSeesExit(t *testing.T) {
	cmd := exec.Command("sh", "-c", "echo adopted; sleep 0.2; exit 5")
	ptmx, err := pty.Start(cmd)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	before, err := pty.GetsizeFull(ptmx)
	require.NoError(t, err)

	a := adoptPtyAgent(ptmx, cmd.Process.Pid, false)
	require.NoError(t, a.Start(1, 1))
	after, err := pty.GetsizeFull(ptmx)
	require.NoError(t, err)
	assert.Equal(t, before, after, "adopting must never resize the PTY")

	readUntil(t, a, "adopted", 3*time.Second)
	waitClosed(t, a.Done(), 3*time.Second, "exit of the adopted child")
	assert.Equal(t, 5, a.exitCode(), "the adopted child's exit status must be collected")
}

func TestAdoptedPtyAgentDrainsOutputOfExitedChild(t *testing.T) {
	cmd := exec.Command("sh", "-c", "echo last words")
	ptmx, err := pty.Start(cmd)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	time.Sleep(300 * time.Millisecond) // the child exits before adoption

	a := adoptPtyAgent(ptmx, cmd.Process.Pid, false)
	require.NoError(t, a.Start(0, 0))
	readUntil(t, a, "last words", 3*time.Second)
	waitClosed(t, a.Done(), 3*time.Second, "exit")
}
