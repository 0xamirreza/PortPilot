package updater

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func newTestClient(t *testing.T, server *httptest.Server, goarch string) *Client {
	t.Helper()
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient("v0.7.1")
	c.APIBase = server.URL
	c.GOARCH = goarch
	c.allowInsecureHTTP = true
	c.allowedHosts = map[string]bool{
		strings.ToLower(u.Hostname()): true,
	}
	c.HTTPClient = server.Client()
	return c
}

func TestParseAndCompareVersions(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"v0.7.1", "v0.7.1", 0},
		{"0.7.1", "v0.7.1", 0},
		{"v0.8.0", "v0.7.1", 1},
		{"v0.10.0", "v0.9.9", 1},
		{"v0.7.0", "v0.7.1", -1},
		{"v1.0.0", "v0.99.99", 1},
		{"v1.0.0", "v1.0.0-rc.1", 1},
		{"v1.0.0-alpha.2", "v1.0.0-alpha.10", -1},
		{"v1.0.0+build.1", "v1.0.0+build.2", 0},
	}
	for _, tc := range tests {
		got, err := CompareVersions(tc.a, tc.b)
		if err != nil {
			t.Fatalf("CompareVersions(%q, %q) unexpected error: %v", tc.a, tc.b, err)
		}
		if got != tc.want {
			t.Fatalf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
	for _, bad := range []string{"", "v1.2", "v1.2.x", "v1.-2.3", "v1.2.3-"} {
		if _, err := ParseVersion(bad); err == nil {
			t.Fatalf("ParseVersion(%q) expected error", bad)
		}
	}
}

func TestParseSHA256(t *testing.T) {
	sum := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)

	cases := []struct {
		name    string
		content string
		asset   string
		want    string
		wantErr bool
	}{
		{"bare hex", sum + "\n", "PortPilot-x86_64.AppImage", sum, false},
		{"sha256sum line", sum + "  PortPilot-x86_64.AppImage\n", "PortPilot-x86_64.AppImage", sum, false},
		{"binary marker", sum + " *dist/PortPilot-x86_64.AppImage\n", "PortPilot-x86_64.AppImage", sum, false},
		{"multi line picks match", other + "  other.bin\n" + sum + "  PortPilot-x86_64.AppImage\n", "PortPilot-x86_64.AppImage", sum, false},
		{"multi line bare rejected", other + "\n" + sum + "\n", "PortPilot-x86_64.AppImage", "", true},
		{"wrong asset", other + "  other.bin\n", "PortPilot-x86_64.AppImage", "", true},
		{"invalid hex", "not-a-hash  PortPilot-x86_64.AppImage\n", "PortPilot-x86_64.AppImage", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSHA256(tc.content, tc.asset)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckUpdateAvailableAndUpToDate(t *testing.T) {
	t.Setenv("APPIMAGE", "/tmp/fake.AppImage")
	var rel Release
	var gotPath, gotAccept string
	var status int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAccept = r.Header.Get("Accept")
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		_ = json.NewEncoder(w).Encode(rel)
	}))
	defer srv.Close()

	client := newTestClient(t, srv, "amd64")

	rel = Release{
		TagName: "v0.8.0",
		HTMLURL: "https://github.com/0xamirreza/PortPilot/releases/tag/v0.8.0",
		Body:    "Added auto update\nFixed UI layout",
		Assets: []Asset{
			{Name: "PortPilot-x86_64.AppImage", URL: srv.URL + "/PortPilot-x86_64.AppImage", Size: 1024},
			{Name: "PortPilot-x86_64.AppImage.sha256", URL: srv.URL + "/PortPilot-x86_64.AppImage.sha256", Size: 92},
		},
	}
	res, err := client.Check(context.Background(), "v0.7.1")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/repos/0xamirreza/PortPilot/releases/latest" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAccept != "application/vnd.github+json" {
		t.Fatalf("accept = %q", gotAccept)
	}
	if !res.UpdateAvailable || res.LatestVersion != "v0.8.0" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.Asset.Name != "PortPilot-x86_64.AppImage" || res.ChecksumAsset.Name != "PortPilot-x86_64.AppImage.sha256" {
		t.Fatalf("unexpected assets: %+v / %+v", res.Asset, res.ChecksumAsset)
	}

	// Up-to-date case.
	rel.TagName = "v0.7.1"
	res, err = client.Check(context.Background(), "v0.7.1")
	if err != nil {
		t.Fatal(err)
	}
	if res.UpdateAvailable {
		t.Fatalf("expected up to date, got %+v", res)
	}

	// Draft/prerelease rejected.
	rel.TagName = "v0.9.0"
	rel.Prerelease = true
	if _, err := client.Check(context.Background(), "v0.7.1"); err == nil {
		t.Fatal("expected error for prerelease")
	}

	// Rate limit error.
	rel.Prerelease = false
	status = http.StatusTooManyRequests
	if _, err := client.Check(context.Background(), "v0.7.1"); err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("expected rate limit error, got %v", err)
	}
}

func TestDownloadAndInstallAtomicReplace(t *testing.T) {
	payload := append([]byte("\x7fELF"), bytes.Repeat([]byte("P"), 4096)...)
	sumBytes := sha256.Sum256(payload)
	sumHex := hex.EncodeToString(sumBytes[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/PortPilot-x86_64.AppImage":
			_, _ = w.Write(payload)
		case "/PortPilot-x86_64.AppImage.sha256":
			_, _ = w.Write([]byte(sumHex + "  PortPilot-x86_64.AppImage\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	targetPath := filepath.Join(dir, "PortPilot-x86_64.AppImage")
	if err := os.WriteFile(targetPath, []byte("old-version"), 0o755); err != nil {
		t.Fatal(err)
	}

	client := newTestClient(t, srv, "amd64")
	res := CheckResult{
		CurrentVersion:  "v0.7.1",
		LatestVersion:   "v0.8.0",
		UpdateAvailable: true,
		Asset:           Asset{Name: "PortPilot-x86_64.AppImage", URL: srv.URL + "/PortPilot-x86_64.AppImage", Size: int64(len(payload))},
		ChecksumAsset:   Asset{Name: "PortPilot-x86_64.AppImage.sha256", URL: srv.URL + "/PortPilot-x86_64.AppImage.sha256"},
	}

	var calls int
	var lastDown, lastTotal int64
	if err := client.DownloadAndInstall(context.Background(), res, Target{Path: targetPath, IsAppImage: true}, func(d, tot int64) {
		calls++
		lastDown = d
		lastTotal = tot
	}); err != nil {
		t.Fatal(err)
	}
	if calls == 0 || lastDown != int64(len(payload)) || lastTotal != int64(len(payload)) {
		t.Fatalf("progress calls=%d lastDown=%d lastTotal=%d", calls, lastDown, lastTotal)
	}
	got, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("target contents did not match downloaded payload")
	}
	info, err := os.Stat(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %o, want 0755", info.Mode().Perm())
	}
}

func TestDownloadAndInstallFailuresLeaveTargetUntouched(t *testing.T) {
	validELF := append([]byte("\x7fELF"), bytes.Repeat([]byte("X"), 512)...)
	nonELF := []byte("<html>not an elf binary</html>")
	nonELFSum := sha256.Sum256(nonELF)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/good.AppImage":
			_, _ = w.Write(validELF)
		case "/bad.sha256":
			_, _ = w.Write([]byte(strings.Repeat("0", 64) + "  good.AppImage\n"))
		case "/html.bin":
			_, _ = w.Write(nonELF)
		case "/html.sha256":
			_, _ = w.Write([]byte(hex.EncodeToString(nonELFSum[:]) + "  html.bin\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, "amd64")

	t.Run("checksum mismatch", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "portpilot")
		_ = os.WriteFile(target, []byte("original"), 0o755)
		err := client.DownloadAndInstall(context.Background(), CheckResult{
			UpdateAvailable: true,
			LatestVersion:   "v0.8.0",
			Asset:           Asset{Name: "good.AppImage", URL: srv.URL + "/good.AppImage"},
			ChecksumAsset:   Asset{Name: "bad.sha256", URL: srv.URL + "/bad.sha256"},
		}, Target{Path: target, IsAppImage: true}, nil)
		if err == nil || !strings.Contains(err.Error(), "SHA-256 verification failed") {
			t.Fatalf("expected checksum failure, got %v", err)
		}
		got, _ := os.ReadFile(target)
		if string(got) != "original" {
			t.Fatalf("target modified: %q", string(got))
		}
		entries, _ := os.ReadDir(dir)
		if len(entries) != 1 {
			t.Fatalf("leftover staging files: %v", entries)
		}
	})

	t.Run("missing checksum", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "portpilot")
		_ = os.WriteFile(target, []byte("original"), 0o755)
		err := client.DownloadAndInstall(context.Background(), CheckResult{
			UpdateAvailable: true,
			LatestVersion:   "v0.8.0",
			Asset:           Asset{Name: "good.AppImage", URL: srv.URL + "/good.AppImage"},
		}, Target{Path: target, IsAppImage: true}, nil)
		if err == nil || !strings.Contains(err.Error(), "missing a SHA-256 checksum") {
			t.Fatalf("expected missing checksum error, got %v", err)
		}
	})

	t.Run("non-ELF payload", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "portpilot")
		_ = os.WriteFile(target, []byte("original"), 0o755)
		err := client.DownloadAndInstall(context.Background(), CheckResult{
			UpdateAvailable: true,
			LatestVersion:   "v0.8.0",
			Asset:           Asset{Name: "html.bin", URL: srv.URL + "/html.bin"},
			ChecksumAsset:   Asset{Name: "html.sha256", URL: srv.URL + "/html.sha256"},
		}, Target{Path: target, IsAppImage: false}, nil)
		if err == nil || !strings.Contains(err.Error(), "not a valid Linux ELF") {
			t.Fatalf("expected ELF validation error, got %v", err)
		}
		got, _ := os.ReadFile(target)
		if string(got) != "original" {
			t.Fatalf("target modified: %q", string(got))
		}
	})
}

func TestValidateURLProduction(t *testing.T) {
	c := NewClient("v0.7.1")
	for _, okURL := range []string{
		"https://api.github.com/repos/0xamirreza/PortPilot/releases/latest",
		"https://github.com/0xamirreza/PortPilot/releases/download/v0.8.0/PortPilot-x86_64.AppImage",
		"https://objects.githubusercontent.com/github-production-release-asset/123",
		"https://release-assets.githubusercontent.com/asset/123",
	} {
		if err := c.validateURL(okURL); err != nil {
			t.Fatalf("expected %q to be allowed, got %v", okURL, err)
		}
	}
	for _, badURL := range []string{
		"http://api.github.com/repos/0xamirreza/PortPilot/releases/latest",
		"https://evil.example.com/PortPilot-x86_64.AppImage",
		"file:///etc/passwd",
	} {
		if err := c.validateURL(badURL); err == nil {
			t.Fatalf("expected %q to be rejected", badURL)
		}
	}
}

func TestSelectAssets(t *testing.T) {
	assets := []Asset{
		{Name: "PortPilot-x86_64.AppImage", URL: "https://github.com/x/appimage"},
		{Name: "PortPilot-x86_64.AppImage.sha256", URL: "https://github.com/x/appimage.sha256"},
		{Name: "portpilot-linux-amd64", URL: "https://github.com/x/raw"},
		{Name: "SHA256SUMS", URL: "https://github.com/x/sums"},
	}

	a, s := selectAssets(assets, "amd64", true)
	if a.Name != "PortPilot-x86_64.AppImage" || s.Name != "PortPilot-x86_64.AppImage.sha256" {
		t.Fatalf("appimage amd64 got %+v / %+v", a, s)
	}
	a, s = selectAssets(assets, "amd64", false)
	if a.Name != "portpilot-linux-amd64" || s.Name != "SHA256SUMS" {
		t.Fatalf("raw amd64 got %+v / %+v", a, s)
	}
	a, _ = selectAssets(assets, "s390x", true)
	if a.URL != "" {
		t.Fatalf("unsupported arch got %+v", a)
	}
	a, s = selectAssets(assets[:2], "amd64", false)
	if a.Name != "PortPilot-x86_64.AppImage" || s.Name != "PortPilot-x86_64.AppImage.sha256" {
		t.Fatalf("raw fallback to appimage got %+v / %+v", a, s)
	}
}

func TestCleanEnvRemovesOldAppDir(t *testing.T) {
	in := []string{
		"HOME=/home/user",
		"APPDIR=/tmp/.mount_old123",
		"APPIMAGE=/home/user/PortPilot.AppImage",
		"ARGV0=/home/user/PortPilot.AppImage",
		"OWD=/home/user",
		"PATH=/tmp/.mount_old123/usr/bin:/usr/bin:/bin",
		"LD_LIBRARY_PATH=/tmp/.mount_old123/usr/lib:/tmp/.mount_old123/usr/lib/x86_64-linux-gnu",
		"XDG_DATA_DIRS=/tmp/.mount_old123/usr/share:/usr/share",
	}
	want := []string{
		"HOME=/home/user",
		"PATH=/usr/bin:/bin",
		"XDG_DATA_DIRS=/usr/share",
	}
	got := cleanEnv(in, "/tmp/.mount_old123")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cleanEnv =\n%v\nwant\n%v", got, want)
	}
}
