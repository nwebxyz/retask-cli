//go:build !windows

package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	agentfleet "github.com/hoaitan/agentfleet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func writeScript(t *testing.T, body string) (path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "retask")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	return path
}

func TestPreflightHandoffRunsCheckCommand(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	t.Setenv(handoffEnv, "7") // a stale value must not reach the new binary
	exe := writeScript(t, `echo "$@" > `+argsFile+`
if [ -n "${`+handoffEnv+`+x}" ]; then exit 9; fi
exit 0`)

	connectArgs := []string{"--profile", "dev", "sandbox", "connect", "sb-1", "--mode", "headless"}
	require.NoError(t, preflightHandoff(context.Background(), exe, connectArgs))
	got, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	assert.Equal(t, "sandbox handoff-check --format 1 -- --profile dev sandbox connect sb-1 --mode headless\n", string(got),
		"the new binary must check the exact command line it will be started with")
}

func TestPreflightHandoffFailsOnNonZeroExit(t *testing.T) {
	exe := writeScript(t, "exit 3")
	assert.Error(t, preflightHandoff(context.Background(), exe, nil))
}

func TestPreflightHandoffTimesOut(t *testing.T) {
	exe := writeScript(t, "sleep 5")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	assert.Error(t, preflightHandoff(ctx, exe, nil))
	assert.Less(t, time.Since(start), 2*time.Second, "a hung new binary must not stall the upgrade")
}

func TestWriteHandoffFileLeavesNothingOnDisk(t *testing.T) {
	in := sampleHandoffState()
	f, err := writeHandoffFile(in)
	require.NoError(t, err)
	defer f.Close()

	_, statErr := os.Stat(f.Name())
	assert.True(t, os.IsNotExist(statErr), "the state holds session tokens: no path to it may remain")
	out, err := decodeHandoff(f, "sb-1")
	require.NoError(t, err)
	assert.Equal(t, in, out)
}

func TestReadHandoffRejectsStdioAndGarbage(t *testing.T) {
	for _, v := range []string{"1", "abc", "-5"} {
		t.Setenv(handoffEnv, v)
		resume, present, err := readHandoff("sb-1")
		assert.True(t, present, "v=%q", v)
		assert.Error(t, err, "v=%q", v)
		assert.Nil(t, resume, "v=%q", v)
		_, ferr := unix.FcntlInt(1, unix.F_GETFD, 0)
		assert.NoError(t, ferr, "stdout must never be closed (v=%q)", v)
	}
}

// unlinkedFileWith returns an open, already-unlinked temp file holding
// content, positioned at the start: what writeHandoffFile produces.
func unlinkedFileWith(t *testing.T, content []byte) (f *os.File) {
	t.Helper()
	f, err := os.CreateTemp("", "handoff-test-*")
	require.NoError(t, err)
	require.NoError(t, os.Remove(f.Name()))
	_, err = f.Write(content)
	require.NoError(t, err)
	_, err = f.Seek(0, 0)
	require.NoError(t, err)
	return f
}

// A stale or hand-set variable can name any fd this process inherited. Only
// an unlinked regular file of our own can be a hand-over; anything else is
// left alone: not read (a pipe would block startup forever), not closed, and
// no inherited terminal is closed on its account.
func TestReadHandoffIgnoresFdThatIsNotAStateFile(t *testing.T) {
	ptmx, pts, err := pty.Open() // an inherited terminal above stderr
	require.NoError(t, err)
	defer ptmx.Close()
	defer pts.Close()

	r, w, err := os.Pipe() // nothing will ever be written to it
	require.NoError(t, err)
	defer r.Close()
	defer w.Close()

	linked, err := os.CreateTemp(t.TempDir(), "state")
	require.NoError(t, err)
	defer linked.Close()
	require.NoError(t, encodeHandoff(linked, sampleHandoffState()))
	_, err = linked.Seek(0, 0)
	require.NoError(t, err)

	for name, f := range map[string]*os.File{"pipe": r, "linked file": linked} {
		t.Setenv(handoffEnv, strconv.Itoa(int(f.Fd())))
		type result struct {
			present bool
			err     error
		}
		done := make(chan result, 1)
		go func() {
			_, present, err := readHandoff("sb-1")
			done <- result{present, err}
		}()
		select {
		case res := <-done:
			assert.True(t, res.present, name)
			assert.Error(t, res.err, name)
		case <-time.After(2 * time.Second):
			_ = w.Close() // unblock the stuck reader
			t.Fatalf("%s: readHandoff blocked reading an fd that is not a state file", name)
		}
		_, ferr := unix.FcntlInt(f.Fd(), unix.F_GETFD, 0)
		assert.NoError(t, ferr, "%s: an fd that is not ours must not be closed", name)
		_, terr := unix.FcntlInt(ptmx.Fd(), unix.F_GETFD, 0)
		assert.NoError(t, terr, "%s: no inherited terminal may be closed on its account", name)
	}
}

func TestReadHandoffUnsetsEnv(t *testing.T) {
	t.Setenv(handoffEnv, "abc")
	_, _, _ = readHandoff("sb-1")
	_, still := os.LookupEnv(handoffEnv)
	assert.False(t, still, "the variable must not reach session agents or a later restart")
}

func TestReadHandoffRestoresCloseOnExec(t *testing.T) {
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	ptyFD := int(w.Fd())
	_, err = unix.FcntlInt(uintptr(ptyFD), unix.F_SETFD, 0)
	require.NoError(t, err)

	in := &handoffState{Format: handoffFormat, SandboxID: "sb-1", Sessions: []handoffSession{{ID: "s", FD: ptyFD, Pid: 1}}}
	f, err := writeHandoffFile(in)
	require.NoError(t, err)
	_, err = unix.FcntlInt(f.Fd(), unix.F_SETFD, 0)
	require.NoError(t, err)
	t.Setenv(handoffEnv, strconv.Itoa(int(f.Fd())))

	resume, present, err := readHandoff("sb-1")
	require.NoError(t, err)
	require.True(t, present)
	require.NotNil(t, resume.PTYs["s"])
	flags, err := unix.FcntlInt(uintptr(ptyFD), unix.F_GETFD, 0)
	require.NoError(t, err)
	assert.NotZero(t, flags&unix.FD_CLOEXEC, "an adopted PTY must not leak into agents spawned later")
}

// --- across a real execve -------------------------------------------------

const handoffPhaseEnv = "RETASK_TEST_HANDOFF_PHASE"

type handoffHelperResult struct {
	Pid      int    `json:"pid"`
	Output   string `json:"output"`
	ExitCode int    `json:"exit_code"`
	// badstate phase
	PTYClosed  bool `json:"pty_closed"`
	PipeClosed bool `json:"pipe_closed"`
}

// runHandoffHelper re-runs this test binary as a helper process in phase and
// returns its stdout lines.
func runHandoffHelper(t *testing.T, phase string) (lines []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHandoffHelperProcess$") //nolint:gosec
	cmd.Env = append(os.Environ(), handoffPhaseEnv+"="+phase)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "helper failed: %s\n%s", out, stderr.String())
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	return lines
}

func helperResult(t *testing.T, lines []string) (res handoffHelperResult) {
	t.Helper()
	for _, l := range lines {
		if strings.HasPrefix(l, "{") {
			require.NoError(t, json.Unmarshal([]byte(l), &res))
			return res
		}
	}
	t.Fatalf("helper printed no result: %q", lines)
	return res
}

func TestHandoffAcrossExecKeepsAgentRunning(t *testing.T) {
	lines := runHandoffHelper(t, "1")

	var phase1Pid int
	for _, l := range lines {
		if v, ok := strings.CutPrefix(l, "pid="); ok {
			phase1Pid, _ = strconv.Atoi(v)
		}
	}
	res := helperResult(t, lines)

	assert.NotZero(t, phase1Pid)
	assert.Equal(t, phase1Pid, res.Pid, "execve must keep the pid: the agent stays our child")

	var counter []string
	for _, l := range strings.Split(res.Output, "\n") {
		if strings.HasPrefix(l, "n") {
			counter = append(counter, l)
		}
	}
	want := make([]string, 300)
	for i := range want {
		want[i] = fmt.Sprintf("n%d", i)
	}
	assert.Equal(t, want, counter, "the agent's output must continue across the exec with no gap or repeat")
	assert.Contains(t, res.Output, "got:hello", "input must still reach the adopted agent")
	assert.Equal(t, 7, res.ExitCode, "the new image must collect the adopted agent's exit status")
}

func TestReadHandoffClosesInheritedTerminalsOnBadState(t *testing.T) {
	res := helperResult(t, runHandoffHelper(t, "badstate"))
	assert.True(t, res.PTYClosed, "an inherited PTY nobody can adopt must be closed")
	assert.False(t, res.PipeClosed, "fds that are not terminals must be left open")
}

// TestHandoffHelperProcess is not a test: it is the helper process the tests
// above re-run this binary as.
func TestHandoffHelperProcess(t *testing.T) {
	switch os.Getenv(handoffPhaseEnv) {
	case "":
		t.Skip("helper process for the hand-over tests")
	case "1":
		handoffHelperPhase1(t)
	case "2":
		handoffHelperPhase2(t)
	case "badstate":
		handoffHelperBadState(t)
	}
}

const handoffCounterScript = `i=0; while [ $i -lt 300 ]; do echo n$i; i=$((i+1)); sleep 0.005; done; read x; echo got:$x; exit 7`

func handoffHelperPhase1(t *testing.T) {
	a := newPtyAgent([]string{"sh", "-c", handoffCounterScript}, agentfleet.AgentConfig{PTYCols: 80, PTYRows: 24})
	require.NoError(t, a.Start(24, 80))
	before := readUntil(t, a, "n20\n", 10*time.Second)

	// Act as the proxy does: having passed those bytes on, come back for more.
	// That read parks, which is what makes the session ready to hand over.
	a.pauseReads()
	go func() { _, _ = a.Read(make([]byte, 4096)) }()
	require.Eventually(t, func() bool {
		_, ready := a.handoffReadiness()
		return ready
	}, time.Second, 5*time.Millisecond)

	state := &handoffState{
		Format: handoffFormat, SandboxID: "sb-test", FromVersion: "test",
		Sessions: []handoffSession{{
			ID: "s", Pid: a.pid(), FD: int(a.ptyFile().Fd()), Buffered: []byte(before),
		}},
	}
	fmt.Printf("pid=%d\n", os.Getpid())
	f, err := writeHandoffFile(state)
	require.NoError(t, err)
	require.NoError(t, os.Setenv(handoffPhaseEnv, "2"))
	t.Fatal(execWithHandoff(f, []*os.File{a.ptyFile()}))
}

func handoffHelperPhase2(t *testing.T) {
	resume, present, err := readHandoff("sb-test")
	require.NoError(t, err)
	require.True(t, present)
	s := resume.State.Sessions[0]

	a := adoptPtyAgent(resume.PTYs[s.ID], s.Pid, s.Exited)
	require.NoError(t, a.Start(0, 0))
	after := readUntil(t, a, "n299\n", 10*time.Second)
	_, err = a.Write([]byte("hello\n"))
	require.NoError(t, err)
	tail := readUntil(t, a, "got:hello", 5*time.Second)
	waitClosed(t, a.Done(), 5*time.Second, "exit of the adopted agent")

	require.NoError(t, json.NewEncoder(os.Stdout).Encode(handoffHelperResult{
		Pid: os.Getpid(), Output: string(s.Buffered) + after + tail, ExitCode: a.exitCode(),
	}))
}

func handoffHelperBadState(t *testing.T) {
	ptmx, pts, err := pty.Open()
	require.NoError(t, err)
	defer pts.Close()
	// A state file of ours (unlinked, owned by us) whose content is unreadable,
	// as from a corrupt write or an unknown future format.
	r := unlinkedFileWith(t, []byte("not a hand-over"))
	other, err := os.CreateTemp(t.TempDir(), "x") // an open fd that is not a terminal
	require.NoError(t, err)
	t.Setenv(handoffEnv, strconv.Itoa(int(r.Fd())))

	_, present, err := readHandoff("sb-test")
	require.True(t, present)
	require.Error(t, err)

	_, ptyErr := unix.FcntlInt(ptmx.Fd(), unix.F_GETFD, 0)
	_, otherErr := unix.FcntlInt(other.Fd(), unix.F_GETFD, 0)
	require.NoError(t, json.NewEncoder(os.Stdout).Encode(handoffHelperResult{
		PTYClosed: ptyErr != nil, PipeClosed: otherErr != nil,
	}))
}

// The new process removes the previous binary only once it has adopted the
// sessions (until then a failed exec can still fall back to it), and only a
// backup named the way Stage names it, beside this binary.
func TestCommitHandoffUpgradeRemovesOnlyTheBackup(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "retask")
	backup := filepath.Join(dir, ".retask.old")
	other := filepath.Join(dir, "notes.txt")
	for _, f := range []string{exe, backup, other} {
		require.NoError(t, os.WriteFile(f, []byte("x"), 0o600))
	}
	saved := startupExecutable
	t.Cleanup(func() { startupExecutable = saved })
	startupExecutable = exe

	commitHandoffUpgrade(other, nil)
	commitHandoffUpgrade(filepath.Join(t.TempDir(), ".retask.old"), nil)
	assert.FileExists(t, other, "only the upgrade backup may be removed")

	commitHandoffUpgrade(backup, nil)
	assert.NoFileExists(t, backup)
	assert.FileExists(t, exe)

	commitHandoffUpgrade("", nil)     // no backup to remove: nothing happens
	commitHandoffUpgrade(backup, nil) // already gone (a rolled-back hand-over): no error
}
