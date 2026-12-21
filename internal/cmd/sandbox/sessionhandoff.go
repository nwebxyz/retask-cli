package sandbox

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"time"

	agentfleet "github.com/hoaitan/agentfleet"
)

const (
	// handoffPauseTimeout bounds the wait for every session to stop consuming
	// PTY output. A reader waiting for output parks as soon as it is woken; a
	// read already under way returns at once, since it only starts once
	// output is there. So the wait normally ends within milliseconds, even for
	// an agent flooding output.
	handoffPauseTimeout = 500 * time.Millisecond
	// handoffSnapshotAttempts bounds the retries for a snapshot that no read
	// landed after.
	handoffSnapshotAttempts = 5
	// finalLaneTimeout bounds how long an adopted session whose agent exited
	// waits for a lane to deliver its last output before it is reaped anyway.
	finalLaneTimeout = 2 * time.Minute
)

// Seams for tests.
var (
	writeHandoffState = writeHandoffFile
	execHandoff       = execWithHandoff
)

// liveEntries returns a copy of the live session table.
func (sm *SessionManager) liveEntries() (entries map[string]*sessionEntry) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	entries = make(map[string]*sessionEntry, len(sm.sessions))
	for id, e := range sm.sessions {
		entries[id] = e
	}
	return entries
}

// pauseForHandoff stops every session from consuming PTY output and drops its
// lane, then waits up to timeout for every terminal to be ready to hand over.
//
// Lanes are dropped with CloseNow, which sends no close frame: the relay reads
// any close other than 1000 as a transport drop and keeps the session for the
// next process to re-bind. Code 1000 would end the session for good.
func (sm *SessionManager) pauseForHandoff(timeout time.Duration) {
	entries := sm.liveEntries()
	for _, e := range entries {
		if e.pty == nil {
			continue
		}
		e.pty.pauseReads()
		if c := e.currentConn(); c != nil {
			e.detachIfCurrent(c, e.writer.detach)
			c.CloseNow() //nolint:errcheck
		}
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ready := true
		for _, e := range entries {
			if e.pty == nil {
				continue
			}
			if _, r := e.pty.handoffReadiness(); !r {
				ready = false
				break
			}
		}
		if ready {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// handoffSnapshot describes every session that can be handed over. ready is
// false while some output is on its way from a read to its writer: that
// output would be missing from the buffered bytes taken here. seqs records each
// terminal's read count, so handoffUnchanged can tell whether any read landed
// after the snapshot.
func (sm *SessionManager) handoffSnapshot() (sessions []handoffSession, ptys []*os.File, seqs map[string]uint64, ready bool) {
	entries := sm.liveEntries()
	ids := make([]string, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	seqs = make(map[string]uint64, len(ids))
	ready = true
	for _, id := range ids {
		e := entries[id]
		if e.pty == nil {
			continue
		}
		f := e.pty.ptyFile()
		if f == nil || !fdOpen(f) {
			// An exited agent's PTY, closed after the drain grace (an adopted
			// session waiting for a lane). Nothing is left to read, and a
			// dead fd would make the exec fail for every other session.
			sm.logWarn("handoff_session_skipped", "session_id", id, "reason", "PTY closed")
			continue
		}
		seq, r := e.pty.handoffReadiness()
		ready = ready && r
		seqs[id] = seq
		token, cols, rows := e.reconnectParams()
		sessions = append(sessions, handoffSession{
			ID:        id,
			Name:      e.name,
			Command:   e.command,
			Token:     token,
			Cols:      cols,
			Rows:      rows,
			Pid:       e.pty.pid(),
			FD:        int(f.Fd()),
			Exited:    e.pty.hasExited(),
			StartedAt: e.startedAt,
			Buffered:  e.writer.snapshot(),
		})
		ptys = append(ptys, f)
	}
	return sessions, ptys, seqs, ready
}

// handoffUnchanged reports whether every terminal in seqs is still at the
// same read count and ready, i.e. the snapshot that produced seqs is current.
func (sm *SessionManager) handoffUnchanged(seqs map[string]uint64) (unchanged bool) {
	entries := sm.liveEntries()
	for id, seq := range seqs {
		e := entries[id]
		if e == nil || e.pty == nil {
			return false
		}
		cur, r := e.pty.handoffReadiness()
		if cur != seq || !r {
			return false
		}
	}
	return true
}

// adopt takes over the sessions the previous process image handed over. It
// must run before the data lane starts, so the relay's reconnect_session finds
// every session here instead of earning a session_gone. The agents are never
// signalled, resized or re-bootstrapped.
func (sm *SessionManager) adopt(ctx context.Context, resume *handoffResume) {
	for _, s := range resume.State.Sessions {
		f := resume.PTYs[s.ID]
		if f == nil {
			sm.logError("handoff_adopt_failed", "session_id", s.ID, "error", "no PTY handed over")
			continue
		}
		ag, hp := adoptSessionAgent(f, s.Pid, s.Exited)
		if ag == nil {
			sm.logError("handoff_adopt_failed", "session_id", s.ID, "error", errHandoffUnsupported)
			continue
		}
		name := s.Name
		if name == "" {
			name = s.ID
		}
		agCfg := sessionPtyConfig(sm.agentCfg, nil, s.Cols, s.Rows)
		task := &agentfleet.BasicTask{TaskID: s.ID, TaskName: name, Cmd: s.Command}
		r := agentfleet.NewRunner(task, ag, sm.fleetCfg, agCfg)

		writer := newSessionWriter(ctx, nil, sm.sessionBufBytes)
		writer.seed(s.Buffered)
		entry := newSessionEntry(r, writer, nil, s.Token, s.Cols, s.Rows)
		entry.pty = hp
		entry.name = name
		entry.command = s.Command
		entry.startedAt = s.StartedAt
		entry.adopted = true
		// Output before Start: the PTY may already hold output, and a runner's
		// default sink discards it.
		r.SetOutput(writer)
		r.Start()
		if err := sm.fleet.Add(ctx, r); err != nil {
			// Not shown in the TUI, but still served: an adopted agent is never
			// dropped because of the session limit.
			sm.logWarn("handoff_fleet_add_failed", "session_id", s.ID, "error", err)
		}

		sm.mu.Lock()
		sm.sessions[s.ID] = entry
		sm.mu.Unlock()

		go sm.watchExit(ctx, entry, s.ID)
		// The relay's reconnect_session normally re-binds the lane first; this
		// covers a relay frame that is late or lost.
		sm.startReconnect(ctx, entry, s.ID)
		sm.logInfo("handoff_adopted", "session_id", s.ID, "pid", s.Pid, "exited", s.Exited, "buffered_bytes", len(s.Buffered))
	}
}

// awaitFinalLane waits until entry has a lane (bindReattach has flushed the
// buffer into it), finalLaneWait passes, or ctx ends.
func (sm *SessionManager) awaitFinalLane(ctx context.Context, entry *sessionEntry, sessionID string) {
	if entry.currentConn() != nil {
		return
	}
	timeout := time.NewTimer(sm.finalLaneWait)
	defer timeout.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timeout.C:
			sm.logWarn("session_final_output_undelivered", "session_id", sessionID, "buffered_bytes", entry.writer.buffered())
			return
		case <-tick.C:
			if entry.currentConn() != nil {
				return
			}
		}
	}
}

// handOver hands every live session to the just-upgraded binary and execs it.
// The sessions keep running throughout: nothing here stops, signals or resizes
// an agent. It returns only if the hand-over fails.
//
// After the pause, a snapshot is taken only when no output is in transit, and
// kept only if no read landed while the state file was written; otherwise it
// is retaken. Once every terminal reports ready no read can start any more,
// so output the agents print from then on stays in their PTYs for the next
// process image.
//
// Once the readers are paused there is no way back, so every failure that
// can be worked around is: a state file that cannot be written is retried
// without the buffered output (losing scrollback rather than agents), and an
// exec that fails puts the previous binary back (rollback, if non-nil) and
// hands the sessions to it instead.
func handOver(sm *SessionManager, base handoffState, rollback func() error, log *slog.Logger) (err error) {
	logHandoff(log, slog.LevelInfo, "auto_upgrade_handoff_started", "sessions", len(sm.liveEntries()), "from", base.FromVersion)
	sm.pauseForHandoff(handoffPauseTimeout)

	for attempt := 1; ; attempt++ {
		sessions, ptys, seqs, ready := sm.handoffSnapshot()
		last := attempt >= handoffSnapshotAttempts
		if !ready && !last {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		state := base
		state.WrittenAt = time.Now().UTC()
		state.Sessions = sessions
		f, err := writeHandoffWithFallback(&state, log)
		if err != nil {
			return err
		}
		if !sm.handoffUnchanged(seqs) {
			if !last {
				_ = f.Close()
				time.Sleep(20 * time.Millisecond)
				continue
			}
			logHandoff(log, slog.LevelWarn, "auto_upgrade_handoff_unsettled", "attempts", attempt)
		}
		return execWithFallback(f, ptys, rollback, log)
	}
}

// writeHandoffWithFallback writes the state; if that fails (TMPDIR full or
// not writable: every session's buffer is in it) it retries without the
// buffered output.
func writeHandoffWithFallback(state *handoffState, log *slog.Logger) (f *os.File, err error) {
	f, err = writeHandoffState(state)
	if err == nil {
		return f, nil
	}
	logHandoff(log, slog.LevelWarn, "auto_upgrade_handoff_write_failed", "error", err, "retry", "without buffered output")
	lean := *state
	lean.Sessions = make([]handoffSession, len(state.Sessions))
	for i, s := range state.Sessions {
		s.Buffered = nil
		lean.Sessions[i] = s
	}
	return writeHandoffState(&lean)
}

// execWithFallback execs the new binary; if that fails, it puts the previous
// binary back and execs that instead, with the same state and PTYs: the
// running version reads its own format.
func execWithFallback(f *os.File, ptys []*os.File, rollback func() error, log *slog.Logger) (err error) {
	err = execHandoff(f, ptys)
	if rollback == nil {
		return err
	}
	logHandoff(log, slog.LevelError, "auto_upgrade_handoff_exec_failed", "error", err, "fallback", "previous binary")
	if rerr := rollback(); rerr != nil {
		logHandoff(log, slog.LevelError, "auto_upgrade_rollback_failed", "error", rerr)
		return err
	}
	return execHandoff(f, ptys)
}

// commitHandoffUpgrade removes the previous binary that a hand-over kept for
// a fallback, now that this process has adopted the sessions. It removes only
// a backup named the way upgrade.Stage names it ("."+name+".old"), beside
// this binary; one already gone (a rolled-back hand-over) is fine.
func commitHandoffUpgrade(backup string, log *slog.Logger) {
	if backup == "" {
		return
	}
	exe := resolvePath(startupExecutable)
	want := filepath.Join(filepath.Dir(exe), "."+filepath.Base(exe)+".old")
	got := filepath.Join(resolvePath(filepath.Dir(backup)), filepath.Base(backup))
	if got != want {
		logHandoff(log, slog.LevelWarn, "auto_upgrade_backup_ignored", "path", backup, "expected", want)
		return
	}
	if err := os.Remove(backup); err != nil && !errors.Is(err, os.ErrNotExist) {
		logHandoff(log, slog.LevelWarn, "auto_upgrade_backup_remove_failed", "path", backup, "error", err)
		return
	}
	logHandoff(log, slog.LevelInfo, "auto_upgrade_committed")
}

// resolvePath is p with symlinks resolved, or p cleaned if that fails.
func resolvePath(p string) (resolved string) {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

func logHandoff(log *slog.Logger, level slog.Level, msg string, args ...any) {
	if log != nil {
		log.Log(context.Background(), level, msg, args...)
	}
}
