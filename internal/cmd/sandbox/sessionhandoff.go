package sandbox

import (
	"context"
	"log/slog"
	"os"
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
		seq, r := e.pty.handoffReadiness()
		ready = ready && r
		seqs[id] = seq
		token, cols, rows := e.reconnectParams()
		f := e.pty.ptyFile()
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
func handOver(sm *SessionManager, base handoffState, log *slog.Logger) (err error) {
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
		f, err := writeHandoffFile(&state)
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
		return execWithHandoff(f, ptys)
	}
}

func logHandoff(log *slog.Logger, level slog.Level, msg string, args ...any) {
	if log != nil {
		log.Log(context.Background(), level, msg, args...)
	}
}
