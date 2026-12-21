package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nwebxyz/retask-cli/internal/flags"
)

func TestParseAutoUpgrade(t *testing.T) {
	tests := []struct {
		in   string
		want time.Duration
	}{
		{"1m", time.Minute}, // the floor
		{"1h", time.Hour},
		{"30m", 30 * time.Minute},
		{"1d", 24 * time.Hour},
		{" 2h ", 2 * time.Hour},
	}
	for _, tc := range tests {
		got, enabled, err := parseAutoUpgrade(tc.in)
		require.NoError(t, err, "in=%q", tc.in)
		assert.True(t, enabled, "in=%q", tc.in)
		assert.Equal(t, tc.want, got, "in=%q", tc.in)
	}

	for _, in := range []string{"off", "OFF", " off "} {
		_, enabled, err := parseAutoUpgrade(in)
		require.NoError(t, err, "in=%q", in)
		assert.False(t, enabled, "in=%q should disable auto-upgrade", in)
	}
}

func TestParseAutoUpgradeRejectsUnknown(t *testing.T) {
	for _, in := range []string{"", "true", "false", "on", "1", "yes"} {
		_, _, err := parseAutoUpgrade(in)
		assert.Error(t, err, "in=%q should be rejected", in)
	}
}

func TestParseAutoUpgradeRejectsBelowMinimum(t *testing.T) {
	// 0 already means "act immediately" for --older-than; allowing it (or
	// anything under the 1m floor) here too would make a small interval mean
	// "check continuously". Disabling is spelled "off".
	for _, in := range []string{"0", "0h", "1s", "30s", "59s", "999ms"} {
		_, _, err := parseAutoUpgrade(in)
		assert.ErrorContains(t, err, "minimum check interval is 1m", "in=%q", in)
	}
}

func TestConnectAutoUpgradeFlagDefault(t *testing.T) {
	cmd := newConnectCommand(&flags.Global{})
	f := cmd.Flags().Lookup("auto-upgrade")
	require.NotNil(t, f, "--auto-upgrade must be registered")
	assert.Equal(t, "1h", f.DefValue, "auto-upgrade defaults to an hourly check")
}

// --- autoUpgradeChecker.once() ---

// fakeStaged records what the checker did with a staged release.
type fakeStaged struct{ committed, rolledBack bool }

func (f *fakeStaged) Commit() error      { f.committed = true; return nil }
func (f *fakeStaged) Rollback() error    { f.rolledBack = true; return nil }
func (f *fakeStaged) BackupPath() string { return "/opt/retask/.retask.old" }

// checkerProbe is a checker wired to fakes: a newer release is available, no
// session is active or starting, the pre-flight passes. Tests flip what they
// need and read back what happened.
type checkerProbe struct {
	c              *autoUpgradeChecker
	staged         *fakeStaged
	stageCalls     int
	preflightCalls int
	frozen         bool
	thawed         bool
	upgraded       []bool // handoff flag of each onUpgraded call
	swaps          []stagedUpgrade
}

func newCheckerProbe(t *testing.T) *checkerProbe {
	t.Helper()
	p := &checkerProbe{staged: &fakeStaged{}}
	p.c = &autoUpgradeChecker{
		interval:          time.Hour,
		retryInterval:     autoUpgradeRetryInterval,
		hasActiveSessions: func() bool { return false },
		sessionsStarting:  func() bool { return false },
		freeze:            func() bool { p.frozen = true; return true },
		thaw:              func() { p.thawed = true },
		checkLatest:       func() (string, bool, error) { return "9.9.9", false, nil },
		stage: func() (stagedUpgrade, error) {
			p.stageCalls++
			return p.staged, nil
		},
		preflight: func() error {
			p.preflightCalls++
			return nil
		},
		onUpgraded: func(handoff bool, swap stagedUpgrade) {
			p.upgraded = append(p.upgraded, handoff)
			p.swaps = append(p.swaps, swap)
		},
	}
	return p
}

func TestAutoUpgradeOnceRestartsPlainWhenNoActiveSessions(t *testing.T) {
	p := newCheckerProbe(t)

	assert.False(t, p.c.once())
	assert.Equal(t, 0, p.preflightCalls, "with no session to hand over, restart exactly as before")
	assert.True(t, p.staged.committed)
	assert.Equal(t, []bool{false}, p.upgraded, "a plain restart")
}

func TestAutoUpgradeOnceHandsOffWhenSessionsActive(t *testing.T) {
	p := newCheckerProbe(t)
	p.c.hasActiveSessions = func() bool { return true }

	assert.False(t, p.c.once())
	assert.Equal(t, 1, p.preflightCalls, "the new binary must prove it can take the sessions over")
	assert.False(t, p.staged.committed, "keep the previous binary: a failed exec falls back to it, and the new process removes it")
	assert.Equal(t, []bool{true}, p.upgraded, "running sessions no longer block the upgrade: hand them over")
	assert.Equal(t, []stagedUpgrade{p.staged}, p.swaps, "the hand-over needs the swap to fall back")
}

func TestAutoUpgradeOnceRollsBackWhenPreflightFails(t *testing.T) {
	p := newCheckerProbe(t)
	p.c.hasActiveSessions = func() bool { return true }
	p.c.preflight = func() error { return errors.New("exit status 1") }

	assert.False(t, p.c.once(), "an unusable release is not retried before the next interval")
	assert.True(t, p.staged.rolledBack, "the old binary must go back in place")
	assert.False(t, p.staged.committed)
	assert.Empty(t, p.upgraded, "sessions stay with the current version")
}

func TestAutoUpgradeOnceDefersWhileSessionStarting(t *testing.T) {
	p := newCheckerProbe(t)
	p.c.sessionsStarting = func() bool { return true }

	assert.True(t, p.c.once(), "retry soon, not a full interval later")
	assert.Equal(t, 0, p.stageCalls, "a session mid-creation cannot be handed over: do not even download")
	assert.Empty(t, p.upgraded)
}

// A session that began creating during the download (freezing fails) defers
// the upgrade; the binary on disk must keep matching the running version.
func TestAutoUpgradeOnceRollsBackWhenFreezeFails(t *testing.T) {
	p := newCheckerProbe(t)
	p.c.freeze = func() bool { return false }

	assert.True(t, p.c.once(), "retry soon")
	assert.True(t, p.staged.rolledBack)
	assert.Empty(t, p.upgraded)
}

// New sessions are held back from before the pre-flight to the restart, so a
// session cannot start (and then be aborted) while the upgrade is under way.
func TestAutoUpgradeOnceFreezesStartsBeforeHandingOff(t *testing.T) {
	p := newCheckerProbe(t)
	p.c.hasActiveSessions = func() bool { return true }
	p.c.preflight = func() error {
		assert.True(t, p.frozen, "starts must already be held back while the pre-flight runs")
		return nil
	}

	assert.False(t, p.c.once())
	assert.Equal(t, []bool{true}, p.upgraded)
	assert.False(t, p.thawed, "connect restarts: held-back sessions go to the new process")
}

func TestAutoUpgradeOnceThawsWhenPreflightFails(t *testing.T) {
	p := newCheckerProbe(t)
	p.c.hasActiveSessions = func() bool { return true }
	p.c.preflight = func() error { return errors.New("exit status 1") }

	assert.False(t, p.c.once())
	assert.True(t, p.staged.rolledBack)
	assert.True(t, p.thawed, "no upgrade after all: held-back sessions must start here")
}

func TestAutoUpgradeOnceNoopsWhenStageFindsNothing(t *testing.T) {
	p := newCheckerProbe(t)
	p.c.stage = func() (stagedUpgrade, error) { return nil, nil }

	assert.False(t, p.c.once())
	assert.Empty(t, p.upgraded)
}

func TestAutoUpgradeOnceNoopsWhenAlreadyUpToDate(t *testing.T) {
	p := newCheckerProbe(t)
	p.c.checkLatest = func() (string, bool, error) { return "1.0.0", true, nil }

	assert.False(t, p.c.once())
	assert.Equal(t, 0, p.stageCalls, "must not download when already up to date")
	assert.Empty(t, p.upgraded)
}

func TestAutoUpgradeOnceSurvivesCheckError(t *testing.T) {
	p := newCheckerProbe(t)
	p.c.checkLatest = func() (string, bool, error) { return "", false, fmt.Errorf("network down") }

	assert.NotPanics(t, func() { assert.False(t, p.c.once()) })
	assert.Equal(t, 0, p.stageCalls)
}

func TestAutoUpgradeOnceSurvivesStageError(t *testing.T) {
	p := newCheckerProbe(t)
	p.c.stage = func() (stagedUpgrade, error) { return nil, fmt.Errorf("download failed") }

	assert.NotPanics(t, func() { assert.False(t, p.c.once()) })
	assert.Empty(t, p.upgraded, "must not restart when the upgrade itself failed")
}

func TestStagedFromUpToDateIsNilInterface(t *testing.T) {
	s, err := stagedFrom(nil, nil)
	require.NoError(t, err)
	assert.True(t, s == nil, "a nil *upgrade.Swap must not become a non-nil interface")
}

func TestAutoUpgradeRunRetriesSoonAfterDeferral(t *testing.T) {
	var checks atomic.Int32
	p := newCheckerProbe(t)
	p.c.interval = 200 * time.Millisecond
	p.c.retryInterval = 10 * time.Millisecond
	p.c.sessionsStarting = func() bool { return true }
	p.c.checkLatest = func() (string, bool, error) {
		checks.Add(1)
		return "9.9.9", false, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.c.Run(ctx)

	// First check at 200ms; each deferral re-checks 10ms later. Waiting the
	// full interval instead would allow only one check before 400ms.
	assert.Eventually(t, func() bool { return checks.Load() >= 3 }, 350*time.Millisecond, 5*time.Millisecond,
		"a deferral must re-check after retryInterval, not a full interval")
}

// --- restartArgv ---

func TestRestartArgvPreservesOriginalArgsAndEnv(t *testing.T) {
	path, argv, env, err := restartArgv()
	require.NoError(t, err)

	assert.NotEmpty(t, path, "must resolve the running binary's path")
	require.Len(t, argv, len(os.Args), "argv must be argv0 + the original args, nothing more or less")
	assert.Equal(t, path, argv[0], "argv0 must be the resolved binary path, not os.Args[0]")
	assert.Equal(t, os.Args[1:], argv[1:], "restart must replay the exact arguments this process was started with, e.g. --profile")
	assert.Equal(t, os.Environ(), env)
}

// --- SessionManager.HasActiveSessions ---

func TestHasActiveSessionsReportsAnyLiveSession(t *testing.T) {
	sm := newTestSessionManager(t, t.TempDir())
	assert.False(t, sm.HasActiveSessions(), "no sessions yet")

	sm.sessions["sess-a"] = &sessionEntry{}
	assert.True(t, sm.HasActiveSessions(), "one live session is enough to count as active")
}

// The restart and hand-over exec must use the path this binary was started
// from. On Linux os.Executable re-reads /proc/self/exe, which follows the
// running inode: once Stage renames the running binary aside, it names the
// backup, which Commit then deletes.
func TestRestartArgvUsesPathResolvedAtStartup(t *testing.T) {
	saved := startupExecutable
	t.Cleanup(func() { startupExecutable = saved })
	startupExecutable = "/opt/retask/bin/retask"

	path, argv, _, err := restartArgv()
	require.NoError(t, err)
	assert.Equal(t, "/opt/retask/bin/retask", path)
	assert.Equal(t, "/opt/retask/bin/retask", argv[0])
}
