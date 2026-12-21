# Hot-swap upgrade for `retask sandbox connect`: design

Task: [RETA-173](https://app.retask.work/w/460cb2e4-8943-42af-9b98-d8cdccb41948/tasks/RETA-173) · 2026-12-21 · Status: draft for approval

## Intent

`retask sandbox connect` only upgrades itself when no session is running. A busy
Private Sandbox almost never has zero sessions, so it stays on an old version and
misses fixes and features. We want auto-upgrade to apply a new release as soon as
it is found, without stopping, restarting or otherwise disturbing the AI agents
that are running.

## How it works today

- `connect` owns every agent's terminal. `agentfleet.PtyAgent` opens a PTY with
  `creack/pty` and starts the agent with `Setsid` + `Setctty`, so each agent is a
  direct child of `connect`, and `connect` holds the PTY master.
- `restartSelf` (`restart_unix.go`) restarts with `execve`: same pid, same process
  group, the TUI keeps the terminal. But Go opens every file close-on-exec, so the
  exec closes every PTY master, every agent gets SIGHUP, and they die. That is why
  `autoUpgradeChecker.once` (`autoupgrade.go`) defers while `HasActiveSessions()`.
- sandbox-proxy already tolerates a VM that drops and comes back:
  - When the data lane drops, viewers stay connected and see "reconnecting". A
    15-minute offline grace starts (`vmOfflineGraceMs`, production value).
  - When the data lane reconnects, the relay sends `reconnect_session` for every
    established session that isn't gone. That frame can never create a PTY.
  - The VM re-dials `/ws/session-lane` with the session-lane token it kept from
    `new_session`. The relay holds the same token durably (`sessionStore.ts`).
  - Scrollback lives in R2, so history survives either side restarting.
  - A restarted CLI answers `session_gone` today only because it has forgotten
    every session. The relay then retires the session for good.
- The relay treats a session lane the VM closes with **code 1000** as "the PTY
  exited" and ends the session permanently (`sessionLaneRoute.ts`). Any other
  close, or an error, is a transport drop: it only detaches the lane.

## Goals

- Auto-upgrade applies a newer release at its next check, whether or not sessions
  are running.
- Running agents keep running through the upgrade, untouched: same process, same
  working folder, same environment, no signal, no re-bootstrap.
- After the restart, every session's lane re-binds (through the relay's
  `reconnect_session` and the CLI's own reconnect loop). Viewers carry on with
  their scrollback intact.
- No agent output is lost across the hand-over.
- The TUI keeps the terminal, as it does with today's `execve` restart.

## Non-goals

- Surviving exits nobody planned: a crash, `kill -9`, the terminal window
  closing. That was option 1b (below), which was not chosen.
- Ctrl-C, `q` in the TUI, `stop_sandbox` and `delete_sandbox` keep today's
  behavior: they stop the agents.
- Windows. `agentfleet` cannot run sessions on Windows today (see
  [RETA-175](https://app.retask.work/w/460cb2e4-8943-42af-9b98-d8cdccb41948/tasks/RETA-175)),
  so a Windows `connect` never has sessions to keep. Windows keeps its current
  spawn-and-exit restart. Hot-swap on Windows is a follow-up to RETA-175, and it
  will need its own mechanism because Windows has no `execve`.
- No change to sandbox-proxy or the backend.

## Anti-goals (a failure even if the upgrade "works")

- An agent gets SIGTERM or SIGHUP, or is restarted or re-bootstrapped, because of
  an upgrade.
- A session ends up with a fresh PTY (`new_session`) after an upgrade, or the
  relay retires it (`session_gone`, or a code-1000 lane close) while its agent is
  still running.
- A session-lane token, or any of the hand-over state, is left readable on disk,
  in `argv`, in an environment variable value, or in logs.
- A bad release kills running agents. If the new binary cannot take over, the
  sessions stay with the old version.

## Constraints

- macOS and Linux only. On Windows `agentfleet` has no PTY support.
- `execve` keeps the pid, so the agents stay children of the new process image.
  The new process can `wait4()` them and get their exit status. Adoption depends
  on this; a spawn-and-exit restart would orphan them.
- Every fd is close-on-exec by default. Exactly the PTY masters, plus the
  hand-over state if it travels as an fd, must be made inheritable just before
  the exec, and nothing else.
- `agentfleet.PtyAgent` exposes neither its PTY master nor its child's pid.
  Sessions started with it cannot be handed over.
- Versions must be compatible:
  - The release that ships this (call it N) hands over to N+1, N+2, and so on.
  - The hand-over state carries a format version. `connect` only execs into a
    binary that says it accepts that version.
  - Upgrading *from* a release before N works as it does today: it waits for
    zero sessions. Hot-swap takes effect for upgrades made from release N onward.
- Startup order in the new process: adopted sessions must be registered in the
  `SessionManager` before the data lane dials. If they aren't, the relay's
  `reconnect_session` arrives first, gets `session_gone`, and the session is
  retired for good.
- The old process must never close a session lane with code 1000 during the
  hand-over. Use 1001 ("going away") or 1012 ("service restart"), or let the
  exec drop the sockets.

## Approaches

**1a. Hand the terminals over across `execve` (chosen).** Before the restart,
`connect` writes down each session: its id, name, token, geometry, the agent's
pid, the PTY master fd and any buffered output. It keeps the PTY masters open
through the exec. The new binary reads that state, wraps each inherited PTY and
pid as an agent, re-registers the sessions, then connects the data lane, where
the relay's `reconnect_session` re-binds them.
- Small and contained.
- Same pid, so the TUI and job control behave as they do today.
- The agents stay real children of the process.
- Cost: agents pause for a few seconds while the PTY kernel buffer fills, then
  their writes block. Nothing is lost. A crash still kills agents, as it does
  today.

**1b. A detached host process per session (tmux-style).** Each agent runs under
a small background `retask` process that owns its PTY and serves a local socket.
`connect` becomes a client and re-attaches after any restart.
- Agents survive crashes and `kill` too.
- Cost: a much bigger change. Old hosts and new clients need a versioned local
  protocol. Orphaned hosts need cleaning up. Ctrl-C and `stop_sandbox` need new
  meanings. `systemd` setups that kill the whole cgroup defeat it anyway.

**Dropped:**
- Running agents inside tmux or screen: a new runtime dependency that is often
  not installed on Macs.
- Downloading now and restarting when idle: that is today's behavior, and it
  doesn't meet the goal.

**Chosen:** 1a, picked in discussion. Planned upgrades are the problem being
solved. 1a covers them at a fraction of 1b's cost and risk, and doesn't rule out
1b later.

## Design

### Flow

1. **Check.** `autoUpgradeChecker` checks on the `--auto-upgrade` interval, as
   today. A newer release no longer defers because sessions are active. It still
   defers while any session is mid-creation (bootstrap or clone in flight, or
   started and waiting for a `--max-sessions` slot), because that work cannot be
   handed over halfway. A deferral like that retries within a minute instead of
   waiting a full interval. *(My call.)*
2. **Apply.** `upgrade.Run` downloads, verifies and applies the binary as today.
   It also keeps the previous binary, using go-update's `OldSavePath`, so the
   swap can be rolled back. *(My call.)*
3. **Choose the restart kind.**
   - No live sessions: restart exactly as today, with no hand-over.
   - Live sessions: run the pre-flight first.
4. **Pre-flight.** Run the new binary with a hidden subcommand, for example
   `retask sandbox handoff-check --format 1`, with a ~10 s timeout. Exit 0 means
   the binary runs on this machine and accepts this format.
   - On failure: put the previous binary back, log
     `auto_upgrade_handoff_unsupported`, and keep running the current version
     with the sessions untouched. The next check tries again.
   - The hidden subcommand lists in neither `--help` nor `help-llm`.
5. **Quiesce.** Wind down the way a Ctrl-C does today, except the sessions stay
   alive:
   - Stop the TUI, which restores the terminal.
   - Stop the retention sweeper.
   - Close the data lane with a non-1000 code.
   - For each session, stop reading its PTY at a clean point. Every byte already
     read must either be sent on the lane or kept in that session's buffer. Then
     drop the lane without code 1000.
   - Do **not** call `sm.StopAll()`.
6. **Write the state and exec.** Write the hand-over state (below), make the PTY
   masters inheritable, and `execve` the new binary. It gets the same `argv` and
   the same environment, plus one variable that says where the state is.
7. **Adopt.** In the new process, `connect` sees the hand-over variable:
   - It skips the auto-upgrade first step (it has just upgraded).
   - It reads the state, then destroys it. It checks the format version and that
     the sandbox id matches `argv`.
   - For each session, it wraps (fd, pid) as an adopted agent, builds a
     `Runner`, adds it to the fleet, and registers a `sessionEntry` in the
     `SessionManager`. That entry gets the stored token and geometry and a
     **detached** `sessionWriter` seeded with the carried-over buffer.
   - Only after that does it start the data lane.
   - The relay's `reconnect_session` then finds each session. `Reattach`
     re-dials with the stored token, flushes the buffer, and goes live. If the
     relay frame is late, the CLI's own reconnect loop can be started for each
     adopted session.
   - No forced redraw *(my call)*. Re-binding at the same geometry changes
     nothing, and Linux and macOS send SIGWINCH only on a real size change. The
     browser doesn't need one: its byte stream carries on unbroken, and the
     relay sends scrollback only once per viewer socket. Forcing a repaint would
     mean resizing every PTY away and back. That sends two SIGWINCHes per agent,
     and it pushes a full duplicate redraw into every viewer and into the R2
     scrollback. That breaks "untouched", so it isn't done. The cost is in "What
     does not carry over".
   - With `--auto-open`, the TUI opens a fresh `retask sandbox attach` tab for
     each adopted session, because the new process hasn't seen them yet. That is
     left as is *(my call)*: it replaces the tabs the hand-over disconnected,
     and suppressing it would need an `agentfleet` hook.
8. **Exited during the gap.** An agent can exit after the old process stops
   reading and before the new one adopts it. Its last output (the carried-over
   buffer, plus whatever is still in the PTY) is often the agent's closing
   summary, so it is kept. It ends the way a normal exit does, not with
   `session_gone`:
   - Adopt the session in an "already exited" state.
   - Answer `reconnect_session` with true, and start the CLI's own reconnect
     loop too.
   - Once a lane binds, flush the buffer and drain the PTY to EOF.
   - Close the lane with code 1000, which the relay treats as a normal end, then
     reap.
   - If no lane binds within a bounded wait (the builder picks it), reap anyway
     and log it.
   - This needs a `sessionEntry` state that is "exited, but still accepts one
     re-bind for the final flush". Today `reap()` refuses every re-bind.
9. **Unreadable state.** If the state can't be read (corrupt, wrong version,
   wrong sandbox), log `handoff_adopt_failed` with the reason, then close the
   inherited fds. That kills those agents. It is a last resort that the
   pre-flight exists to prevent, and it is never silent.

### Hand-over state

- **Contents:**
  - format version, sandbox id, the old version, when it was written
  - per session: id, name, session-lane token, cols, rows, agent pid, PTY master
    fd number, start time, folder name, buffered output (bounded by
    `--session-buffer`)
- **Not stored:** session config, prompts, environment. A re-bind doesn't need
  them, and they carry credentials. This matches what the relay itself keeps
  (`sessionStore.ts`).
- **How it travels** *(my call)*: write it to a temp file created 0600, unlink
  the file at once, and pass its open fd through the exec. The variable, for
  example `RETASK_SANDBOX_HANDOFF_FD`, carries only the fd number. Nothing is
  left on disk, and no secret goes into `argv` or the environment. The builder
  may use an equivalent if it keeps those properties.

### Terminal handling lives in retask-cli *(my call)*

Add a small `ptyAgent` to `internal/cmd/sandbox` that implements
`agentfleet.Agent` with `creack/pty`, which `go.sum` already pulls in.
- **Spawning:** the same as `agentfleet.PtyAgent`: `Setsid`, `Setctty`, raw
  slave, `Env` / `ReplaceEnv`. `sessionlane.go` switches to it for every new
  session.
- **Hand-over:** it exposes its PTY master and pid, and it can pause reads.
- **Adopted mode:** `Start(rows, cols)` only resizes. Its exit watcher waits on
  the pid through `os.FindProcess(pid).Wait()`, which works because the pid is
  still our child.

Why here and not in `agentfleet`: one pull request, no library release first,
and the hand-over is specific to retask. It can move into `agentfleet` later.

### What does not carry over (accepted)

- The local TUI preview starts empty after the hand-over and fills only as the
  agent prints again. An idle agent waiting for input keeps a blank preview
  until it next prints. `Runner` keeps its screen emulator private and feeds it
  only from the agent's output, so retask-cli can't seed it. The browser view is
  unaffected. A possible follow-up is a small `agentfleet` hook to seed the
  preview.
- The run time the TUI shows restarts at zero, because `Runner` keeps its start
  time private.
- A startup prompt watcher still inside its watch window is not restarted.
- Input typed in the browser during the few-second gap may be dropped. The
  viewer shows "reconnecting" at that point.
- `retask sandbox attach` clients are disconnected and have to attach again.

### Logs and help

- **New log events:**
  - `auto_upgrade_handoff_started` (session count, from/to version)
  - `auto_upgrade_handoff_unsupported` (and the rollback)
  - `handoff_adopted` (per session)
  - `handoff_adopt_failed`
- **Startup line:** gains `handoff_from=<version>` when the process started from
  a hand-over.
- **`connect` help (`Long`):** update the `--auto-upgrade` paragraph. Upgrades no
  longer wait for sessions; agents pause for a few seconds and viewers see
  "reconnecting".
- **Skill file:** update `skills/retask-cli.md` to match.

### Testing

- **Unit:**
  - state encode/decode, format-version and sandbox-id checks
  - the checker no longer defers on active sessions, still defers on sessions
    mid-creation, and retries soon
  - a failed pre-flight means no exec and the old binary restored
  - adopted sessions are registered before the data lane dials
  - `Reattach` answers true for an adopted session
  - the hand-over never closes a lane with 1000
  - a session whose agent exited during the gap gets its buffer flushed, then
    its lane closed with 1000, never `session_gone`
  - the hand-over never resizes a PTY
- **Integration (Unix):**
  - Start a `ptyAgent` running a script that prints a steady counter, hand over
    by re-executing the test binary, and check: same pid; the counter continues
    with no gap or repeat; input still reaches the child; the exit status is
    seen after adoption.
- **Manual:**
  - Point `githubAPI` at a fake release server.
  - Run a real Claude Code session in a Private Sandbox and trigger an upgrade.
  - Check that the agent is unaffected, the browser keeps scrolling, and the
    relay logs `reconnect_session` and no `session_gone`.

## Left to the builder

- How reads are paused at the clean point (a read deadline or a gate), as long as
  no byte is lost.
- The exact names of the hidden subcommand and the hand-over variable.
- The hand-over state encoding (JSON is fine).
- How the integration test re-executes itself.

## Amendments after the whole-branch review

The implementation differs from the flow above in these points. Each one closes
a gap the review found.

- **Binary path.** The restart and pre-flight paths are resolved once, at
  process start. On Linux, `os.Executable` re-reads `/proc/self/exe`, which
  follows the inode that `Stage` renames aside.
- **Pre-flight.** It runs
  `handoff-check --format 1 -- <the running connect's command line>`. The new
  binary parses that command line with its own command tree and runs connect's
  validation, which now lives in a side-effect-free `PreRunE`. This invocation
  is a contract with later releases.
- **New sessions during an upgrade.** From before the pre-flight until the
  restart, new sessions are held back. A held-back `new_session` waits:
  - if the upgrade is called off, it starts;
  - on restart, it is dropped, and the relay re-sends it to the new process
    because it never established.
  The upgrade is deferred if a session is mid-creation when the hold begins.
- **Pausing reads.** A gate replaces the read deadline the "left to the
  builder" list allowed. Readers wait in `poll(2)` with a wake pipe, and enter
  `read(2)` only once output is waiting. Once every terminal reports ready, no
  read can start, so the residual window between the last check and `execve`
  is gone.
- **Failure handling.**
  - A session whose PTY is already closed is skipped.
  - A state file that can't be written is retried without buffered output.
  - The previous binary is kept, recorded in the state as `upgrade_backup`, and
    the new process removes it after adopting the sessions.
  - If the exec fails, the previous binary is rolled back and exec'd with the
    same state.
- **Stale variable.** `RETASK_SANDBOX_HANDOFF_FD` is honoured only if it names
  an unlinked regular file owned by the current user. Anything else is left
  alone: it is not read, and no fd is closed.
