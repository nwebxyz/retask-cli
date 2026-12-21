// internal/cmd/sandbox/autoupgrade.go
package sandbox

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/nwebxyz/retask-cli/internal/cmd/upgrade"
)

// autoUpgradeMinInterval is the shortest allowed --auto-upgrade check
// interval. It exists mainly to reject 0: elsewhere in this command a bare
// "0" means "act immediately" (--older-than 0 wipes everything right now),
// which would be a confusing reading of an interval that instead ends up
// meaning "check continuously" — hammering the GitHub API on every tick.
// Disabling is spelled "off", not a tiny or zero interval.
const autoUpgradeMinInterval = time.Minute

// parseAutoUpgrade parses the --auto-upgrade flag, which additionally accepts
// "off" on top of the plain duration syntax parseDuration already handles —
// the same shape as --retention. The duration doubles as the recurring check
// interval once connect is running; the initial check is a separate explicit
// first step run before any interval has elapsed.
func parseAutoUpgrade(s string) (interval time.Duration, enabled bool, err error) {
	if strings.EqualFold(strings.TrimSpace(s), "off") {
		return 0, false, nil
	}
	d, err := parseDuration(s)
	if err != nil {
		return 0, false, err
	}
	if d < autoUpgradeMinInterval {
		return 0, false, fmt.Errorf(`invalid --auto-upgrade %q: minimum check interval is 1m; use "off" to disable auto-upgrade`, s)
	}
	return d, true, nil
}

// autoUpgradeRetryInterval is how soon a check deferred because a session is
// still starting runs again: session creation takes seconds to minutes, so a
// full --auto-upgrade interval would be far too long to wait.
const autoUpgradeRetryInterval = 30 * time.Second

// stagedUpgrade is a release already written over the running binary that
// can still be undone; *upgrade.Swap satisfies it.
type stagedUpgrade interface {
	Commit() error
	Rollback() error
	BackupPath() string
}

// stagedFrom adapts upgrade.Stage's result to stagedUpgrade, keeping "already
// up to date" a nil interface rather than an interface holding a nil *Swap.
func stagedFrom(s *upgrade.Swap, err error) (staged stagedUpgrade, rerr error) {
	if s == nil {
		return nil, err
	}
	return s, err
}

// autoUpgradeChecker periodically checks for a newer retask release while
// connect is running, and applies it whether or not sessions are running:
//
//   - With no live session, it restarts into the new release as before.
//   - With live sessions, it first runs the new binary's handoff-check. If that
//     passes, connect hands the running sessions over to the new release
//     across execve (see handOver); if not, the old binary is put back and the
//     sessions stay where they are.
//   - While a session is still being created it waits, and checks again after
//     retryInterval: a half-created session cannot be handed over.
//
// The checks and actions are fields, not direct calls, so tests can fake them.
type autoUpgradeChecker struct {
	interval          time.Duration
	retryInterval     time.Duration
	hasActiveSessions func() bool
	sessionsStarting  func() bool
	// freeze holds back new sessions until the restart (false while one is
	// mid-creation); thaw releases them if the upgrade is called off.
	freeze      func() bool
	thaw        func()
	logger      *slog.Logger // may be nil
	checkLatest func() (latest string, upToDate bool, err error)
	// stage applies the latest release, keeping the old binary for a
	// rollback; nil when already up to date.
	stage func() (swap stagedUpgrade, err error)
	// preflight checks the staged binary can take the running sessions over.
	preflight func() error
	// onUpgraded is called once the new binary is in place. handoff says
	// whether connect must hand its sessions over rather than stop them; then
	// swap is not yet committed: the hand-over falls back to the previous
	// binary if the exec fails, and the new process commits it.
	onUpgraded func(handoff bool, swap stagedUpgrade)
}

// upgradeSessions is what the checker needs from the session manager.
type upgradeSessions interface {
	HasActiveSessions() bool
	sessionsStarting() bool
	freezeStarts() bool
	thawStarts()
}

func newAutoUpgradeChecker(interval time.Duration, sessions upgradeSessions, preflight func() error, logger *slog.Logger, onUpgraded func(handoff bool, swap stagedUpgrade)) *autoUpgradeChecker {
	return &autoUpgradeChecker{
		interval:          interval,
		retryInterval:     autoUpgradeRetryInterval,
		hasActiveSessions: sessions.HasActiveSessions,
		sessionsStarting:  sessions.sessionsStarting,
		freeze:            sessions.freezeStarts,
		thaw:              sessions.thawStarts,
		logger:            logger,
		checkLatest:       upgrade.CheckLatestVersion,
		stage:             func() (stagedUpgrade, error) { return stagedFrom(upgrade.Stage()) },
		preflight:         preflight,
		onUpgraded:        onUpgraded,
	}
}

// Run checks every interval until ctx is cancelled, or after retryInterval
// when a check was deferred. Unlike the retention sweeper, it does not also
// check immediately at startup: connect's caller already runs the upgrade as
// an explicit first step before this loop starts.
func (c *autoUpgradeChecker) Run(ctx context.Context) {
	wait := c.interval
	for {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if c.once() {
			wait = c.retryInterval
		} else {
			wait = c.interval
		}
	}
}

// once runs one check. retrySoon asks Run to check again after retryInterval
// instead of a full interval.
func (c *autoUpgradeChecker) once() (retrySoon bool) {
	latest, upToDate, err := c.checkLatest()
	if err != nil {
		c.logWarn("auto_upgrade_check_failed", "error", err)
		return false
	}
	if upToDate {
		return false
	}
	if c.sessionsStarting() {
		c.logInfo("auto_upgrade_deferred", "latest", latest, "reason", "session starting")
		return true
	}
	swap, err := c.stage()
	if err != nil {
		c.logWarn("auto_upgrade_failed", "latest", latest, "error", err)
		return false
	}
	if swap == nil {
		return false
	}
	// Hold new sessions back from here to the restart. If one began creating
	// during the download, undo, so the binary on disk keeps matching the
	// running version, and come back soon.
	if !c.freeze() {
		c.rollback(swap, latest)
		c.logInfo("auto_upgrade_deferred", "latest", latest, "reason", "session starting")
		return true
	}
	handoff := c.hasActiveSessions()
	if handoff {
		if err := c.preflight(); err != nil {
			rerr := swap.Rollback()
			c.thaw()
			c.logWarn("auto_upgrade_handoff_unsupported", "latest", latest, "error", err, "rollback_error", rerr)
			return false
		}
		// Not committed here: the hand-over falls back to the previous binary
		// if the exec fails, and the new process commits once it has adopted.
	} else if err := swap.Commit(); err != nil {
		c.logWarn("auto_upgrade_commit_failed", "latest", latest, "error", err)
	}
	c.logInfo("auto_upgrade_applied", "version", latest, "handoff", handoff)
	if c.onUpgraded != nil {
		c.onUpgraded(handoff, swap)
	}
	return false
}

func (c *autoUpgradeChecker) rollback(swap stagedUpgrade, latest string) {
	if err := swap.Rollback(); err != nil {
		c.logWarn("auto_upgrade_rollback_failed", "latest", latest, "error", err)
	}
}

func (c *autoUpgradeChecker) logInfo(msg string, args ...any) {
	if c.logger != nil {
		c.logger.Info(msg, args...)
	}
}

func (c *autoUpgradeChecker) logWarn(msg string, args ...any) {
	if c.logger != nil {
		c.logger.Warn(msg, args...)
	}
}

// restartArgv builds what restartSelf needs to hand off to the just-upgraded
// binary: its resolved path, followed by the exact arguments this process was
// started with (so any flag a caller appended later, like --profile, survives
// the restart untouched), and the current environment. It is split out from
// restartSelf so the argv/env construction can be unit-tested independent of
// the platform-specific restart mechanism (execve on Unix, spawn+exit on
// Windows — see restart_unix.go / restart_windows.go).
// startupExecutable is this binary's path, resolved once as the process
// starts, before any upgrade can touch the file. It must not be re-resolved
// later: on Linux os.Executable re-reads /proc/self/exe, which follows the
// running inode, so once Stage has renamed the running binary aside it names
// the backup (and, after Commit removes that, a file that no longer exists).
// It is a var so tests can point it elsewhere.
var startupExecutable, startupExecutableErr = os.Executable()

func restartArgv() (path string, argv []string, env []string, err error) {
	path, err = startupExecutable, startupExecutableErr
	if err != nil {
		return "", nil, nil, fmt.Errorf("auto-upgrade: locate running binary: %w", err)
	}
	argv = append([]string{path}, os.Args[1:]...)
	return path, argv, os.Environ(), nil
}
