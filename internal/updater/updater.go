// Package updater checks GitHub releases for newer PortPilot versions,
// verifies SHA-256 checksums, replaces the current executable atomically,
// and launches the updated process.
package updater

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	DefaultRepoOwner = "0xamirreza"
	DefaultRepoName  = "PortPilot"
	DefaultAPIBase   = "https://api.github.com"

	maxMetadataBytes = 4 << 20   // 4 MiB for release JSON and checksum text
	maxAssetBytes    = 250 << 20 // 250 MiB for AppImage or binary download
)

var defaultAllowedHosts = map[string]bool{
	"api.github.com":                       true,
	"github.com":                           true,
	"objects.githubusercontent.com":        true,
	"release-assets.githubusercontent.com": true,
}

// Asset describes a single downloadable file attached to a GitHub release.
type Asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
	Size int64  `json:"size"`
}

// Release represents the subset of GitHub's latest release JSON used by PortPilot.
type Release struct {
	TagName     string    `json:"tag_name"`
	Name        string    `json:"name"`
	HTMLURL     string    `json:"html_url"`
	Body        string    `json:"body"`
	PublishedAt time.Time `json:"published_at"`
	Draft       bool      `json:"draft"`
	Prerelease  bool      `json:"prerelease"`
	Assets      []Asset   `json:"assets"`
}

// CheckResult reports the outcome of checking GitHub for a newer release.
type CheckResult struct {
	CurrentVersion  string
	LatestVersion   string
	UpdateAvailable bool
	ReleaseURL      string
	ReleaseNotes    string
	PublishedAt     time.Time
	Asset           Asset
	ChecksumAsset   Asset
	CheckedAt       time.Time
}

// Target identifies the installed executable or AppImage to replace.
type Target struct {
	Path       string
	IsAppImage bool
}

// ProgressFunc receives downloaded byte counts and total expected size (0 if unknown).
type ProgressFunc func(downloaded, total int64)

// Client checks and downloads releases from GitHub.
type Client struct {
	HTTPClient        *http.Client
	APIBase           string
	Owner             string
	Repo              string
	UserAgent         string
	GOARCH            string
	allowInsecureHTTP bool
	allowedHosts      map[string]bool
}

// NewClient constructs a production GitHub Releases update client.
func NewClient(currentVersion string) *Client {
	ua := "PortPilot"
	if v := strings.TrimSpace(currentVersion); v != "" {
		ua = "PortPilot/" + v
	}
	c := &Client{
		APIBase:      DefaultAPIBase,
		Owner:        DefaultRepoOwner,
		Repo:         DefaultRepoName,
		UserAgent:    ua,
		GOARCH:       runtime.GOARCH,
		allowedHosts: defaultAllowedHosts,
	}
	c.HTTPClient = &http.Client{
		CheckRedirect: c.checkRedirect,
	}
	return c
}

func (c *Client) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	return c.validateURL(req.URL.String())
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{CheckRedirect: c.checkRedirect}
}

func (c *Client) validateURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if u.Host == "" {
		return errors.New("URL is missing a host")
	}
	if u.Scheme != "https" {
		if !(c.allowInsecureHTTP && u.Scheme == "http") {
			return fmt.Errorf("refusing non-HTTPS URL scheme %q", u.Scheme)
		}
	}
	hosts := c.allowedHosts
	if hosts == nil {
		hosts = defaultAllowedHosts
	}
	if !hosts[strings.ToLower(u.Hostname())] {
		return fmt.Errorf("refusing download from unexpected host %q", u.Hostname())
	}
	return nil
}

// Version is a parsed semantic version (major.minor.patch[-prerelease][+build]).
type Version struct {
	Major      int
	Minor      int
	Patch      int
	Prerelease string
}

// ParseVersion strictly parses semantic version strings with an optional leading 'v'.
func ParseVersion(raw string) (Version, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Version{}, errors.New("empty version")
	}
	if s[0] == 'v' || s[0] == 'V' {
		s = s[1:]
	}
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	var pre string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		if pre == "" {
			return Version{}, fmt.Errorf("invalid version %q: empty prerelease", raw)
		}
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return Version{}, fmt.Errorf("invalid version %q", raw)
	}
	nums := make([]int, 3)
	for i, p := range parts {
		if p == "" {
			return Version{}, fmt.Errorf("invalid version %q", raw)
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return Version{}, fmt.Errorf("invalid version %q", raw)
			}
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return Version{}, fmt.Errorf("invalid version %q: %w", raw, err)
		}
		nums[i] = n
	}
	return Version{
		Major:      nums[0],
		Minor:      nums[1],
		Patch:      nums[2],
		Prerelease: pre,
	}, nil
}

// CompareVersions compares two semantic versions.
// Returns -1 if a < b, 0 if a == b, and 1 if a > b.
func CompareVersions(a, b string) (int, error) {
	va, err := ParseVersion(a)
	if err != nil {
		return 0, err
	}
	vb, err := ParseVersion(b)
	if err != nil {
		return 0, err
	}
	switch {
	case va.Major != vb.Major:
		return cmpInt(va.Major, vb.Major), nil
	case va.Minor != vb.Minor:
		return cmpInt(va.Minor, vb.Minor), nil
	case va.Patch != vb.Patch:
		return cmpInt(va.Patch, vb.Patch), nil
	}
	if va.Prerelease == vb.Prerelease {
		return 0, nil
	}
	if va.Prerelease == "" {
		return 1, nil
	}
	if vb.Prerelease == "" {
		return -1, nil
	}
	pa := strings.Split(va.Prerelease, ".")
	pb := strings.Split(vb.Prerelease, ".")
	limit := len(pa)
	if len(pb) < limit {
		limit = len(pb)
	}
	for i := 0; i < limit; i++ {
		if pa[i] == pb[i] {
			continue
		}
		na, erra := strconv.Atoi(pa[i])
		nb, errb := strconv.Atoi(pb[i])
		switch {
		case erra == nil && errb == nil:
			return cmpInt(na, nb), nil
		case erra == nil:
			return -1, nil
		case errb == nil:
			return 1, nil
		case pa[i] < pb[i]:
			return -1, nil
		default:
			return 1, nil
		}
	}
	return cmpInt(len(pa), len(pb)), nil
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// ResolveTarget finds the AppImage or binary path representing the running app.
func ResolveTarget() (Target, error) {
	if appimage := strings.TrimSpace(os.Getenv("APPIMAGE")); appimage != "" {
		abs, err := filepath.Abs(appimage)
		if err != nil {
			return Target{}, fmt.Errorf("resolve APPIMAGE path: %w", err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return Target{}, fmt.Errorf("stat APPIMAGE: %w", err)
		}
		if !info.Mode().IsRegular() {
			return Target{}, fmt.Errorf("APPIMAGE path %q is not a regular file", abs)
		}
		return Target{Path: abs, IsAppImage: true}, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return Target{}, fmt.Errorf("locate executable: %w", err)
	}
	if strings.HasSuffix(exe, " (deleted)") {
		return Target{}, errors.New("current executable was deleted; restart PortPilot before updating")
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err == nil {
		exe = resolved
	}
	abs, err := filepath.Abs(exe)
	if err != nil {
		return Target{}, fmt.Errorf("resolve executable path: %w", err)
	}
	return Target{Path: abs, IsAppImage: false}, nil
}

// Check queries GitHub for the latest stable release and compares it with currentVersion.
func (c *Client) Check(ctx context.Context, currentVersion string) (CheckResult, error) {
	if _, err := ParseVersion(currentVersion); err != nil {
		return CheckResult{}, fmt.Errorf("current version: %w", err)
	}
	apiBase := strings.TrimRight(c.APIBase, "/")
	if apiBase == "" {
		apiBase = DefaultAPIBase
	}
	owner := c.Owner
	if owner == "" {
		owner = DefaultRepoOwner
	}
	repo := c.Repo
	if repo == "" {
		repo = DefaultRepoName
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases/latest", apiBase, url.PathEscape(owner), url.PathEscape(repo))
	if err := c.validateURL(endpoint); err != nil {
		return CheckResult{}, err
	}

	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(checkCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return CheckResult{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return CheckResult{}, fmt.Errorf("failed to reach GitHub: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return CheckResult{}, errors.New("no published GitHub release was found")
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return CheckResult{}, fmt.Errorf("GitHub API rate limit reached (HTTP %d); try again later", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return CheckResult{}, fmt.Errorf("GitHub API returned HTTP %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	if err != nil {
		return CheckResult{}, fmt.Errorf("read release response: %w", err)
	}
	if len(raw) > maxMetadataBytes {
		return CheckResult{}, errors.New("GitHub release metadata exceeded size limit")
	}
	var rel Release
	if err := json.Unmarshal(raw, &rel); err != nil {
		return CheckResult{}, fmt.Errorf("parse GitHub release: %w", err)
	}
	if rel.Draft || rel.Prerelease {
		return CheckResult{}, errors.New("latest GitHub release is not a stable release")
	}
	if strings.TrimSpace(rel.TagName) == "" {
		return CheckResult{}, errors.New("latest GitHub release is missing a tag name")
	}

	cmp, err := CompareVersions(rel.TagName, currentVersion)
	if err != nil {
		return CheckResult{}, fmt.Errorf("release version %q: %w", rel.TagName, err)
	}

	res := CheckResult{
		CurrentVersion:  currentVersion,
		LatestVersion:   rel.TagName,
		UpdateAvailable: cmp > 0,
		ReleaseURL:      rel.HTMLURL,
		ReleaseNotes:    trimNotes(rel.Body, 400),
		PublishedAt:     rel.PublishedAt,
		CheckedAt:       time.Now(),
	}

	if res.UpdateAvailable {
		isAppImage := strings.TrimSpace(os.Getenv("APPIMAGE")) != ""
		goarch := c.GOARCH
		if goarch == "" {
			goarch = runtime.GOARCH
		}
		asset, sumAsset := selectAssets(rel.Assets, goarch, isAppImage)
		res.Asset = asset
		res.ChecksumAsset = sumAsset
	}
	return res, nil
}

func trimNotes(body string, maxLen int) string {
	s := strings.TrimSpace(body)
	if s == "" || maxLen <= 0 {
		return ""
	}
	lines := strings.Split(s, "\n")
	var kept []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		kept = append(kept, line)
		if len(kept) >= 4 {
			break
		}
	}
	out := strings.Join(kept, "\n")
	if len(out) > maxLen {
		out = strings.TrimSpace(out[:maxLen]) + "..."
	}
	return out
}

func selectAssets(assets []Asset, goarch string, isAppImage bool) (Asset, Asset) {
	var appImageName, rawName string
	switch goarch {
	case "amd64":
		appImageName = "PortPilot-x86_64.AppImage"
		rawName = "portpilot-linux-amd64"
	case "arm64":
		appImageName = "PortPilot-aarch64.AppImage"
		rawName = "portpilot-linux-arm64"
	default:
		return Asset{}, Asset{}
	}

	byName := make(map[string]Asset, len(assets))
	for _, a := range assets {
		byName[a.Name] = a
	}

	var chosen Asset
	if isAppImage {
		chosen = byName[appImageName]
	} else {
		if raw, ok := byName[rawName]; ok {
			chosen = raw
		} else if app, ok := byName[appImageName]; ok {
			chosen = app
		}
	}
	if chosen.URL == "" {
		return Asset{}, Asset{}
	}

	if sum, ok := byName[chosen.Name+".sha256"]; ok && sum.URL != "" {
		return chosen, sum
	}
	if sum, ok := byName["SHA256SUMS"]; ok && sum.URL != "" {
		return chosen, sum
	}
	return chosen, Asset{}
}

// DownloadAndInstall fetches the verified release asset and replaces target atomically.
func (c *Client) DownloadAndInstall(ctx context.Context, res CheckResult, target Target, progress ProgressFunc) error {
	if !res.UpdateAvailable {
		return errors.New("no newer version is available")
	}
	if res.Asset.URL == "" || res.Asset.Name == "" {
		return fmt.Errorf("release %s has no downloadable package for %s", res.LatestVersion, runtime.GOARCH)
	}
	if res.ChecksumAsset.URL == "" {
		return fmt.Errorf("release %s is missing a SHA-256 checksum file for %s; refusing unverified update", res.LatestVersion, res.Asset.Name)
	}
	if target.Path == "" {
		return errors.New("install target path is empty")
	}
	if err := c.validateURL(res.ChecksumAsset.URL); err != nil {
		return fmt.Errorf("checksum URL: %w", err)
	}
	if err := c.validateURL(res.Asset.URL); err != nil {
		return fmt.Errorf("asset URL: %w", err)
	}

	targetDir := filepath.Dir(target.Path)
	if err := checkDirWritable(targetDir); err != nil {
		return err
	}

	expectedHex, err := c.fetchExpectedSHA256(ctx, res.ChecksumAsset.URL, res.Asset.Name)
	if err != nil {
		return err
	}

	needExtract := !target.IsAppImage && strings.HasSuffix(res.Asset.Name, ".AppImage")
	if !needExtract {
		return c.downloadVerifyAndReplace(ctx, res.Asset, expectedHex, targetDir, target.Path, progress)
	}

	workDir, err := os.MkdirTemp("", "portpilot-update-*")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(workDir)
	if err := os.Chmod(workDir, 0o700); err != nil {
		return err
	}

	tmpAppImage := filepath.Join(workDir, "update.AppImage")
	if err := c.downloadAndVerify(ctx, res.Asset, expectedHex, tmpAppImage, progress); err != nil {
		return err
	}
	if err := os.Chmod(tmpAppImage, 0o755); err != nil {
		return fmt.Errorf("chmod downloaded AppImage: %w", err)
	}
	extractedBin, err := extractAppImageBinary(ctx, tmpAppImage, workDir)
	if err != nil {
		return err
	}
	return stageCopyAndReplace(extractedBin, targetDir, target.Path)
}

func checkDirWritable(dir string) error {
	probe, err := os.CreateTemp(dir, ".portpilot-write-check-*")
	if err != nil {
		return fmt.Errorf("install directory %q is not writable: %w", dir, err)
	}
	name := probe.Name()
	_ = probe.Close()
	_ = os.Remove(name)
	return nil
}

func (c *Client) fetchExpectedSHA256(ctx context.Context, sumURL, assetName string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, sumURL, nil)
	if err != nil {
		return "", err
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("download checksum: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("checksum download returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	if err != nil {
		return "", fmt.Errorf("read checksum: %w", err)
	}
	if len(raw) > maxMetadataBytes {
		return "", errors.New("checksum file exceeded size limit")
	}
	return parseSHA256(string(raw), assetName)
}

func parseSHA256(content, assetName string) (string, error) {
	targetBase := filepath.Base(assetName)
	var fallback string
	lineCount := 0

	scanner := bufio.NewScanner(strings.NewReader(content))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		lineCount++
		fields := strings.Fields(line)
		sum := strings.ToLower(fields[0])
		if !isHex64(sum) {
			continue
		}
		if len(fields) == 1 {
			if fallback == "" {
				fallback = sum
			}
			continue
		}
		name := strings.TrimPrefix(fields[len(fields)-1], "*")
		if filepath.Base(name) == targetBase {
			return sum, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("parse checksum: %w", err)
	}
	if lineCount == 1 && fallback != "" {
		return fallback, nil
	}
	return "", fmt.Errorf("no valid SHA-256 entry found for %s", assetName)
}

func isHex64(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func (c *Client) downloadVerifyAndReplace(ctx context.Context, asset Asset, expectedHex, targetDir, targetPath string, progress ProgressFunc) error {
	tmpFile, err := os.CreateTemp(targetDir, ".portpilot-update-*")
	if err != nil {
		return fmt.Errorf("create staging file: %w", err)
	}
	tmpPath := tmpFile.Name()
	keep := false
	defer func() {
		_ = tmpFile.Close()
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := c.streamVerify(ctx, asset, expectedHex, tmpFile, progress); err != nil {
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		return fmt.Errorf("sync update file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close update file: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return fmt.Errorf("chmod update file: %w", err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return fmt.Errorf("replace executable: %w", err)
	}
	keep = true
	return nil
}

func (c *Client) downloadAndVerify(ctx context.Context, asset Asset, expectedHex, dstPath string, progress ProgressFunc) error {
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o700)
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	ok := false
	defer func() {
		_ = f.Close()
		if !ok {
			_ = os.Remove(dstPath)
		}
	}()
	if err := c.streamVerify(ctx, asset, expectedHex, f, progress); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

func (c *Client) streamVerify(ctx context.Context, asset Asset, expectedHex string, dst io.Writer, progress ProgressFunc) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.URL, nil)
	if err != nil {
		return err
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("download update: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("update download returned HTTP %d", resp.StatusCode)
	}

	total := resp.ContentLength
	if total <= 0 && asset.Size > 0 {
		total = asset.Size
	}

	hasher := sha256.New()
	reader := io.LimitReader(resp.Body, maxAssetBytes+1)
	buf := make([]byte, 32*1024)
	var downloaded int64
	var header [4]byte
	var headerLen int

	for {
		n, rerr := reader.Read(buf)
		if n > 0 {
			downloaded += int64(n)
			if downloaded > maxAssetBytes {
				return errors.New("update download exceeded maximum allowed size")
			}
			if headerLen < len(header) {
				copied := copy(header[headerLen:], buf[:n])
				headerLen += copied
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return fmt.Errorf("write update: %w", werr)
			}
			_, _ = hasher.Write(buf[:n])
			if progress != nil {
				progress(downloaded, total)
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return fmt.Errorf("read update stream: %w", rerr)
		}
	}

	if downloaded == 0 {
		return errors.New("downloaded update file is empty")
	}
	if headerLen < 4 || string(header[:4]) != "\x7fELF" {
		return errors.New("downloaded update file is not a valid Linux ELF executable")
	}

	actualBytes := hasher.Sum(nil)
	expectedBytes, err := hex.DecodeString(expectedHex)
	if err != nil {
		return fmt.Errorf("invalid expected checksum: %w", err)
	}
	if subtle.ConstantTimeCompare(actualBytes, expectedBytes) != 1 {
		return fmt.Errorf("SHA-256 verification failed for %s", asset.Name)
	}
	return nil
}

func extractAppImageBinary(ctx context.Context, appImagePath, workDir string) (string, error) {
	cmd := exec.CommandContext(ctx, appImagePath, "--appimage-extract")
	cmd.Dir = workDir
	cmd.Env = cleanEnv(os.Environ(), os.Getenv("APPDIR"))
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("extract AppImage: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	extracted := filepath.Join(workDir, "squashfs-root", "usr", "bin", "portpilot")
	info, err := os.Lstat(extracted)
	if err != nil {
		return "", fmt.Errorf("locate extracted binary: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("extracted portpilot binary is not a regular file")
	}
	return extracted, nil
}

func stageCopyAndReplace(srcPath, targetDir, targetPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open extracted binary: %w", err)
	}
	defer src.Close()

	var magic [4]byte
	if _, err := io.ReadFull(src, magic[:]); err != nil {
		return fmt.Errorf("read extracted binary header: %w", err)
	}
	if string(magic[:]) != "\x7fELF" {
		return errors.New("extracted binary is not a valid Linux ELF executable")
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}

	tmpFile, err := os.CreateTemp(targetDir, ".portpilot-update-*")
	if err != nil {
		return fmt.Errorf("create staging file: %w", err)
	}
	tmpPath := tmpFile.Name()
	keep := false
	defer func() {
		_ = tmpFile.Close()
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmpFile, src); err != nil {
		return fmt.Errorf("copy extracted binary: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return fmt.Errorf("replace executable: %w", err)
	}
	keep = true
	return nil
}

// Start launches the updated executable as a detached session process.
func Start(target Target, args []string) error {
	cmd := exec.Command(target.Path, args...)
	cmd.Stdin = nil
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = cleanEnv(os.Environ(), os.Getenv("APPDIR"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

func cleanEnv(environ []string, oldAppDir string) []string {
	cleanPrefix := strings.TrimRight(oldAppDir, "/")
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			out = append(out, entry)
			continue
		}
		switch k {
		case "APPDIR", "APPIMAGE", "ARGV0", "OWD":
			continue
		case "PATH", "LD_LIBRARY_PATH", "XDG_DATA_DIRS":
			if cleanPrefix != "" {
				v = stripPathPrefix(v, cleanPrefix)
				if v == "" && (k == "LD_LIBRARY_PATH" || k == "XDG_DATA_DIRS") {
					continue
				}
			}
			out = append(out, k+"="+v)
		default:
			out = append(out, entry)
		}
	}
	return out
}

func stripPathPrefix(list, prefix string) string {
	parts := strings.Split(list, ":")
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			continue
		}
		kept = append(kept, p)
	}
	return strings.Join(kept, ":")
}
