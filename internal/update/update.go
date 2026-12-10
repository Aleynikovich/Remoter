// Package update keeps a Remoter binary current: it looks for a newer build
// on the project's GitHub releases, downloads it next to the running
// executable and swaps it in. The caller then restarts into it.
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Version is the release tag this binary was built as, stamped in by the
// release workflow with -ldflags "-X .../internal/update.Version=dev-12".
// Local builds leave it empty and never update themselves.
var Version = ""

// Repo is where releases are published.
const Repo = "aleynikovich/remoter"

// AssetName is the release file holding the binary for this platform.
func AssetName() string {
	name := fmt.Sprintf("remoter-%s-%s", runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

// Release is the part of a GitHub release the updater reads.
type Release struct {
	Tag    string  `json:"tag_name"`
	Draft  bool    `json:"draft"`
	Assets []Asset `json:"assets"`
}

// Asset is a file attached to a release.
type Asset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"` // "sha256:<hex>", when GitHub provides it
}

// Marker is the release file that only builds of the single Remoter app
// (host and viewer in one) carry. Older host-only and viewer-only builds,
// which branches that predate it may still publish, lack it, so an app
// that looks for it never turns back into one of them.
const Marker = "remoter-version.txt"

// Series is the build series of the single app.
const Series = "dev-"

// Checker finds newer releases.
type Checker struct {
	Current string // this binary's tag
	Asset   string // release file to look for
	// Marker, when set, is another file a release must carry to count.
	Marker string
	// Series, when set, skips dev builds of other series ("viewer-dev-"
	// when Series is "dev-"), so a build can move from one series to
	// another and then stay there.
	Series string
	API    string // releases endpoint; defaults to GitHub's for Repo
	// Download is where release files are, as Download/<tag>/<asset>;
	// defaults to GitHub's for Repo.
	Download string
	Client   *http.Client

	etag   string
	cached *Release
	// GitHub allows 60 API calls an hour per address without a login, and
	// every Remoter at home shares one address. Once that runs out, files
	// are looked for directly until the limit resets.
	limitedUntil time.Time
}

// AppChecker looks for newer builds of the single Remoter app for this
// platform. $REMOTER_UPDATE_API points it at a test server.
func AppChecker(client *http.Client) *Checker {
	return &Checker{
		Current: Version,
		Asset:   AssetName(),
		Marker:  Marker,
		Series:  Series,
		API:     os.Getenv("REMOTER_UPDATE_API"),
		Client:  client,
	}
}

// probeMisses is how many missing build numbers in a row end a direct look
// for newer builds. Numbers go missing when a build fails.
const probeMisses = 6

// Latest returns the newest release that carries c.Asset, or nil when this
// binary is already the newest. Releases without the asset (builds from
// branches that predate the single binary) are skipped, so they can never
// replace an updating binary with one that cannot update.
func (c *Checker) Latest(ctx context.Context) (*Release, *Asset, error) {
	if time.Now().Before(c.limitedUntil) {
		return c.probe(ctx)
	}
	api := c.API
	if api == "" {
		api = "https://api.github.com/repos/" + Repo + "/releases?per_page=100"
	}
	client := c.Client
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if c.etag != "" {
		// A 304 answer does not count against GitHub's rate limit.
		req.Header.Set("If-None-Match", c.etag)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	var newest *Release
	switch resp.StatusCode {
	case http.StatusNotModified:
		newest = c.cached
	case http.StatusOK:
		var releases []Release
		if err := json.NewDecoder(resp.Body).Decode(&releases); err != nil {
			return nil, nil, fmt.Errorf("read releases: %w", err)
		}
		// GitHub's order is not reliable (dev-16 can be listed after dev-2),
		// so take the highest dev number, or the first listed release when
		// none are dev builds.
		for i := range releases {
			r := &releases[i]
			if r.Draft || r.asset(c.Asset) == nil || !c.wants(r.Tag) {
				continue
			}
			if c.Marker != "" && r.asset(c.Marker) == nil {
				continue
			}
			if newest == nil || older(newest.Tag, r.Tag) {
				newest = r
			}
		}
		c.etag, c.cached = resp.Header.Get("ETag"), newest
	case http.StatusForbidden, http.StatusTooManyRequests:
		c.limitedUntil = time.Now().Add(time.Hour)
		if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			c.limitedUntil = time.Unix(reset, 0)
		}
		return c.probe(ctx)
	default:
		return nil, nil, fmt.Errorf("releases: %s", resp.Status)
	}
	if newest == nil || newest.Tag == c.Current || older(newest.Tag, c.Current) {
		return nil, nil, nil
	}
	return newest, newest.asset(c.Asset), nil
}

// wants reports whether tag is in the series c looks for. Tags that are
// not dev builds (version tags) always are.
func (c *Checker) wants(tag string) bool {
	series, _, ok := buildNumber(tag)
	return c.Series == "" || !ok || series == c.Series
}

// probe looks for newer builds of this series without GitHub's API: it asks
// for the release file of each next build number, which is not rate
// limited, and returns the highest one there. A build moving to another
// series (c.Series) has no number to count from, so it waits for the API.
func (c *Checker) probe(ctx context.Context) (*Release, *Asset, error) {
	series, n, ok := buildNumber(c.Current)
	if !ok || !c.wants(c.Current) {
		return nil, nil, errors.New("releases: GitHub API limit reached")
	}
	base := c.Download
	if base == "" {
		base = "https://github.com/" + Repo + "/releases/download"
	}
	client := http.DefaultClient
	if c.Client != nil {
		client = c.Client
	}
	// A file that exists answers with a redirect to where it is stored;
	// that is enough to know, so do not follow it.
	noFollow := *client
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var found *Release
	for k, misses := n+1, 0; misses < probeMisses; k++ {
		tag := series + strconv.Itoa(k)
		url := base + "/" + tag + "/" + c.Asset
		// The marker tells builds of the app from older ones of the same
		// number range.
		look := url
		if c.Marker != "" {
			look = base + "/" + tag + "/" + c.Marker
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, look, nil)
		if err != nil {
			return nil, nil, err
		}
		resp, err := noFollow.Do(req)
		if err != nil {
			return nil, nil, err
		}
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusOK || resp.StatusCode/100 == 3:
			found, misses = &Release{Tag: tag, Assets: []Asset{{Name: c.Asset, URL: url}}}, 0
		case resp.StatusCode == http.StatusNotFound:
			misses++
		default:
			return nil, nil, fmt.Errorf("releases: %s (and %s for %s)", "GitHub API limit reached", resp.Status, tag)
		}
	}
	if found == nil {
		return nil, nil, nil
	}
	return found, &found.Assets[0], nil
}

func (r *Release) asset(name string) *Asset {
	for i := range r.Assets {
		if r.Assets[i].Name == name {
			return &r.Assets[i]
		}
	}
	return nil
}

// older reports whether tag is a build numbered below current in the same
// series (dev-N for the host, viewer-dev-N for the desktop viewer), which
// happens when the newest release is deleted. Other tags are not compared.
func older(tag, current string) bool {
	s1, a, ok1 := buildNumber(tag)
	s2, b, ok2 := buildNumber(current)
	return ok1 && ok2 && s1 == s2 && a < b
}

// buildNumber splits "viewer-dev-12" into "viewer-dev-" and 12.
func buildNumber(tag string) (series string, n int, ok bool) {
	i := strings.LastIndex(tag, "dev-")
	if i < 0 {
		return "", 0, false
	}
	n, err := strconv.Atoi(tag[i+len("dev-"):])
	return tag[:i+len("dev-")], n, err == nil
}

// Install downloads asset, checks it, and swaps it in for the executable at
// exe. The running program keeps working (Windows allows renaming a running
// executable); it should restart to use the new version. tag is the release
// the asset belongs to: the new binary must report it from -version.
func Install(ctx context.Context, client *http.Client, exe string, asset *Asset, tag string) error {
	if client == nil {
		client = http.DefaultClient
	}
	newPath, _ := sidePaths(exe)
	os.Remove(newPath)
	if err := download(ctx, client, asset, newPath); err != nil {
		os.Remove(newPath)
		return err
	}
	if err := checkVersion(ctx, newPath, tag); err != nil {
		os.Remove(newPath)
		return err
	}
	oldPath, err := setAside(exe)
	if err != nil {
		os.Remove(newPath)
		return err
	}
	if err := os.Rename(exe, oldPath); err != nil {
		os.Remove(newPath)
		return fmt.Errorf("move current version aside: %w", err)
	}
	if err := os.Rename(newPath, exe); err != nil {
		os.Rename(oldPath, exe)
		os.Remove(newPath)
		return fmt.Errorf("move new version in place: %w", err)
	}
	return nil
}

// setAside returns where to keep the binary being replaced: the usual
// remoter.old.exe, or when a program still runs from the one kept there
// (Windows will not delete it: the service keeps running the build it
// started as while it updates the host), the next free remoter.old-N.exe.
func setAside(exe string) (string, error) {
	var err error
	for _, path := range oldPaths(exe) {
		if err = os.Remove(path); err == nil || errors.Is(err, os.ErrNotExist) {
			return path, nil
		}
	}
	return "", fmt.Errorf("remove previous version: %w", err)
}

// oldPaths lists where replaced binaries of exe may be kept: the place
// sidePaths names, then remoter.old-2.exe and on, for when that is in use.
func oldPaths(exe string) []string {
	ext := filepath.Ext(exe)
	base := strings.TrimSuffix(exe, ext)
	paths := []string{base + ".old" + ext}
	for n := 2; n <= 10; n++ {
		paths = append(paths, fmt.Sprintf("%s.old-%d%s", base, n, ext))
	}
	return paths
}

// sidePaths returns where the download goes and where the replaced binary
// is kept until the next start. Both keep the .exe extension so Windows
// treats them as programs.
func sidePaths(exe string) (newPath, oldPath string) {
	ext := filepath.Ext(exe)
	base := strings.TrimSuffix(exe, ext)
	return base + ".new" + ext, base + ".old" + ext
}

func download(ctx context.Context, client *http.Client, asset *Asset, dst string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.URL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: %s", asset.Name, resp.Status)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("download %s: %w", asset.Name, err)
	}
	if asset.Size > 0 && n != asset.Size {
		return fmt.Errorf("download %s: got %d bytes, want %d", asset.Name, n, asset.Size)
	}
	if want, ok := strings.CutPrefix(asset.Digest, "sha256:"); ok && hex.EncodeToString(h.Sum(nil)) != want {
		return fmt.Errorf("download %s: checksum mismatch", asset.Name)
	}
	return nil
}

// checkVersion runs the downloaded binary with -version, which proves it
// starts on this machine (and was not blocked by antivirus) before it
// replaces the working one.
func checkVersion(ctx context.Context, path, tag string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "-version")
	HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("new version does not start: %w", err)
	}
	if got := strings.TrimSpace(string(out)); got != tag {
		return fmt.Errorf("new version reports %q, want %q", got, tag)
	}
	return nil
}

// InstalledVersion runs the binary at exe with -version. Another process
// running the same file (the boot service, the background host or a viewer
// window) may have updated it already; then there is nothing to download.
func InstalledVersion(ctx context.Context, exe string) string {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-version")
	HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// Cleanup removes the binaries replaced by earlier updates. The processes
// that ran them may take a moment to exit, so it retries for a while.
func Cleanup(exe string) {
	paths := oldPaths(exe)
	for range 30 {
		left := paths[:0]
		for _, p := range paths {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				left = append(left, p)
			}
		}
		if paths = left; len(paths) == 0 {
			return
		}
		time.Sleep(time.Second)
	}
}

// Replaceable reports whether this process may swap in a new version of
// exe. A copy installed in Program Files can only be updated by the boot
// service; viewer windows and others running from it just notice when the
// service has done so.
func Replaceable(exe string) bool {
	f, err := os.CreateTemp(filepath.Dir(exe), ".remoter-update-*")
	if err != nil {
		return false
	}
	f.Close()
	os.Remove(f.Name())
	return true
}

// Executable returns the path of the running binary with symlinks resolved.
func Executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}
