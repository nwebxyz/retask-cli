# Hot-swap upgrade for `retask sandbox connect`: implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let `retask sandbox connect` apply a new release while agents are running. It hands each agent's PTY to the new binary across `execve`, instead of waiting for zero sessions.

**Architecture:**
- New sessions run under a retask-owned `ptyAgent` (`agentfleet.Agent`). It can pause its reads and expose its PTY master and pid.
- On upgrade, the old process does five things: pauses every PTY's reads, drops the session lanes (never with code 1000), writes an unlinked 0600 state file, clears close-on-exec on that file and the PTY masters, and execs.
- The new process reads the state and adopts each PTY and pid as an `adoptPtyAgent`. It registers the sessions before the data lane dials. The relay's `reconnect_session` then re-binds them.

**Tech Stack:** Go 1.26, `creack/pty` v1.1.24, `golang.org/x/sys/unix`, `coder/websocket` v1.8.14, `agentfleet` v1.1.0 (unchanged), `go-update`.

**Spec:** `docs/superpowers/specs/2026-12-21-sandbox-connect-hot-swap-design.md`

## Global Constraints

- **Platforms:** hand-over on macOS and Linux only (`//go:build !windows`). Windows must still compile. On Windows the pre-flight returns `errHandoffUnsupported`, so it keeps today's spawn-and-exit restart.
- **Close codes:** the hand-over never closes a session lane or the data lane with code 1000 (`websocket.StatusNormalClosure`). Use `CloseNow()`, which sends no close frame.
- **Secrets:** no token or hand-over state in a file left on disk, in `argv`, in an environment variable *value*, or in a log line. The env var carries only an fd number.
- **Startup order:** adopted sessions are registered in `SessionManager.sessions` before `newDataLane(...)` starts.
- **Format check:** hand-over format is `1`. Exec into a new binary only after `<exe> sandbox handoff-check --format 1` exits 0 within 10 s (`handoffPreflightTimeout`).
- **No pre-flight without sessions:** with no live sessions at decision time, restart exactly as today (plain `restartSelf`, no pre-flight).
- **Mid-creation:** while any session is mid-creation, auto-upgrade defers and retries after 30 s (`autoUpgradeRetryInterval`).
- **Leave alone:** no change to `agentfleet`, sandbox-proxy or the backend.
- **Code style:** follow the repo's CLAUDE.md. Functions with several return values use named returns, and `Long` help text follows the template.
- **Agent signals:** an upgrade never sends a signal to an agent and never resizes its PTY.

## Review Focus

1. **A flood of output during the pause** (an agent printing nonstop, like `yes`). The pause must still settle within `handoffPauseTimeout`, and no byte may be dropped. *Test in Task 2:* `TestPtyAgentPauseSettlesUnderFlood`.
2. **A stale or hand-set `RETASK_SANDBOX_HANDOFF_FD`** (for example `1`, `abc`, or an fd that isn't a state file). `connect` must start normally, log the error, and never close stdin, stdout or stderr. *Test in Task 3:* `TestReadHandoffRejectsStdioAndGarbage`.
3. **The hand-over variable leaking** into a session agent's environment or into a later restart. *Test in Task 3:* `TestReadHandoffUnsetsEnv`.
4. **A long lane outage before the upgrade:** a session holding a full `--session-buffer` (10 MB) must round-trip through the state file intact. *Test in Task 3:* `TestHandoffRoundTripLargeBuffer`.
5. **An inherited PTY fd leaking** into agents or git clones spawned later in the new process (close-on-exec must be set again on adoption). *Test in Task 3:* `TestReadHandoffRestoresCloseOnExec`.

---

### Task 1: `upgrade.Stage`, a binary swap that can be rolled back

**Files:**
- Modify: `internal/cmd/upgrade/command.go` (split download and verify out of `Run`; add `Stage`, `Swap`)
- Test: `internal/cmd/upgrade/command_test.go`

**Interfaces:**
- Produces:
  - `type Swap struct { Version string; target, backup string }`
  - `func (s *Swap) Commit() (err error)`: removes the backup.
  - `func (s *Swap) Rollback() (err error)`: renames the backup over the target.
  - `func Stage() (swap *Swap, err error)`: returns a nil swap when already up to date. It prints nothing to stdout or stderr.
  - `var executablePath = func() (path string, err error)`: `os.Executable` plus `filepath.EvalSymlinks`; tests override it.
- `Run()` keeps its current behavior and output.

- [ ] **Step 1: Write the failing tests.** Add a helper `withFakeRelease(t, version string, binary []byte)`. It serves a release JSON with an asset named `assetName(version, runtime.GOOS, runtime.GOARCH)` (a tar.gz holding `retask`) plus `sha256sums.txt`, all from one `httptest` server. Point `executablePath` at a temp file containing `OLD`. The tests:
  - `TestStageAppliesAndKeepsBackup`: `withVersion("1.0.0")`, release `9.9.9` with `NEW` → `swap.Version == "9.9.9"`; the target reads `NEW`; `swap.backup` reads `OLD`.
  - `TestSwapRollbackRestoresOldBinary`: after `Stage`, `Rollback()` → the target reads `OLD` and the backup no longer exists.
  - `TestSwapCommitRemovesBackup`: after `Stage`, `Commit()` → the target reads `NEW` and the backup is gone.
  - `TestStageUpToDateReturnsNilSwap`: release `1.0.0`, version `1.0.0` → `swap == nil`, `err == nil`, target untouched.
- [ ] **Step 2: Run them and confirm they fail.** Run: `go test ./internal/cmd/upgrade/ -run 'Stage|Swap'`. Expected: FAIL (undefined: `Stage`).
- [ ] **Step 3: Implement.** Extract `fetchVerifiedBinary(rel *githubRelease, latest string, progress bool) (binary []byte, err error)` from `Run`. `Run` calls it with `progress = stderrIsTTY()`; `Stage` calls it with `false`. `Stage` applies with `update.Options{TargetPath: target, OldSavePath: filepath.Join(dir, "."+base+".old")}`.
- [ ] **Step 4: Run all upgrade tests.** Run: `go test ./internal/cmd/upgrade/`. Expected: PASS.
- [ ] **Step 5: Commit.** `feat(upgrade): Stage applies a release that can be rolled back`

### Task 2: `ptyAgent`, a session PTY that can be paused and adopted

**Files:**
- Create: `internal/cmd/sandbox/ptyagent_unix.go` (`//go:build !windows`)
- Create: `internal/cmd/sandbox/ptyagent_windows.go` (`//go:build windows`)
- Modify: `internal/cmd/sandbox/sessionlane.go` (`create` uses `newSessionAgent`; the entry keeps `pty`)
- Test: `internal/cmd/sandbox/ptyagent_unix_test.go`

**Interfaces:**
- Produces, shared:
  - `type handoffPTY interface { pauseReads(); handoffReadiness() (readSeq uint64, ready bool); ptyFile() *os.File; pid() int; hasExited() bool; exitCode() int }`
  - `func newSessionAgent(command []string, cfg agentfleet.AgentConfig) (ag agentfleet.Agent, hp handoffPTY)`. On Windows it returns `agentfleet.NewPtyAgent(...)` and a nil `hp`.
  - `func adoptSessionAgent(ptmx *os.File, pid int, exited bool) (ag agentfleet.Agent, hp handoffPTY)`. On Windows it returns nil, nil.
- Produces, Unix only:
  - `type ptyAgent struct`, with `newPtyAgent(command []string, cfg agentfleet.AgentConfig) *ptyAgent` and `adoptPtyAgent(ptmx *os.File, pid int, exited bool) *ptyAgent`.
  - `const ptyExitDrainGrace = 2 * time.Second`
- **Spawn mode:** the same as `agentfleet.PtyAgent`: `pty.Open`, `Setsize`, raw slave, `Setsid`, `Setctty`, `Ctty: 1`, `Env` / `ReplaceEnv`.
- **When the child exits:**
  - Record the exit code and close `done`, then close the PTY after `ptyExitDrainGrace`. This lets `Read` drain the remaining output to EIO first.
  - **While paused**, it does neither: the PTY stays open and `done` stays open, for the next process.
- **Read state machine** (under a mutex):
  - If paused on entry, park forever, which counts as ready.
  - Otherwise state is `inSyscall` → `f.Read`. When that returns: `n > 0` → `readSeq++`, state is `delivering`, return the data. An error while paused → park; never return it. Any other error → return it.
  - `handoffReadiness` reports ready whenever the state isn't `delivering`.
- **Adopted mode:**
  - `Start` does nothing (no spawn, no resize).
  - Exit is detected through `os.FindProcess(pid)` and `Wait()`. A `Wait` error (ECHILD, already reaped) counts as exited with code -1. With `exited=true`, skip the wait entirely.
  - After the exit, `Stop()` does nothing, so a reused pid is never signalled.
- **`Stop` while running:** send SIGTERM to the pid, and fall back to SIGKILL if that fails.

- [ ] **Step 1: Write the failing tests** (all use real PTYs and `sh`):
  - `TestPtyAgentRunsCommandAndReportsExit`: `sh -c 'echo hello; exit 3'` → read until `hello`; `Done()` closes within 3 s; `exitCode() == 3`.
  - `TestPtyAgentReplaceEnv`: with `ReplaceEnv`, `Env=[FOO=bar]`, `sh -c 'echo "[$FOO][$HOME]"'` → output contains `[bar][]`.
  - `TestPtyAgentPauseParksReader`: run `cat`, write `a\n`, read `a`. Then `pauseReads()`. A new `Read` in a goroutine does not return within 300 ms. `handoffReadiness()` reports ready and the same `readSeq` as before.
  - `TestPtyAgentInFlightReadDeliversThenParks`: start a blocking `Read` in a goroutine, `pauseReads()`, write `c\n`. That `Read` returns data containing `c`, and readiness is false until the next `Read` call, which parks; then readiness is true.
  - `TestPtyAgentPausedExitKeepsPTYOpen`: run `sh -c 'read x; echo bye'`, `pauseReads()`, write `x\n`. `hasExited()` becomes true within 2 s, `Done()` stays open, and `ptyFile()` is still a valid fd (`unix.FcntlInt(fd, F_GETFD, 0)` returns no error).
  - `TestPtyAgentPauseSettlesUnderFlood`: run `sh -c 'while :; do echo xxxxxxxxxxxxxxxxxxxxxxxx; done'` with a reader goroutine copying into a buffer. `pauseReads()`; readiness is true within `500ms`; after that, `readSeq` and the collected byte count don't change over 200 ms (nothing more is consumed from the PTY once paused).
  - `TestAdoptedPtyAgentReadsAndSeesExit`: start `sh -c 'echo adopted; sleep 0.2; exit 5'` with `pty.Start` in the test (the test never waits). `adoptPtyAgent(ptmx, pid, false)` → `Start(1, 1)` leaves the size unchanged (`pty.GetsizeFull`); read until `adopted`; `Done()` closes; `exitCode() == 5`.
  - `TestAdoptedPtyAgentDrainsOutputOfExitedChild`: start `sh -c 'echo last words'` with `pty.Start` and sleep 300 ms so it exits. `adoptPtyAgent(ptmx, pid, false)` → reads return `last words`, then `Done()` closes.
- [ ] **Step 2: Run them and confirm they fail.** Run: `go test ./internal/cmd/sandbox/ -run 'PtyAgent'`. Expected: FAIL (undefined: `newPtyAgent`).
- [ ] **Step 3: Implement** `ptyagent_unix.go` and `ptyagent_windows.go` per the interfaces above.
- [ ] **Step 4: Switch `create()`.** Replace `agentfleet.NewPtyAgent(...)` with `ag, hp := newSessionAgent(...)`. Store `hp`, `name`, `initCommand` and `time.Now()` on the entry (fields from Task 4; add them here as `pty`, `name`, `command`, `startedAt`).
- [ ] **Step 5: Run the sandbox tests with the race detector.** Run: `go test -race ./internal/cmd/sandbox/`. Expected: PASS.
- [ ] **Step 6: Commit.** `feat(sandbox): retask-owned session PTY that can pause and be adopted`

### Task 3: Hand-over state, its transport, and the `handoff-check` command

**Files:**
- Create: `internal/cmd/sandbox/handoff.go` (types, encode and decode, format check, the hidden command, pre-flight)
- Create: `internal/cmd/sandbox/handoff_unix.go` (`writeHandoffFile`, `execWithHandoff`, `readHandoff`, `closeInheritedTerminals`)
- Create: `internal/cmd/sandbox/handoff_windows.go` (stubs returning `errHandoffUnsupported`; `readHandoff` returns not present)
- Modify: `internal/cmd/sandbox/command.go` (register `newHandoffCheckCommand()`)
- Test: `internal/cmd/sandbox/handoff_test.go`, `internal/cmd/sandbox/handoff_unix_test.go`

**Interfaces:**
- Produces:
  - `const handoffFormat = 1`, `const handoffEnv = "RETASK_SANDBOX_HANDOFF_FD"`, `const handoffPreflightTimeout = 10 * time.Second`, `var errHandoffUnsupported`
  - `type handoffState struct { Format int; SandboxID, SandboxName, WorkspaceID, FromVersion string; WrittenAt time.Time; Sessions []handoffSession }`, JSON snake_case.
  - `type handoffSession struct { ID, Name, Command, Token string; Cols, Rows, Pid, FD int; Exited bool; StartedAt time.Time; Buffered []byte }`
  - `func encodeHandoff(w io.Writer, s *handoffState) (err error)`
  - `func decodeHandoff(r io.Reader, sandboxID string) (s *handoffState, err error)`: rejects an unsupported format or a different sandbox ID.
  - `func handoffFormatSupported(format int) (ok bool)`: true only for 1.
  - `func newHandoffCheckCommand() *cobra.Command`: `Use: "handoff-check"`, `Hidden: true`, flag `--format int`; returns an error when the format isn't supported.
  - `func preflightHandoff(ctx context.Context, exePath string) (err error)`: runs `exePath sandbox handoff-check --format 1` with an env that has no `handoffEnv`. On Windows it returns `errHandoffUnsupported` without running anything.
  - Unix: `func writeHandoffFile(s *handoffState) (f *os.File, err error)`. It uses `os.CreateTemp` (0600), encodes, seeks to 0, unlinks, and returns the open file.
  - Unix: `func execWithHandoff(state *os.File, ptys []*os.File) (err error)`. It clears `FD_CLOEXEC` on `state` and every PTY (`unix.FcntlInt(fd, unix.F_SETFD, 0)`), then calls `syscall.Exec` with `restartArgv()`'s path and argv, `os.Environ()` minus any old `handoffEnv`, plus `handoffEnv=<state fd>`. It returns only on failure.
  - `type handoffResume struct { State *handoffState; PTYs map[string]*os.File }`
  - `func readHandoff(sandboxID string) (resume *handoffResume, present bool, err error)`:
    - It unsets `handoffEnv` first.
    - It rejects an fd ≤ 2.
    - It sets close-on-exec again on the state fd and every PTY fd, and closes the state file.
    - On a decode error it calls `closeInheritedTerminals()`: for each fd ≥ 3 listed in `/dev/fd`, close it if `term.IsTerminal`, otherwise set close-on-exec.

- [ ] **Step 1: Write the failing tests** (in `handoff_test.go`):
  - `TestHandoffRoundTrip`: a state with two sessions survives `encodeHandoff` → `decodeHandoff` unchanged.
  - `TestHandoffRoundTripLargeBuffer`: a 10 MB `Buffered` survives byte for byte.
  - `TestDecodeHandoffRejectsUnknownFormat`: format 2 → an error containing `format`.
  - `TestDecodeHandoffRejectsOtherSandbox`: `sandbox_id` `sb-a` decoded for `sb-b` → an error.
  - `TestHandoffCheckCommand`: `--format 1` → nil error; `--format 2` → error; `cmd.Hidden == true`.
  - `TestPreflightHandoffRunsCheckCommand` (Unix): a temp `#!/bin/sh` script writes `"$@"` to a file and exits 0 → nil, and the file holds `sandbox handoff-check --format 1`. The script also checks that `RETASK_SANDBOX_HANDOFF_FD` is unset in its env.
  - `TestPreflightHandoffFailsOnNonZeroExit`: the script exits 3 → error.
  - `TestPreflightHandoffTimesOut`: the script runs `sleep 5`, with a ctx timeout of 100 ms → an error well within 2 s.
- [ ] **Step 2: Write the failing tests** (in `handoff_unix_test.go`):
  - `TestWriteHandoffFileLeavesNothingOnDisk`: the file's `Name()` no longer exists via `os.Stat`, but reading from the returned file decodes to the same state.
  - `TestReadHandoffRejectsStdioAndGarbage`: for env `1`, `abc` and `-5` → `present == true`, `err != nil`; then `os.Stdout.Write` still succeeds.
  - `TestReadHandoffUnsetsEnv`: after any `readHandoff` call, `os.Getenv(handoffEnv) == ""`.
  - `TestReadHandoffRestoresCloseOnExec`: open a pipe and clear close-on-exec on both ends. Put one end's fd in a written state as a session FD, and set the env to the state fd. After `readHandoff`, `unix.FcntlInt(fd, F_GETFD, 0) & FD_CLOEXEC != 0`.
  - `TestHandoffAcrossExecKeepsAgentRunning`, an integration test that re-executes the test binary (the "helper process" pattern):
    - The parent runs `os.Args[0] -test.run=^TestHandoffHelperProcess$` with `RETASK_TEST_HANDOFF_PHASE=1` and captures stdout.
    - Phase 1: start `newPtyAgent` running `sh -c 'i=0; while [ $i -lt 300 ]; do echo n$i; i=$((i+1)); sleep 0.005; done; read x; echo got:$x; exit 7'`. Read until `n20`, `pauseReads()`, wait for readiness, then print `pid=<os.Getpid()>` on a line. Build a state with that one session, putting the bytes read so far in `Buffered`. Set `RETASK_TEST_HANDOFF_PHASE=2`, then `execWithHandoff`.
    - Phase 2: `readHandoff("sb-test")` → `adoptPtyAgent`. Read until `n299`, write `hello\n`, read until `got:hello`, wait for `Done()`. Print a JSON line `{"pid":…, "output": Buffered+new, "exit_code":…}`.
    - The parent asserts: the phase-1 pid equals the phase-2 pid; `output` contains `n0` through `n299` each exactly once, in order; `output` contains `got:hello`; `exit_code == 7`.
- [ ] **Step 3: Run them and confirm they fail.** Run: `go test ./internal/cmd/sandbox/ -run 'Handoff'`. Expected: FAIL (undefined: `encodeHandoff`).
- [ ] **Step 4: Implement** the three files and register the hidden command in `NewCommand`. Make sure `help-llm` stays unchanged (its manifest is hand-written).
- [ ] **Step 5: Run the tests and a Windows build.** Run: `go test -race ./internal/cmd/sandbox/ -run 'Handoff|PtyAgent' && GOOS=windows go build ./...`. Expected: PASS and a clean build.
- [ ] **Step 6: Commit.** `feat(sandbox): hand-over state, exec transport and handoff-check`

### Task 4: `SessionManager`: snapshot, adopt, final flush

**Files:**
- Create: `internal/cmd/sandbox/sessionhandoff.go`
- Modify: `internal/cmd/sandbox/sessionentry.go` (fields `pty handoffPTY`, `adopted bool`, `name`, `command string`, `startedAt time.Time`)
- Modify: `internal/cmd/sandbox/sessionwriter.go` (`snapshot`, `seed`)
- Modify: `internal/cmd/sandbox/sessionlane.go` (extract `watchExit`; add `sessionsStarting`; the `finalLaneWait` field)
- Test: `internal/cmd/sandbox/sessionhandoff_test.go`

**Interfaces:**
- Consumes: `handoffPTY`, `adoptSessionAgent` (Task 2); `handoffState`, `handoffSession`, `handoffResume`, `writeHandoffFile`, `execWithHandoff` (Task 3).
- Produces:
  - `func (w *sessionWriter) snapshot() (data []byte)`: a copy; the buffer is unchanged.
  - `func (w *sessionWriter) seed(p []byte)`: appends to the ring.
  - `func (sm *SessionManager) sessionsStarting() (starting bool)`: `len(sm.creating) > 0`.
  - `func (sm *SessionManager) pauseForHandoff(timeout time.Duration)`:
    - It calls `pauseReads()` on every entry's `pty`.
    - It detaches each lane (`detachIfCurrent(c, writer.detach)` then `c.CloseNow()`; never `Close(1000)`).
    - It waits, concurrently and for at most `timeout`, until every PTY is ready.
  - `func (sm *SessionManager) handoffSnapshot() (sessions []handoffSession, ptys []*os.File, seqs map[string]uint64, ready bool)`: entries with a nil `pty` are skipped.
  - `func (sm *SessionManager) handoffUnchanged(seqs map[string]uint64) (unchanged bool)`: true when every `readSeq` is the same and every PTY is ready.
  - `func (sm *SessionManager) adopt(ctx context.Context, resume *handoffResume)`. For each session:
    - `adoptSessionAgent`, then `NewRunner` with `sessionPtyConfig(sm.agentCfg, nil, cols, rows)`, then `Start`, then `fleet.Add`.
    - A detached writer seeded with `Buffered`, then `SetOutput`.
    - It registers the entry (`adopted=true`, token and geometry) and starts `watchExit`.
    - It starts `startReconnect` and logs `handoff_adopted` (`session_id`, `pid`, `exited`, `buffered_bytes`).
  - `func (sm *SessionManager) watchExit(ctx context.Context, entry *sessionEntry, sessionID string)`. This is today's exit goroutine body. For `entry.adopted`, it first waits up to `sm.finalLaneWait` (default `const finalLaneTimeout = 2 * time.Minute`) for `entry.currentConn() != nil`, so the flush happens before `reap` closes the lane with 1000. It logs `session_stopped` with `exit_code`.
  - `func handOver(sm *SessionManager, base handoffState, log *slog.Logger) (err error)`. It logs `auto_upgrade_handoff_started` (`sessions`, `from`) and runs `pauseForHandoff(handoffPauseTimeout)`. Then it loops up to 5 times: snapshot; if not ready, sleep 20 ms and try again; `writeHandoffFile`; if `!handoffUnchanged`, close the file and try again. Then `execWithHandoff`. After 5 tries it goes ahead with the last attempt and logs a warning.
  - `const handoffPauseTimeout = 500 * time.Millisecond`

- [ ] **Step 1: Write the failing tests:**
  - `TestSessionsStartingReportsInFlightCreate`: an empty `creating` → false; one entry → true.
  - `TestSessionWriterSnapshotDoesNotDrain`: detached writer, `Write("abc")` → `snapshot() == "abc"`, then `buffered() == 3`.
  - `TestHandoffSnapshotCollectsSessionState`: an entry with a fake `handoffPTY` (pid 4242, a temp file as the PTY, seq 7, ready), token `tok`, geometry 120x40, name `n`, command `claude`, and buffered `abc` → one `handoffSession` with exactly those values and `FD == int(file.Fd())`; `seqs["s"] == 7`; `ready == true`.
  - `TestHandoffSnapshotNotReadyWhileDelivering`: the fake PTY reports not ready → `ready == false`.
  - `TestHandoffUnchangedDetectsNewReads`: the fake PTY's seq moves from 7 to 8 → false.
  - `TestPauseForHandoffDropsLaneWithoutNormalClosure`: an `httptest` websocket server, with the entry attached to a real client conn. After `pauseForHandoff`, the server's `Read` error has `websocket.CloseStatus(err) != websocket.StatusNormalClosure`; the fake PTY was paused; `entry.currentConn() == nil`.
  - `TestAdoptRegistersSessionsForReattach`: start `cat` with `pty.Start`, then `sm.adopt` with that PTY and pid, token `tok-a` and buffered `xyz`. Then `sm.Reattach(ctx, id, 0, 0) == true`; the dialed URL contains `token=tok-a`; `entry.writer.buffered() == 3`; `entry.adopted`. Clean up: kill `cat`.
  - `TestAdoptedExitedSessionFlushesThenClosesNormally`: run `sh -c 'echo tail'` under `pty.Start`, and the test waits for it to exit. Adopt with `Exited=true` and `Buffered="final words"`. `sm.dial` goes to a test websocket server that records frames. Call `sm.Reattach`. The server's decoded data frames contain `final words` and `tail`, then the close status is `StatusNormalClosure`, and the session leaves `sm.sessions` within 2 s.
  - `TestAdoptedExitedSessionReapsAfterFinalLaneWait`: `finalLaneWait = 50ms`, no dial → the session leaves `sm.sessions` within 1 s.
- [ ] **Step 2: Run them and confirm they fail.** Run: `go test ./internal/cmd/sandbox/ -run 'Handoff|Adopt|SessionsStarting|Snapshot'`. Expected: FAIL.
- [ ] **Step 3: Implement** per the interfaces.
- [ ] **Step 4: Run the full package with the race detector.** Run: `go test -race ./internal/cmd/sandbox/`. Expected: PASS.
- [ ] **Step 5: Commit.** `feat(sandbox): snapshot and adopt sessions across a hand-over`

### Task 5: The auto-upgrade checker hands over instead of deferring

**Files:**
- Modify: `internal/cmd/sandbox/autoupgrade.go`
- Test: `internal/cmd/sandbox/autoupgrade_test.go` (replace `TestAutoUpgradeOnceDefersWhenSessionsActive`; adapt the rest to the new fields)

**Interfaces:**
- Consumes: `upgrade.Stage`, `*upgrade.Swap` (Task 1); `preflightHandoff` (Task 3); `sm.sessionsStarting` (Task 4).
- Produces:
  - `type stagedUpgrade interface { Commit() error; Rollback() error }`
  - The checker gains the fields `sessionsStarting func() bool`, `retryInterval time.Duration`, `stage func() (swap stagedUpgrade, err error)`, `preflight func() error`, and `onUpgraded func(handoff bool)`. They replace `upgrade` and the old `onUpgraded func()`.
  - `func newAutoUpgradeChecker(interval time.Duration, hasActiveSessions, sessionsStarting func() bool, preflight func() error, logger *slog.Logger, onUpgraded func(handoff bool)) *autoUpgradeChecker`
  - `func (c *autoUpgradeChecker) once() (retrySoon bool)`
  - `const autoUpgradeRetryInterval = 30 * time.Second`
- **Typed-nil trap:** the default `stage` adapter must return a nil interface when `upgrade.Stage` returns a nil `*Swap`.
- **`once` order:**
  1. `checkLatest`.
  2. If a session is starting → log `auto_upgrade_deferred reason="session starting"`, return true.
  3. `stage`; a nil result means no upgrade, so return.
  4. If a session is starting now → `Rollback`, return true.
  5. `handoff := hasActiveSessions()`. If handoff and `preflight()` fails → `Rollback`, log `auto_upgrade_handoff_unsupported` (`error`, `rollback_error`), return false.
  6. `Commit` (log a failure but continue), log `auto_upgrade_applied` (`version`, `handoff`), call `onUpgraded(handoff)`.
- **`Run`:** use a `time.Timer`; the next wait is `retryInterval` when `once` returned true, `interval` otherwise.

- [ ] **Step 1: Write the failing tests** (fake `stagedUpgrade` recording commit and rollback):
  - `TestAutoUpgradeOnceRestartsPlainWhenNoActiveSessions`: preflight is not called; commit is called; `onUpgraded(false)`.
  - `TestAutoUpgradeOnceHandsOffWhenSessionsActive`: preflight is called; commit is called; `onUpgraded(true)`.
  - `TestAutoUpgradeOnceRollsBackWhenPreflightFails`: active sessions, preflight returns an error → rollback is called, commit is not, `onUpgraded` is not called, and `retrySoon == false`.
  - `TestAutoUpgradeOnceDefersWhileSessionStarting`: `stage` is not called; `retrySoon == true`.
  - `TestAutoUpgradeOnceRollsBackWhenSessionStartsDuringDownload`: `sessionsStarting` returns false, then true → rollback; `retrySoon == true`; `onUpgraded` is not called.
  - `TestAutoUpgradeOnceNoopsWhenStageFindsNothing`: `stage` returns `(nil, nil)` → `onUpgraded` is not called.
  - Adapt the existing up-to-date, check-error and stage-error tests.
  - `TestAutoUpgradeRunRetriesSoonAfterDeferral`: interval `1h`, retry interval `10ms`, `sessionsStarting` always true → `checkLatest` is called at least 3 times within 200 ms.
- [ ] **Step 2: Run them and confirm they fail.** Run: `go test ./internal/cmd/sandbox/ -run AutoUpgrade`. Expected: FAIL (compile errors on the new fields).
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the tests.** Run: `go test -race ./internal/cmd/sandbox/ -run AutoUpgrade`. Expected: PASS.
- [ ] **Step 5: Commit.** `feat(sandbox): auto-upgrade hands sessions over instead of waiting`

### Task 6: Wire `connect`; help text

**Files:**
- Modify: `internal/cmd/sandbox/connect.go`
- Modify: `internal/cmd/helpcmd/command.go` (the `retask sandbox connect` description)
- Modify: `go.mod` / `go.sum` (`go mod tidy`: `creack/pty` and `x/sys` become direct)
- Test: `internal/cmd/sandbox/connect_test.go`

**Interfaces:**
- Consumes: everything above.
- Restart modes: `const ( restartNone int32 = iota; restartPlain; restartHandoff )`, held in an `atomic.Int32`.

**Changes in `RunE`:**
1. After flag validation: `resume, resumed, resumeErr := readHandoff(sandboxID)`.
2. Skip the auto-upgrade first step when `resumed`.
3. **When `resume != nil`:** skip `resolver.Token` and `GetSandbox`. Take the name and workspace ID from `resume.State`. A transient API failure must not kill adopted agents.
4. **Startup log line:** gains `handoff_from=<resume.State.FromVersion>` when resumed. When `resumeErr != nil`, log `handoff_adopt_failed` with the error.
5. **After `newSessionManager`:** `if resume != nil { sm.adopt(ctx, resume) }`. This comes before the retention sweeper, the checker and `newDataLane`.
6. **Checker:**
   - `newAutoUpgradeChecker(interval, sm.HasActiveSessions, sm.sessionsStarting, preflight, logger, func(handoff bool) { … })`.
   - `preflight` = `os.Executable()`, then `preflightHandoff` under a 10 s timeout.
   - The callback stores `restartHandoff` or `restartPlain`, then calls `stop()`.
7. **Exit path:**
   - `restartHandoff` → `return handOver(sm, handoffState{Format: handoffFormat, SandboxID, SandboxName, WorkspaceID, FromVersion: version.Version}, logger)`. Never `StopAll`.
   - `restartPlain` → `sm.StopAll(); return restartSelf()`.
   - Otherwise → `sm.StopAll(); return nil`.
8. **`Long` help:** replace the `--auto-upgrade` paragraph. New behavior: a newer release found while sessions run is applied by handing the running agents over to the new version without stopping them. Agents pause for a few seconds and viewers see "reconnecting". It still waits while a session is starting, and it keeps the current version if the new one can't take the sessions over (macOS and Linux). Update the flag line to say "upgrades in place, even with sessions running". In the `help-llm` description, replace "upgrades+restarts itself once no session is active" with "upgrades and restarts itself in place, handing running sessions over to the new version without stopping them (macOS/Linux)".

- [ ] **Step 1: Write the failing test.** `TestConnectHelpDescribesHotSwap`: `newConnectCommand(&flags.Global{}).Long` contains `without stopping them` and does not contain `if a session is active, it waits`.
- [ ] **Step 2: Run it and confirm it fails.** Run: `go test ./internal/cmd/sandbox/ -run HotSwap`. Expected: FAIL.
- [ ] **Step 3: Implement** the `RunE` changes, the help text and `go mod tidy`.
- [ ] **Step 4: Run everything.** Run: `go vet ./... && go test -race ./... && GOOS=windows go build ./... && GOOS=linux go build ./...`. Expected: all pass.
- [ ] **Step 5: Commit.** `feat(sandbox): hot-swap upgrade in sandbox connect (RETA-173)`

### Task 7: End-to-end check and pull request

- [ ] **Step 1: Run CI's lint locally if possible.** Check `.github/workflows/` for the linter it uses and run the same, for example `golangci-lint run`. Expected: no new findings.
- [ ] **Step 2: Smoke-test the hidden command.** Build the binary with `-ldflags "-X …/version.Version=0.0.1"`. Run `./retask sandbox handoff-check --format 1; echo $?` → `0`, and `--format 9` → non-zero. `./retask help-llm` doesn't mention `handoff-check`.
- [ ] **Step 3: Push the branch and open the PR.** The PR body covers what changed, why, how it was tested, and the known limits from the spec ("What does not carry over"). It also notes the manual test still needed on a real Private Sandbox, which must not be run against the sandbox hosting this session.
