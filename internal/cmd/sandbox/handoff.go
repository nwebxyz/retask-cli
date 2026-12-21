package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// A hot-swap hand-over passes running sessions from `retask sandbox connect`
// to the release it just upgraded to, across execve: the PTY masters stay
// open through the exec and this state tells the new process image what they
// are. See docs/superpowers/specs/2026-12-21-sandbox-connect-hot-swap-design.md.

// handoffFormat is the version of handoffState this binary writes. A binary
// only execs into a new release that reports it can read this format.
const handoffFormat = 1

// handoffEnv names the variable that tells a new process image which fd holds
// the hand-over state. It carries only the fd number: the state itself (which
// holds session tokens) is in an already-unlinked file.
const handoffEnv = "RETASK_SANDBOX_HANDOFF_FD"

// handoffPreflightTimeout bounds the check that the new binary runs on this
// machine and can read this hand-over format.
const handoffPreflightTimeout = 10 * time.Second

var errHandoffUnsupported = errors.New("hand-over is not supported on this platform")

// handoffState is everything the next process needs to carry on serving the
// sessions this one is running. It deliberately holds no session config,
// prompt or environment: re-binding a session needs none of them.
type handoffState struct {
	Format      int              `json:"format"`
	SandboxID   string           `json:"sandbox_id"`
	SandboxName string           `json:"sandbox_name"`
	WorkspaceID string           `json:"workspace_id"`
	FromVersion string           `json:"from_version"`
	WrittenAt   time.Time        `json:"written_at"`
	Sessions    []handoffSession `json:"sessions"`
	// UpgradeBackup is the previous binary, kept beside the new one until the
	// new process has adopted the sessions, so a failed exec can still fall
	// back to it. The new process removes it (see commitHandoffUpgrade).
	UpgradeBackup string `json:"upgrade_backup,omitempty"`
}

// handoffSession is one running session as handed over.
type handoffSession struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Command string `json:"command"`
	// Token is the session-lane token: minted once by the relay at
	// new_session and never re-sent, so the next process re-dials with it.
	Token string `json:"token"`
	Cols  int    `json:"cols"`
	Rows  int    `json:"rows"`
	Pid   int    `json:"pid"`
	// FD is the PTY master's fd number, inherited across the exec.
	FD int `json:"fd"`
	// Exited is set when this process already saw the agent exit.
	Exited    bool      `json:"exited"`
	StartedAt time.Time `json:"started_at"`
	// Buffered is output the session had not yet sent to the relay.
	Buffered []byte `json:"buffered,omitempty"`
}

func encodeHandoff(w io.Writer, s *handoffState) (err error) {
	return json.NewEncoder(w).Encode(s)
}

// decodeHandoff reads a hand-over state, refusing one in a format this binary
// cannot read or written for a different sandbox.
func decodeHandoff(r io.Reader, sandboxID string) (s *handoffState, err error) {
	s = &handoffState{}
	if err := json.NewDecoder(r).Decode(s); err != nil {
		return nil, fmt.Errorf("decode hand-over state: %w", err)
	}
	if !handoffFormatSupported(s.Format) {
		return nil, fmt.Errorf("unsupported hand-over format %d (this binary reads format %d)", s.Format, handoffFormat)
	}
	if s.SandboxID != sandboxID {
		return nil, fmt.Errorf("hand-over is for sandbox %q, not %q", s.SandboxID, sandboxID)
	}
	return s, nil
}

// handoffFormatSupported reports whether this binary can read format. A later
// release that changes the format keeps accepting the older ones it can read.
func handoffFormatSupported(format int) (ok bool) {
	return format == handoffFormat
}

// newHandoffCheckCommand is the hidden command the running connect calls on a
// just-downloaded binary before handing its sessions over: exit status 0 means
// the binary runs here and reads the given format.
func newHandoffCheckCommand() *cobra.Command {
	var format int
	cmd := &cobra.Command{
		Use:    "handoff-check",
		Short:  "Report whether this binary can take over sessions in a hand-over format",
		Hidden: true,
		Long: `Report whether this binary can take over running sessions handed over in the given format.

Internal: "retask sandbox connect" runs it on a newly downloaded release before
handing its running sessions over to it. Exit status 0 means it can. After "--"
comes the running connect's command line (its arguments without the program
name), which the hand-over restarts this binary with: it must parse and pass
connect's validation here.

Usage example:
  retask sandbox handoff-check --format 1 -- sandbox connect sandbox_abc123 --mode headless

Flags:
  --format int  Hand-over format the running connect writes`,
		Args:          cobra.ArbitraryArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			err := checkHandoff(cmd.Root(), format, args)
			if err != nil {
				// Errors are silenced; the pre-flight logs this output.
				fmt.Fprintln(cmd.ErrOrStderr(), err)
			}
			return err
		},
	}
	cmd.Flags().IntVar(&format, "format", 0, "Hand-over format the running connect writes")
	return cmd
}

// checkHandoff is handoff-check's verdict for format and the connect
// command line args (none: format only).
func checkHandoff(root *cobra.Command, format int, args []string) (err error) {
	if !handoffSupported {
		return errHandoffUnsupported
	}
	if !handoffFormatSupported(format) {
		return fmt.Errorf("hand-over format %d is not supported (this binary reads format %d)", format, handoffFormat)
	}
	if len(args) == 0 {
		return nil
	}
	return validateConnectCommandLine(root, args)
}

// validateConnectCommandLine checks that args (a command line without the
// program name) is a "sandbox connect" this binary accepts: the command
// exists, every flag parses, and connect's validation (its PreRunE) passes.
func validateConnectCommandLine(root *cobra.Command, args []string) (err error) {
	target, rest, err := root.Find(args)
	if err != nil {
		return fmt.Errorf("connect command line: %w", err)
	}
	if target.Name() != "connect" || !target.HasParent() || target.Parent().Name() != "sandbox" {
		return fmt.Errorf("connect command line: %q is not a sandbox connect command", target.CommandPath())
	}
	if err := target.ParseFlags(rest); err != nil {
		return fmt.Errorf("connect command line: %w", err)
	}
	positional := target.Flags().Args()
	if err := target.ValidateArgs(positional); err != nil {
		return fmt.Errorf("connect command line: %w", err)
	}
	if target.PreRunE != nil {
		if err := target.PreRunE(target, positional); err != nil {
			return fmt.Errorf("connect command line: %w", err)
		}
	}
	return nil
}

// preflightHandoff runs exePath's handoff-check for this binary's format and
// the command line connectArgs (os.Args[1:]) the hand-over will restart it
// with. Any failure — the binary does not start, exits non-zero, rejects the
// command line, or hangs past ctx — means it must not be handed sessions.
//
// This invocation is a contract with every later release: it must keep
// accepting "sandbox handoff-check --format N -- <connect command line>".
func preflightHandoff(ctx context.Context, exePath string, connectArgs []string) (err error) {
	if !handoffSupported {
		return errHandoffUnsupported
	}
	argv := []string{"sandbox", "handoff-check", "--format", strconv.Itoa(handoffFormat)}
	if len(connectArgs) > 0 {
		argv = append(append(argv, "--"), connectArgs...)
	}
	cmd := exec.CommandContext(ctx, exePath, argv...) //nolint:gosec
	cmd.Env = withoutEnv(os.Environ(), handoffEnv)
	// A child the script left behind can hold the output pipe open; do not
	// wait on it past the kill.
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("hand-over check of %s: %w: %s", exePath, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// withoutEnv returns env minus every entry for key.
func withoutEnv(env []string, key string) (out []string) {
	out = make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// handoffResume is a hand-over as read by the new process image: the state,
// and an *os.File for each session's inherited PTY master, by session id.
type handoffResume struct {
	State *handoffState
	PTYs  map[string]*os.File
}
