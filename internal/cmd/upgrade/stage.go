package upgrade

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	update "github.com/inconshreveable/go-update"

	"github.com/nwebxyz/retask-cli/internal/version"
)

// executablePath resolves the binary Stage replaces: the running executable,
// with symlinks followed so an install that links to the real file keeps its
// link. It is a var so tests can point Stage at a scratch file.
var executablePath = func() (path string, err error) {
	path, err = os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

// Swap is a newer release already written over the running binary, with the
// binary it replaced kept beside it until Commit or Rollback.
//
// It exists for callers that may still decide not to switch: `retask sandbox
// connect` stages a release, checks the new binary can take its running
// sessions over, and only then restarts into it. Until then the swap can be
// undone, so a release that cannot take over leaves the old binary in place.
type Swap struct {
	Version string // the release now on disk, without a leading "v"

	target string // the binary that was replaced
	backup string // where the replaced binary is kept
}

// BackupPath is where the previous binary is kept until Commit or Rollback.
func (s *Swap) BackupPath() string { return s.backup }

// Commit keeps the new binary and deletes the old one.
func (s *Swap) Commit() (err error) {
	if err := os.Remove(s.backup); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("upgrade: remove previous binary: %w", err)
	}
	return nil
}

// Rollback puts the old binary back in place of the new one.
func (s *Swap) Rollback() (err error) {
	if err := os.Rename(s.backup, s.target); err != nil {
		return fmt.Errorf("upgrade: restore previous binary: %w", err)
	}
	return nil
}

// Stage downloads, verifies and applies the latest release like Run, but keeps
// the binary it replaced so the caller can still Rollback, and prints nothing:
// it runs under connect's TUI, where stray output would garble the screen.
// swap is nil when the running binary is already the latest release.
func Stage() (swap *Swap, err error) {
	if version.Version == "dev" {
		return nil, fmt.Errorf("upgrade: cannot upgrade a dev build")
	}

	rel, err := fetchLatestRelease()
	if err != nil {
		return nil, fmt.Errorf("upgrade: failed to fetch latest release: %w", err)
	}
	latest := strings.TrimPrefix(rel.TagName, "v")
	if latest == version.Version {
		return nil, nil
	}

	binary, err := fetchVerifiedBinary(rel, latest, false)
	if err != nil {
		return nil, err
	}

	target, err := executablePath()
	if err != nil {
		return nil, fmt.Errorf("upgrade: locate running binary: %w", err)
	}
	backup := filepath.Join(filepath.Dir(target), "."+filepath.Base(target)+".old")
	if err := update.Apply(bytes.NewReader(binary), update.Options{TargetPath: target, OldSavePath: backup}); err != nil {
		if rerr := update.RollbackError(err); rerr != nil {
			return nil, fmt.Errorf("upgrade: %w (restoring the previous binary also failed: %v)", err, rerr)
		}
		return nil, fmt.Errorf("upgrade: %w", err)
	}
	return &Swap{Version: latest, target: target, backup: backup}, nil
}
