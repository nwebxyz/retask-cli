package sandbox

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	connectrpc "connectrpc.com/connect"
	"github.com/charmbracelet/lipgloss"
	agentfleet "github.com/hoaitan/agentfleet"
	"github.com/hoaitan/agentfleet/tui"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/nwebxyz/retask-cli/internal/auth"
	"github.com/nwebxyz/retask-cli/internal/client"
	"github.com/nwebxyz/retask-cli/internal/cmd/upgrade"
	"github.com/nwebxyz/retask-cli/internal/config"
	"github.com/nwebxyz/retask-cli/internal/flags"
	"github.com/nwebxyz/retask-cli/internal/version"
	commonv1 "github.com/nwebxyz/retask-cli/proto-gen/common/v1"
	sandboxv1 "github.com/nwebxyz/retask-cli/proto-gen/retask/sandbox/v1"
	sandboxv1connect "github.com/nwebxyz/retask-cli/proto-gen/retask/sandbox/v1/sandboxv1connect"
)

// Session PTY defaults. Sessions start at a generously sized, conventional
// terminal so the agent's TUI (e.g. Claude Code's trust dialog) renders fully
// for the screen watcher to detect; a 90-row height keeps the whole startup
// render on screen. A later session_resize from an attached client corrects the
// size, which now also moves the emulator (agentfleet >= v0.6.27).
const (
	sessionPTYCols = 80
	sessionPTYRows = 90
)

// sessionAgentConfig returns the agentfleet AgentConfig used for session PTYs.
func sessionAgentConfig() agentfleet.AgentConfig {
	a := agentfleet.DefaultConfig().Agent
	a.PTYCols = sessionPTYCols
	a.PTYRows = sessionPTYRows
	return a
}

// How connect leaves once auto-upgrade has applied a new release.
const (
	restartNone    int32 = iota // not restarting: stop the sessions and exit
	restartPlain                // no session to keep: stop, then exec the new binary
	restartHandoff              // hand running sessions over to the new binary
)

// defaultMaxSessions is how many sessions one connection runs at once unless
// --max-sessions says otherwise.
const defaultMaxSessions = 99

// sessionFleetConfig returns the agentfleet config for a connection running at
// most maxSessions sessions at once.
func sessionFleetConfig(maxSessions int) agentfleet.Config {
	cfg := agentfleet.DefaultConfig()
	cfg.Fleet.MaxConcurrent = maxSessions
	cfg.Agent = sessionAgentConfig()
	return cfg
}

func newConnectCommand(gf *flags.Global) *cobra.Command {
	var mode string
	var autoOpen bool
	var noAutoRespond bool
	var retention string
	var sessionBuffer string
	var autoUpgrade string
	var maxSessions int
	var logFlags logFileFlags
	// Set by PreRunE from the flags and environment. handoff-check runs the
	// same PreRunE on the command line a hand-over will restart with.
	var (
		retentionWindow     time.Duration
		retentionOn         bool
		autoUpgradeInterval time.Duration
		autoUpgradeOn       bool
		logCfg              agentfleet.LogFileConfig
		showLogPath         bool
		sessionBufBytes     int
	)
	cmd := &cobra.Command{
		Use:   "connect <id>",
		Short: "Connect this machine as a Private VM sandbox",
		Long: `Connect this machine as the execution backend for a Private VM sandbox.

This is a long-running command that maintains a persistent WebSocket connection
to sandbox-proxy and manages sessions as local PTY processes.

Session folders are created in the current directory and recorded in
sandbox_<sandbox-id>.json. Stopping a session, the sandbox, or this command leaves them
on disk; --retention deletes the ones older than its window, checked hourly.

Usage example:
  retask sandbox connect sandbox_abc123
  retask sandbox connect sandbox_abc123 --mode headless
  retask sandbox connect sandbox_abc123 --auto-open
  retask sandbox connect sandbox_abc123 --retention 7d
  retask sandbox connect sandbox_abc123 --retention off
  retask sandbox connect sandbox_abc123 --max-sessions 20

A dropped connection never tears down a running agent: the agent PTY is stopped
only by an explicit stop/delete. Both lanes self-heal — the data lane and the
session lane reconnect on their own with exponential backoff. While a session
lane is down, its output is buffered (drop-oldest) and flushed to the proxy on
reconnect, so the viewer keeps the most recent output across the gap.

With --auto-upgrade 1h (the default), connect runs "retask upgrade" as its
first step, before it does anything else. It then re-checks on that interval
for a newer release and applies one as soon as it is found: it upgrades and
restarts itself in place, with the same arguments it was originally started
with. Running sessions are handed over to the new version
without stopping them (macOS and Linux): agents pause for a few seconds and
viewers see "reconnecting", then carry on. It waits, re-checking every 30s,
while a session is still starting, and keeps the current version if the new
one cannot take the sessions over. A failed check (e.g. no network) is logged and
never blocks connect from continuing to run. --auto-upgrade off disables this
entirely.

Every log line goes to two places: the TUI log panel (stderr in headless mode)
and retask.log in the current folder. The log file rotates Unix-style — the live
file keeps its name and older generations shift down through retask.log.1,
retask.log.2, ... up to --log-backups. The TUI Logs divider shows the active path.

Flags:
  --mode string       Running mode: auto, tui, headless (default: auto)
  --auto-open         Auto-open a terminal tab for each new session (default: false)
  --no-auto-respond   Disable auto-accepting known agent startup prompts (default: false)
  --retention string  Delete session folders older than this, checked hourly. Values: 30d, 12h, off (default: 30d)
  --session-buffer    Per-session output retained across a session-lane drop, flushed on
                      reconnect (default: 10MB). 0 disables buffering. Accepts 512KB, 10MB, ...
  --auto-upgrade string  Check for and apply a newer retask release before connecting, then
                      again on this interval while running, upgrading in place even with
                      sessions running (e.g. 1h, 30m, 1d); minimum 1m; "off" disables it
                      (default: 1h)
  --max-sessions int  Sessions this connection runs at once; minimum 1 (default: 99). A session
                      over the limit waits, hidden from the TUI, until a running session exits
  --log-file string   Log file written alongside the TUI/stderr output, relative to the
                      current folder (default: retask.log)
  --no-log-file       Do not write a log file; log to the TUI/stderr only (default: false)
  --log-max-size      Rotate the log file once it exceeds this size (default: 10MB).
                      0 disables rotation. Accepts 512KB, 10MB, ...
  --log-backups int   Rotated log generations kept, retask.log.1 ... retask.log.N
                      (default: 5). 0 keeps none
  --no-log-path       Hide the log file path from the TUI Logs divider (default: false)

Environment:
  SANDBOX_PROXY_ENDPOINT   Proxy base URL (default: https://sandbox-proxy.prd.nweb.app/)
  NWEB_API_KEY             PAT the data lane exchanges for a fresh JWT on each reconnect. Without it
                           (or with a fixed NWEB_API_TOKEN), reconnects fail once that JWT expires
  RETASK_SANDBOX_AUTO_OPEN_SESSION=1  Enable auto-open without the flag
  RETASK_SANDBOX_NO_AUTO_RESPOND=1    Disable prompt auto-response without the flag
  RETASK_SANDBOX_SESSION_BUFFER       Session output buffer size (overridden by --session-buffer)
  RETASK_SANDBOX_LOG_FILE             Log file path (overridden by --log-file)
  RETASK_SANDBOX_NO_LOG_FILE=1        Disable the log file without the flag
  RETASK_SANDBOX_LOG_MAX_SIZE         Log rotation threshold (overridden by --log-max-size)
  RETASK_SANDBOX_LOG_BACKUPS          Rotated generations kept (overridden by --log-backups)
  RETASK_SANDBOX_NO_LOG_PATH=1        Hide the log path from the TUI without the flag`,
		Args: cobra.ExactArgs(1),
		// PreRunE validates every flag and environment setting, with no side
		// effects, so a new release can check (handoff-check) that it accepts
		// the command line it would be restarted with.
		PreRunE: func(cmd *cobra.Command, args []string) (err error) {
			if mode != "auto" && mode != "tui" && mode != "headless" {
				return fmt.Errorf("invalid --mode %q: must be auto, tui, or headless", mode)
			}
			// agentfleet would silently turn a limit <= 0 into its default of 9.
			if maxSessions < 1 {
				return fmt.Errorf("invalid --max-sessions %d: must be at least 1", maxSessions)
			}
			if retentionWindow, retentionOn, err = parseRetention(retention); err != nil {
				return err
			}
			if autoUpgradeInterval, autoUpgradeOn, err = parseAutoUpgrade(autoUpgrade); err != nil {
				return err
			}
			if logCfg, showLogPath, err = logFlags.resolve(cmd); err != nil {
				return err
			}
			// Per-session output buffer: flag wins, else env, else default.
			if v := os.Getenv("RETASK_SANDBOX_SESSION_BUFFER"); v != "" && !cmd.Flags().Changed("session-buffer") {
				sessionBuffer = v
			}
			if sessionBufBytes, err = parseByteSize(sessionBuffer); err != nil {
				return fmt.Errorf("--session-buffer: %w", err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			// A dev build has no published release to upgrade to or from;
			// skip the feature entirely rather than erroring every run.
			autoUpgradeOn = autoUpgradeOn && version.Version != "dev"

			sandboxID := args[0]

			// A hot-swap upgrade execs into this binary with the previous
			// image's sessions still running. Pick them up before anything
			// else, so their PTYs are close-on-exec again before any child
			// is spawned that could inherit them.
			resume, resumed, resumeErr := readHandoff(sandboxID)

			// Auto-upgrade's first step, run before anything else: no session
			// is active yet, so there is nothing to lose by upgrading now. A
			// failed check (no network, GitHub unreachable, ...) is reported
			// but never blocks connect from continuing with the current
			// version. Skipped right after a hand-over: this process is the
			// upgrade.
			if autoUpgradeOn && !resumed {
				if didUpgrade, err := upgrade.Run(); err != nil {
					fmt.Fprintf(os.Stderr, "auto-upgrade: %v (continuing with current version)\n", err)
				} else if didUpgrade {
					return restartSelf()
				}
			}

			// Resolve credentials.
			path := gf.ConfigPath
			if path == "" {
				path = config.DefaultConfigPath()
			}
			cfg, err := config.Load(path)
			if err != nil {
				return err
			}
			profile := cfg.ActiveProfileData(gf.Profile)
			resolver := auth.NewResolver(profile, gf.Profile, gf.WorkspaceID, path, gf.NoSave, gf.Insecure)

			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			var sandboxName, workspaceID string
			if resume != nil {
				// The previous image already validated the sandbox. Reusing
				// what it knew means no API call stands between the agents it
				// handed over and this process picking them up: a transient
				// failure here would otherwise take them all down.
				sandboxName, workspaceID = resume.State.SandboxName, resume.State.WorkspaceID
			} else {
				jwt, err := resolver.Token(ctx)
				if err != nil {
					return err
				}

				// Build sandbox service client.
				httpClient := client.New(jwt, gf.Insecure, gf.Verbose)
				baseURL := client.BaseURL(profile.Endpoint, gf.Insecure)
				svc := sandboxv1connect.NewSandboxServiceClient(httpClient, baseURL, client.Options(gf.Transport)...)

				// Validate sandbox type.
				sbResp, err := svc.GetSandbox(ctx, connectrpc.NewRequest(&commonv1.Id{Id: sandboxID}))
				if err != nil {
					return err
				}
				if sbResp.Msg.Type != sandboxv1.Sandbox_TYPE_PRIVATE {
					return fmt.Errorf("sandbox %q must be type PRIVATE (got %s)", sandboxID, sbResp.Msg.Type)
				}
				sandboxName, workspaceID = sbResp.Msg.Name, sbResp.Msg.WorkspaceId
			}

			wsBase := proxyWSBase()

			// Connection state: 0=connecting, 1=connected, 2=error.
			var rawConnState int32
			atomic.StoreInt32(&rawConnState, connStateConnecting)

			useTUI := mode == "tui" || (mode == "auto" && term.IsTerminal(int(os.Stdout.Fd())))

			// agentfleet config.
			fleetCfg := sessionFleetConfig(maxSessions)
			fleetCfg.TUI.Title = makeTitleFunc(sandboxName, sandboxID)
			fleetCfg.TUI.TitleRight = makeConnStatusFunc(&rawConnState)
			fleetCfg.TUI.AutoOpen = autoOpen || os.Getenv("RETASK_SANDBOX_AUTO_OPEN_SESSION") == "1"
			fleetCfg.TUI.FilterLines = filterLines

			// A disabled log file yields a nil *LogFile, which discards writes,
			// so the tee below needs no branch for it.
			logFile, err := agentfleet.OpenLogFile(logCfg)
			if err != nil {
				return err
			}
			defer logFile.Close() //nolint:errcheck

			// LogBuffer captures all events; in TUI mode it feeds the log panel,
			// in headless mode it drains to stderr so output is identical. Either
			// way the same lines are appended to the log file.
			logBuf := agentfleet.NewLogBuffer(500)
			var termOut io.Writer = os.Stderr
			if useTUI {
				termOut = logBuf
				fleetCfg.TUI.Log = logBuf
				fleetCfg.TUI.LogPath = logFile.Path()
				fleetCfg.TUI.ShowLogPath = showLogPath
			}
			logger := slog.New(slog.NewTextHandler(io.MultiWriter(termOut, logFile), &slog.HandlerOptions{
				Level: slog.LevelInfo,
			}))

			// Startup line for debugging: pins the CLI version and connect params.
			startArgs := []any{
				"version", version.Version,
				"sandbox_id", sandboxID,
				"sandbox_name", sandboxName,
				"mode", mode,
				"tui", useTUI,
				"max_sessions", maxSessions,
				"proxy", wsBase,
				"log_file", logFile.Path(),
			}
			if resume != nil {
				startArgs = append(startArgs, "handoff_from", resume.State.FromVersion, "handoff_sessions", len(resume.State.Sessions))
			}
			logger.Info("retask sandbox connect", startArgs...)
			if resumeErr != nil {
				logger.Error("handoff_adopt_failed", "error", resumeErr)
			}

			fleet := agentfleet.NewFleet(fleetCfg.Fleet)

			baseDir, err := os.Getwd()
			if err != nil {
				return err
			}
			sessLog := newSessionLog(baseDir, sandboxID)
			autoRespond := !(noAutoRespond || os.Getenv("RETASK_SANDBOX_NO_AUTO_RESPOND") == "1")

			sm := newSessionManager(
				sandboxID, wsBase,
				fleet, fleetCfg.Fleet, fleetCfg.Agent,
				logger,
				workspaceID,
				sandboxName,
				baseDir,
				profile.Endpoint,
				sessLog,
				autoRespond,
				sessionBufBytes,
			)

			// Adopt handed-over sessions before the data lane connects: the
			// relay asks about every session it knows (reconnect_session) as
			// soon as the lane is up, and one not found here is retired for
			// good.
			if resume != nil {
				sm.adopt(ctx, resume)
				// The sessions are here now: the previous binary, kept for a
				// fallback exec, can go.
				commitHandoffUpgrade(resume.State.UpgradeBackup, logger)
			}

			if retentionOn {
				sweeper := &retentionSweeper{
					log:      sessLog,
					baseDir:  baseDir,
					window:   retentionWindow,
					interval: retentionSweepInterval,
					isActive: sm.isActive,
					logger:   logger,
				}
				go sweeper.Run(ctx)
			}

			// restartMode is set once the checker has applied a new binary to
			// disk; the CLI winds down as it would for a Ctrl-C, then on the
			// way out either restarts plainly (no sessions) or hands its
			// running sessions over to the new version (see the exit path).
			var restartMode atomic.Int32
			// upgradeSwap is the staged release a hand-over still has to
			// commit; written before restartMode, so the exit path, which
			// reads restartMode first, sees it.
			var upgradeSwap stagedUpgrade
			if autoUpgradeOn {
				preflight := func() error {
					// The path this process started from: after Stage it
					// holds the new release (see startupExecutable).
					exe, err := startupExecutable, startupExecutableErr
					if err != nil {
						return err
					}
					pctx, cancel := context.WithTimeout(ctx, handoffPreflightTimeout)
					defer cancel()
					return preflightHandoff(pctx, exe, os.Args[1:])
				}
				checker := newAutoUpgradeChecker(autoUpgradeInterval, sm, preflight, logger, func(handoff bool, swap stagedUpgrade) {
					if handoff {
						upgradeSwap = swap
						restartMode.Store(restartHandoff)
					} else {
						restartMode.Store(restartPlain)
					}
					stop()
				})
				go checker.Run(ctx)
			}

			dl := newDataLane(sandboxID, wsBase, resolver.Token, sm, &rawConnState, logger)

			// A deleted sandbox ends the data lane for good; there is nothing
			// left to attach to, so unwind the CLI down the same path a Ctrl-C
			// takes. stop() is idempotent, so returning for any other reason
			// (ctx already cancelled) is harmless.
			go func() {
				dl.Run(ctx)
				stop()
			}()

			if useTUI {
				execPath, _ := os.Executable()
				onAttach := func(taskID string) {
					tui.OpenInTerminal(execPath, "sandbox", "attach", taskID)
				}
				fleetCfg.TUI.OnClose = func(taskID string) {
					sm.Stop(taskID) // terminate local PTY immediately
					dl.Send(dataLaneMsg{Type: "terminate_session", SessionID: taskID})
				}
				if err := tui.Run(ctx, fleet, fleetCfg.TUI, onAttach); err != nil {
					return err
				}
				stop() // disconnect data lane when TUI exits
			} else {
				<-ctx.Done()
			}

			switch restartMode.Load() {
			case restartHandoff:
				// Never StopAll here: the sessions keep running and go to the
				// new version. handOver returns only if the exec failed.
				state := handoffState{
					Format:      handoffFormat,
					SandboxID:   sandboxID,
					SandboxName: sandboxName,
					WorkspaceID: workspaceID,
					FromVersion: version.Version,
				}
				var rollback func() error
				if upgradeSwap != nil {
					state.UpgradeBackup = upgradeSwap.BackupPath()
					rollback = upgradeSwap.Rollback
				}
				err := handOver(sm, state, rollback, logger)
				logger.Error("auto_upgrade_handoff_failed", "error", err)
				return err
			case restartPlain:
				sm.StopAll()
				return restartSelf()
			default:
				sm.StopAll()
				return nil
			}
		},
	}
	cmd.Flags().StringVar(&mode, "mode", "auto", "Running mode: auto, tui, headless")
	cmd.Flags().BoolVar(&autoOpen, "auto-open", false, "Auto-open a terminal tab for each new session")
	cmd.Flags().BoolVar(&noAutoRespond, "no-auto-respond", false, "Disable auto-accepting known agent startup prompts (e.g. folder-trust)")
	cmd.Flags().StringVar(&retention, "retention", "30d", `Delete session folders older than this (e.g. 30d, 12h); "off" disables`)
	cmd.Flags().StringVar(&sessionBuffer, "session-buffer", "10MB", "Per-session output buffered across a session-lane drop (drop-oldest), flushed on reconnect. 0 disables. Accepts 512KB, 10MB, ...")
	cmd.Flags().StringVar(&autoUpgrade, "auto-upgrade", "1h", `Check for and apply a newer retask release before connecting, then on this interval while running, upgrading in place even with sessions running (e.g. 1h, 30m, 1d; minimum 1m); "off" disables it`)
	cmd.Flags().IntVar(&maxSessions, "max-sessions", defaultMaxSessions, "Sessions this connection runs at once; minimum 1. A session over the limit waits, hidden from the TUI, until a running session exits")
	logFlags.register(cmd)
	return cmd
}

// proxyWSBase returns the WebSocket base URL for sandbox-proxy.
func proxyWSBase() string {
	ep := os.Getenv("SANDBOX_PROXY_ENDPOINT")
	if ep == "" {
		ep = "https://sandbox-proxy.prd.nweb.app/"
	}
	ep = strings.TrimRight(ep, "/")
	ep = strings.Replace(ep, "https://", "wss://", 1)
	ep = strings.Replace(ep, "http://", "ws://", 1)
	return ep
}

// versionLabel renders the bracketed version tag for the header.
// "dev" (unset ldflags) stays as-is; real versions get a "v" prefix.
func versionLabel(v string) string {
	if v == "dev" || v == "" {
		return "[dev]"
	}
	return "[v" + v + "]"
}

// makeTitleFunc returns the static left-side header: logo + version + sandbox name + dim full ID.
func makeTitleFunc(name, id string) func() string {
	logo := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#c084fc")).Render("🔀 retask")
	ver := lipgloss.NewStyle().Foreground(lipgloss.Color("#6b7280")).Render(versionLabel(version.Version))
	dimID := lipgloss.NewStyle().Foreground(lipgloss.Color("#6b7280")).Render(id)
	label := name + "  " + dimID
	return func() string { return logo + " " + ver + "  " + label }
}

// makeConnStatusFunc returns the right-side connection status indicator.
func makeConnStatusFunc(connState *int32) func() string {
	green := lipgloss.NewStyle().Foreground(lipgloss.Color("#4ade80"))
	red := lipgloss.NewStyle().Foreground(lipgloss.Color("#f87171"))
	gray := lipgloss.NewStyle().Foreground(lipgloss.Color("#6b7280"))
	return func() string {
		switch atomic.LoadInt32(connState) {
		case connStateConnected:
			return green.Render("● connected")
		case connStateError:
			return red.Render("● error")
		default:
			return gray.Render("○ connecting")
		}
	}
}
