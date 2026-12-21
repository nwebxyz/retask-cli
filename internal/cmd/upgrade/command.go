package upgrade

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	update "github.com/inconshreveable/go-update"
	"github.com/spf13/cobra"
	"github.com/nwebxyz/retask-cli/internal/flags"
	"github.com/nwebxyz/retask-cli/internal/version"
)

// githubAPI is a var, not a const, so tests can point it at a fake server.
var githubAPI = "https://api.github.com/repos/nwebxyz/retask-cli/releases/latest"

type githubRelease struct {
	TagName string        `json:"tag_name"`
	Assets  []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type progressReader struct {
	r     io.Reader
	total int64
	read  int64
	name  string
	isTTY bool
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.read += int64(n)
	if p.isTTY {
		if p.total > 0 {
			pct := p.read * 100 / p.total
			fmt.Fprintf(os.Stderr, "\rDownloading %s... %s / %s (%d%%)",
				p.name, formatBytes(p.read), formatBytes(p.total), pct)
		} else {
			fmt.Fprintf(os.Stderr, "\rDownloading %s... %s", p.name, formatBytes(p.read))
		}
	}
	return n, err
}

func formatBytes(b int64) string {
	const mb = 1024 * 1024
	const kb = 1024
	switch {
	case b >= mb:
		return fmt.Sprintf("%.1f MB", float64(b)/float64(mb))
	case b >= kb:
		return fmt.Sprintf("%.0f KB", float64(b)/float64(kb))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func stderrIsTTY() bool {
	fi, err := os.Stderr.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// NewCommand returns the upgrade cobra command. gf is accepted for API
// consistency with other commands but is not used.
func NewCommand(gf *flags.Global) *cobra.Command {
	return &cobra.Command{
		Use:   "upgrade",
		Short: "Upgrade retask to the latest version",
		Long: `Fetch the latest release from GitHub and replace the running binary.

Usage example:
  retask upgrade

Requires write permission to the directory containing the retask binary.
If permission is denied, retry with sudo.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, err := Run()
			return err
		},
	}
}

// CheckLatestVersion reports the latest published release version and whether
// the running binary is already on it. It only hits the GitHub API — no
// download or apply — so callers can poll cheaply (e.g. an hourly
// auto-upgrade check) before committing to a full Run.
func CheckLatestVersion() (latest string, upToDate bool, err error) {
	rel, err := fetchLatestRelease()
	if err != nil {
		return "", false, err
	}
	latest = strings.TrimPrefix(rel.TagName, "v")
	return latest, latest == version.Version, nil
}

// Run fetches the latest release and, if it is newer than the running
// binary, downloads and applies it in place. didUpgrade reports whether a new
// binary was applied, so callers that need the new code to take effect (e.g.
// re-executing the process) know whether a restart is actually warranted.
func Run() (didUpgrade bool, err error) {
	if version.Version == "dev" {
		return false, fmt.Errorf("upgrade: cannot upgrade a dev build")
	}

	rel, err := fetchLatestRelease()
	if err != nil {
		return false, fmt.Errorf("upgrade: failed to fetch latest release: %w", err)
	}

	latest := strings.TrimPrefix(rel.TagName, "v")

	if latest == version.Version {
		fmt.Printf("retask v%s is already up to date\n", version.Version)
		return false, nil
	}

	fmt.Printf("retask v%s → v%s\n", version.Version, latest)

	binary, err := fetchVerifiedBinary(rel, latest, stderrIsTTY())
	if err != nil {
		return false, err
	}

	if err := update.Apply(bytes.NewReader(binary), update.Options{}); err != nil {
		if strings.Contains(err.Error(), "permission denied") {
			return false, fmt.Errorf("upgrade: %s (try running with sudo)", err)
		}
		return false, fmt.Errorf("upgrade: %w", err)
	}

	fmt.Printf("Upgraded to v%s\n", latest)
	return true, nil
}

// fetchVerifiedBinary downloads this platform's asset of rel, checks it
// against the release's sha256sums.txt and returns the extracted retask
// binary. progress shows a download meter on stderr.
func fetchVerifiedBinary(rel *githubRelease, latest string, progress bool) (binary []byte, err error) {
	asset := assetName(latest, runtime.GOOS, runtime.GOARCH)
	assetURL, checksumURL := findAssetURLs(rel.Assets, asset)
	if assetURL == "" {
		return nil, fmt.Errorf("upgrade: no release asset found for %s/%s", runtime.GOOS, runtime.GOARCH)
	}

	checksumData, err := downloadRaw(checksumURL)
	if err != nil {
		return nil, fmt.Errorf("upgrade: failed to download checksums: %w", err)
	}

	expectedChecksum, err := parseChecksum(checksumData, asset)
	if err != nil {
		return nil, fmt.Errorf("upgrade: %w", err)
	}

	data, err := downloadWithProgress(assetURL, asset, progress)
	if err != nil {
		return nil, fmt.Errorf("upgrade: failed to download: %w", err)
	}

	sum := sha256.Sum256(data)
	if !bytes.Equal(sum[:], expectedChecksum) {
		return nil, fmt.Errorf("upgrade: checksum verification failed")
	}

	if strings.HasSuffix(asset, ".zip") {
		binary, err = extractFromZip(data)
	} else {
		binary, err = extractFromTarGz(data)
	}
	if err != nil {
		return nil, fmt.Errorf("upgrade: failed to extract binary: %w", err)
	}
	return binary, nil
}

func fetchLatestRelease() (*githubRelease, error) {
	req, err := http.NewRequest("GET", githubAPI, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "retask-cli/"+version.Version)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API returned %d", resp.StatusCode)
	}

	var rel githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, err
	}
	return &rel, nil
}

func findAssetURLs(assets []githubAsset, name string) (assetURL, checksumURL string) {
	for _, a := range assets {
		switch a.Name {
		case name:
			assetURL = a.BrowserDownloadURL
		case "sha256sums.txt":
			checksumURL = a.BrowserDownloadURL
		}
	}
	return
}

func downloadRaw(url string) ([]byte, error) {
	resp, err := http.Get(url) //nolint:noctx
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

func downloadWithProgress(url, name string, tty bool) ([]byte, error) {
	resp, err := http.Get(url) //nolint:noctx
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	pr := &progressReader{
		r:     resp.Body,
		total: resp.ContentLength,
		name:  name,
		isTTY: tty,
	}
	data, err := io.ReadAll(pr)
	if tty {
		fmt.Fprintln(os.Stderr)
	}
	return data, err
}

func extractFromTarGz(data []byte) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("retask binary not found in archive")
		}
		if err != nil {
			return nil, err
		}
		if filepath.Base(hdr.Name) == "retask" {
			return io.ReadAll(tr)
		}
	}
}

func extractFromZip(data []byte) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	for _, f := range zr.File {
		if filepath.Base(f.Name) == "retask.exe" {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(rc)
		}
	}
	return nil, fmt.Errorf("retask.exe not found in archive")
}

func assetName(ver, goos, goarch string) string {
	ext := ".tar.gz"
	if goos == "windows" {
		ext = ".zip"
	}
	return fmt.Sprintf("retask_%s_%s_%s%s", ver, goos, goarch, ext)
}

func parseChecksum(data []byte, filename string) ([]byte, error) {
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == filename {
			return hex.DecodeString(fields[0])
		}
	}
	return nil, fmt.Errorf("checksum not found for %s", filename)
}
