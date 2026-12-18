package update

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"6.1.0", "6.2.0", -1},
		{"6.2.0", "6.1.0", 1},
		{"v6.1.0", "6.1.0", 0},
		{"6.1.1-rc.1", "6.1.1", -1},
		{"6.1.1-rc.2", "6.1.1-rc.1", 1},
		{"6.1.1-rc.10", "6.1.1-rc.2", 1},
		{"6.1.1-alpha", "6.1.1-beta", -1},
		{"6.1.1-1", "6.1.1-alpha", -1},
		{"6.1.0+build.1", "6.1.0+build.2", 0},
		{"v7.0.0-beta.1", "6.9.9", 1},
	}
	for _, tc := range cases {
		got, err := CompareVersions(tc.a, tc.b)
		if err != nil {
			t.Fatalf("CompareVersions(%q, %q) unexpected error: %v", tc.a, tc.b, err)
		}
		if got != tc.want {
			t.Fatalf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}

	for _, bad := range []string{"", "6.1", "abc", "6.1.x", "6.1.0-", "6.1.0+"} {
		if _, err := ParseSemVer(bad); err == nil {
			t.Fatalf("ParseSemVer(%q) expected error, got nil", bad)
		}
	}
}

func TestCheckUnconfiguredComputesExtensionMismatchWithoutNetwork(t *testing.T) {
	res := Check(context.Background(), CheckOptions{
		ManifestURL:         "",
		CurrentVersion:      "6.1.0",
		CurrentCommit:       "abc1234",
		ExpectedExtVersion:  "0.2.11",
		ConnectedExtVersion: "0.2.10",
	})
	if res.Status != StatusUnconfigured {
		t.Fatalf("status = %q, want %q", res.Status, StatusUnconfigured)
	}
	if res.UpdateAvailable {
		t.Fatalf("expected UpdateAvailable=false when unconfigured")
	}
	if !res.ExtensionMismatch {
		t.Fatalf("expected ExtensionMismatch=true for 0.2.10 vs 0.2.11")
	}
	if res.CheckedAt == "" {
		t.Fatalf("expected non-empty CheckedAt")
	}
}

func TestCheckRejectsDisallowedSchemes(t *testing.T) {
	for _, bad := range []string{
		"file:///C:/Windows/win.ini",
		"ftp://example.com/release-manifest.json",
		"javascript:alert(1)",
		"/relative/manifest.json",
	} {
		res := Check(context.Background(), CheckOptions{
			ManifestURL:    bad,
			CurrentVersion: "6.1.0",
		})
		if res.Status != StatusError {
			t.Fatalf("URL %q: status = %q, want %q", bad, res.Status, StatusError)
		}
		if res.Error == "" {
			t.Fatalf("URL %q: expected error message", bad)
		}
	}
}

func TestCheckStandardReleaseManifest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"version": "6.2.0",
			"commit": "def5678",
			"extensionVersion": "0.2.12",
			"publishedAt": "2026-12-07T12:00:00Z",
			"setupFile": "webneon-local-agent-windows-amd64.zip",
			"setupSha256": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
			"setupSize": 12345678,
			"setupUrl": "https://releases.example.com/v6.2.0/webneon-local-agent-windows-amd64.zip",
			"notes": "Security and update pipeline improvements"
		}`))
	}))
	defer srv.Close()

	res := Check(context.Background(), CheckOptions{
		ManifestURL:         srv.URL,
		CurrentVersion:      "6.1.0",
		CurrentCommit:       "abc1234",
		ExpectedExtVersion:  "0.2.11",
		ConnectedExtVersion: "0.2.11",
		HTTPClient:          srv.Client(),
	})
	if res.Status != StatusUpdateAvailable || !res.UpdateAvailable {
		t.Fatalf("expected update_available, got %+v", res)
	}
	if res.LatestVersion != "6.2.0" {
		t.Fatalf("latestVersion = %q, want 6.2.0", res.LatestVersion)
	}
	if res.DownloadURL != "https://releases.example.com/v6.2.0/webneon-local-agent-windows-amd64.zip" {
		t.Fatalf("downloadUrl = %q", res.DownloadURL)
	}
	if res.SHA256 != strings.Repeat("a", 64) {
		t.Fatalf("sha256 = %q", res.SHA256)
	}
	if res.ExtensionMismatch {
		t.Fatalf("expected ExtensionMismatch=false when connected matches expected")
	}

	// Same version reports up_to_date.
	upToDate := Check(context.Background(), CheckOptions{
		ManifestURL:    srv.URL,
		CurrentVersion: "6.2.0",
		HTTPClient:     srv.Client(),
	})
	if upToDate.Status != StatusUpToDate || upToDate.UpdateAvailable {
		t.Fatalf("expected up_to_date, got %+v", upToDate)
	}
}

func TestCheckGitHubReleasesAPI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"tag_name": "v6.3.0-rc.1",
			"html_url": "https://github.com/example/webneon-local-agent/releases/tag/v6.3.0-rc.1",
			"published_at": "2026-12-08T00:00:00Z",
			"body": "Release candidate notes",
			"assets": [
				{"name": "SHA256SUMS.txt", "browser_download_url": "https://github.com/example/webneon-local-agent/releases/download/v6.3.0-rc.1/SHA256SUMS.txt"},
				{"name": "webneon-local-agent-windows-amd64.zip", "browser_download_url": "https://github.com/example/webneon-local-agent/releases/download/v6.3.0-rc.1/webneon-local-agent-windows-amd64.zip", "digest": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
			]
		}`))
	}))
	defer srv.Close()

	res := Check(context.Background(), CheckOptions{
		ManifestURL:    srv.URL,
		CurrentVersion: "6.1.0",
		HTTPClient:     srv.Client(),
		Timeout:        3 * time.Second,
	})
	if res.Status != StatusUpdateAvailable || !res.UpdateAvailable {
		t.Fatalf("expected update_available, got %+v", res)
	}
	if res.LatestVersion != "6.3.0-rc.1" {
		t.Fatalf("latestVersion = %q, want 6.3.0-rc.1", res.LatestVersion)
	}
	if res.ReleaseURL != "https://github.com/example/webneon-local-agent/releases/tag/v6.3.0-rc.1" {
		t.Fatalf("releaseUrl = %q", res.ReleaseURL)
	}
	if res.DownloadURL != "https://github.com/example/webneon-local-agent/releases/download/v6.3.0-rc.1/webneon-local-agent-windows-amd64.zip" {
		t.Fatalf("downloadUrl = %q", res.DownloadURL)
	}
	if res.SHA256 != "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
		t.Fatalf("sha256 = %q", res.SHA256)
	}
	if res.Notes != "Release candidate notes" {
		t.Fatalf("notes = %q", res.Notes)
	}
}

func TestShortReleaseTag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v0.1","assets":[{"name":"webneon-local-agent-windows-amd64.zip","browser_download_url":"https://example.org/release.zip"}]}`))
	}))
	defer srv.Close()
	res := Check(t.Context(), CheckOptions{ManifestURL: srv.URL, CurrentVersion: "0.1.0"})
	if res.Status != StatusUpToDate || res.LatestVersion != "0.1.0" || res.DownloadURL != "https://example.org/release.zip" {
		t.Fatalf("unexpected release: %+v", res)
	}
}

func TestCheckHandlesHTTPErrorAndBadJSON(t *testing.T) {
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer errSrv.Close()

	res := Check(context.Background(), CheckOptions{
		ManifestURL:    errSrv.URL,
		CurrentVersion: "6.1.0",
		HTTPClient:     errSrv.Client(),
	})
	if res.Status != StatusError || !strings.Contains(res.Error, "404") {
		t.Fatalf("expected HTTP 404 error, got %+v", res)
	}

	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"foo":"bar"}`))
	}))
	defer badSrv.Close()

	badRes := Check(context.Background(), CheckOptions{
		ManifestURL:    badSrv.URL,
		CurrentVersion: "6.1.0",
		HTTPClient:     badSrv.Client(),
	})
	if badRes.Status != StatusError {
		t.Fatalf("expected error for missing version/tag_name, got %+v", badRes)
	}
}
