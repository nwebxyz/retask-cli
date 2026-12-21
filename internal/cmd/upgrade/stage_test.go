package upgrade

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withFakeRelease serves a complete release — metadata, a tar.gz asset for
// this platform holding binary as "retask", and sha256sums.txt — from one test
// server, and points githubAPI at it.
func withFakeRelease(t *testing.T, ver string, binary []byte) {
	t.Helper()
	asset := assetName(ver, runtime.GOOS, runtime.GOARCH)

	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "retask", Mode: 0o755, Size: int64(len(binary))}))
	_, err := tw.Write(binary)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	sum := sha256.Sum256(archive.Bytes())
	sums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), asset)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/asset":
			_, _ = w.Write(archive.Bytes())
		case "/sums":
			_, _ = w.Write([]byte(sums))
		default:
			_ = json.NewEncoder(w).Encode(githubRelease{
				TagName: "v" + ver,
				Assets: []githubAsset{
					{Name: asset, BrowserDownloadURL: srv.URL + "/asset"},
					{Name: "sha256sums.txt", BrowserDownloadURL: srv.URL + "/sums"},
				},
			})
		}
	}))
	t.Cleanup(srv.Close)

	orig := githubAPI
	githubAPI = srv.URL + "/release"
	t.Cleanup(func() { githubAPI = orig })
}

// withTargetBinary points executablePath at a temp file holding content, so
// Stage replaces it instead of the test binary.
func withTargetBinary(t *testing.T, content string) (path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "retask")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o755))
	orig := executablePath
	executablePath = func() (string, error) { return path, nil }
	t.Cleanup(func() { executablePath = orig })
	return path
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

func TestStageAppliesAndKeepsBackup(t *testing.T) {
	withVersion(t, "1.0.0")
	withFakeRelease(t, "9.9.9", []byte("NEW"))
	target := withTargetBinary(t, "OLD")

	swap, err := Stage()
	require.NoError(t, err)
	require.NotNil(t, swap)

	assert.Equal(t, "9.9.9", swap.Version)
	assert.Equal(t, "NEW", readFile(t, target), "the new release must be in place")
	assert.Equal(t, "OLD", readFile(t, swap.backup), "the replaced binary must be kept for a rollback")
}

func TestSwapRollbackRestoresOldBinary(t *testing.T) {
	withVersion(t, "1.0.0")
	withFakeRelease(t, "9.9.9", []byte("NEW"))
	target := withTargetBinary(t, "OLD")

	swap, err := Stage()
	require.NoError(t, err)
	require.NoError(t, swap.Rollback())

	assert.Equal(t, "OLD", readFile(t, target), "rollback must put the previous binary back")
	_, err = os.Stat(swap.backup)
	assert.True(t, os.IsNotExist(err), "the backup moves back into place, so it no longer exists beside it")
}

func TestSwapCommitRemovesBackup(t *testing.T) {
	withVersion(t, "1.0.0")
	withFakeRelease(t, "9.9.9", []byte("NEW"))
	target := withTargetBinary(t, "OLD")

	swap, err := Stage()
	require.NoError(t, err)
	require.NoError(t, swap.Commit())

	assert.Equal(t, "NEW", readFile(t, target))
	_, err = os.Stat(swap.backup)
	assert.True(t, os.IsNotExist(err), "commit must remove the backup")
}

func TestStageUpToDateReturnsNilSwap(t *testing.T) {
	withVersion(t, "1.0.0")
	withFakeRelease(t, "1.0.0", []byte("NEW"))
	target := withTargetBinary(t, "OLD")

	swap, err := Stage()
	require.NoError(t, err)
	assert.Nil(t, swap, "nothing to apply when already on the latest release")
	assert.Equal(t, "OLD", readFile(t, target), "the binary must be untouched")
}
