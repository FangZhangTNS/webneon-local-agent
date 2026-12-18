package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"webllm-local-agent/internal/version"
)

const (
	StatusUnconfigured    = "unconfigured"
	StatusUpToDate        = "up_to_date"
	StatusUpdateAvailable = "update_available"
	StatusError           = "error"

	// DefaultTimeout bounds outbound manifest fetches so UI and CLI checks never hang.
	DefaultTimeout = 8 * time.Second

	maxManifestBytes  = 2 << 20 // 2 MiB
	portableAssetName = "webneon-local-agent-windows-amd64.zip"
)

// SemVer represents a parsed semantic version (MAJOR.MINOR.PATCH[-PRERELEASE][+BUILD]).
type SemVer struct {
	Major      int
	Minor      int
	Patch      int
	Prerelease string
	Build      string
}

// String returns the normalized semantic version without a leading "v".
func (v SemVer) String() string {
	base := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Prerelease != "" {
		base += "-" + v.Prerelease
	}
	if v.Build != "" {
		base += "+" + v.Build
	}
	return base
}

// ParseSemVer parses a semantic version string with an optional leading "v" or "V".
func ParseSemVer(raw string) (SemVer, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return SemVer{}, errors.New("empty version string")
	}
	if strings.HasPrefix(s, "v") || strings.HasPrefix(s, "V") {
		s = s[1:]
	}
	var build string
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		build = s[idx+1:]
		if build == "" {
			return SemVer{}, fmt.Errorf("invalid build metadata in %q", raw)
		}
		s = s[:idx]
	}
	var prerelease string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		prerelease = s[idx+1:]
		if prerelease == "" {
			return SemVer{}, fmt.Errorf("invalid prerelease in %q", raw)
		}
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return SemVer{}, fmt.Errorf("invalid semantic version %q", raw)
	}
	nums := make([]int, 3)
	for i, part := range parts {
		if part == "" {
			return SemVer{}, fmt.Errorf("invalid numeric segment in %q", raw)
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return SemVer{}, fmt.Errorf("invalid numeric segment %q in %q", part, raw)
		}
		nums[i] = n
	}
	if prerelease != "" {
		for _, id := range strings.Split(prerelease, ".") {
			if id == "" {
				return SemVer{}, fmt.Errorf("empty prerelease identifier in %q", raw)
			}
		}
	}
	return SemVer{
		Major:      nums[0],
		Minor:      nums[1],
		Patch:      nums[2],
		Prerelease: prerelease,
		Build:      build,
	}, nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// CompareSemVer compares two parsed semantic versions according to SemVer 2.0.0
// precedence rules (build metadata is ignored). Returns -1, 0, or +1.
func CompareSemVer(a, b SemVer) int {
	if a.Major != b.Major {
		if a.Major < b.Major {
			return -1
		}
		return 1
	}
	if a.Minor != b.Minor {
		if a.Minor < b.Minor {
			return -1
		}
		return 1
	}
	if a.Patch != b.Patch {
		if a.Patch < b.Patch {
			return -1
		}
		return 1
	}
	if a.Prerelease == b.Prerelease {
		return 0
	}
	if a.Prerelease == "" {
		return 1
	}
	if b.Prerelease == "" {
		return -1
	}
	aParts := strings.Split(a.Prerelease, ".")
	bParts := strings.Split(b.Prerelease, ".")
	limit := len(aParts)
	if len(bParts) < limit {
		limit = len(bParts)
	}
	for i := 0; i < limit; i++ {
		ap, bp := aParts[i], bParts[i]
		if ap == bp {
			continue
		}
		aNum, bNum := isAllDigits(ap), isAllDigits(bp)
		switch {
		case aNum && bNum:
			ai, _ := strconv.Atoi(ap)
			bi, _ := strconv.Atoi(bp)
			if ai < bi {
				return -1
			}
			if ai > bi {
				return 1
			}
		case aNum && !bNum:
			return -1
		case !aNum && bNum:
			return 1
		default:
			if ap < bp {
				return -1
			}
			return 1
		}
	}
	if len(aParts) < len(bParts) {
		return -1
	}
	if len(aParts) > len(bParts) {
		return 1
	}
	return 0
}

// CompareVersions parses and compares two version strings.
func CompareVersions(a, b string) (int, error) {
	va, err := ParseSemVer(a)
	if err != nil {
		return 0, err
	}
	vb, err := ParseSemVer(b)
	if err != nil {
		return 0, err
	}
	return CompareSemVer(va, vb), nil
}

// ValidateManifestURL ensures a configured manifest URL uses http:// or https://
// with a non-empty host. Empty input returns ("", nil).
func ValidateManifestURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid manifest URL: %w", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported manifest URL scheme %q (expected http or https)", parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return "", errors.New("manifest URL must include a host")
	}
	return trimmed, nil
}

func sanitizeHTTPURL(raw string) string {
	u, err := ValidateManifestURL(raw)
	if err != nil {
		return ""
	}
	return u
}

// CheckOptions configures an online update check.
type CheckOptions struct {
	ManifestURL         string
	CurrentVersion      string
	CurrentCommit       string
	ExpectedExtVersion  string
	ConnectedExtVersion string
	HTTPClient          *http.Client
	Timeout             time.Duration
}

// CheckResult is the structured outcome returned by Check, /api/update/check,
// and `aconf update check --json`.
type CheckResult struct {
	Status                    string `json:"status"`
	CurrentVersion            string `json:"currentVersion"`
	CurrentCommit             string `json:"currentCommit"`
	LatestVersion             string `json:"latestVersion,omitempty"`
	UpdateAvailable           bool   `json:"updateAvailable"`
	ManifestURL               string `json:"manifestUrl,omitempty"`
	DownloadURL               string `json:"downloadUrl,omitempty"`
	ReleaseURL                string `json:"releaseUrl,omitempty"`
	SHA256                    string `json:"sha256,omitempty"`
	PublishedAt               string `json:"publishedAt,omitempty"`
	Notes                     string `json:"notes,omitempty"`
	ExpectedExtensionVersion  string `json:"expectedExtensionVersion,omitempty"`
	ConnectedExtensionVersion string `json:"connectedExtensionVersion,omitempty"`
	ExtensionMismatch         bool   `json:"extensionMismatch"`
	CheckedAt                 string `json:"checkedAt"`
	Error                     string `json:"error,omitempty"`
}

type manifestPayload struct {
	// Standard release-manifest.json fields
	Version          string `json:"version"`
	Commit           string `json:"commit"`
	ExtensionVersion string `json:"extensionVersion"`
	PublishedAt      string `json:"publishedAt"`
	SetupFile        string `json:"setupFile"`
	SetupSHA256      string `json:"setupSha256"`
	SetupSize        int64  `json:"setupSize"`
	SetupURL         string `json:"setupUrl"`
	ReleaseURL       string `json:"releaseUrl"`
	Notes            string `json:"notes"`

	// GitHub Releases API fields
	TagName     string `json:"tag_name"`
	HTMLURL     string `json:"html_url"`
	PublishedGH string `json:"published_at"`
	Body        string `json:"body"`
	Assets      []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
		Digest             string `json:"digest"`
	} `json:"assets"`
}

// Check evaluates the local version and Chrome extension state against an
// optional remote release-manifest.json or GitHub Releases API endpoint.
// When ManifestURL is empty, Check performs no network I/O and returns status
// "unconfigured" while still computing ExtensionMismatch.
func Check(ctx context.Context, opts CheckOptions) CheckResult {
	curVer := strings.TrimSpace(opts.CurrentVersion)
	if curVer == "" {
		curVer = version.NormalizedVersion()
	}
	curCommit := strings.TrimSpace(opts.CurrentCommit)
	if curCommit == "" {
		curCommit = version.NormalizedCommit()
	}
	expectedExt := strings.TrimSpace(opts.ExpectedExtVersion)
	if expectedExt == "" {
		expectedExt = version.ExpectedExtensionVersion
	}
	connectedExt := strings.TrimSpace(opts.ConnectedExtVersion)
	extMismatch := connectedExt != "" && expectedExt != "" && connectedExt != expectedExt

	res := CheckResult{
		Status:                    StatusUnconfigured,
		CurrentVersion:            curVer,
		CurrentCommit:             curCommit,
		ExpectedExtensionVersion:  expectedExt,
		ConnectedExtensionVersion: connectedExt,
		ExtensionMismatch:         extMismatch,
		CheckedAt:                 time.Now().UTC().Format(time.RFC3339),
	}

	rawURL := strings.TrimSpace(opts.ManifestURL)
	if rawURL == "" {
		return res
	}
	manifestURL, err := ValidateManifestURL(rawURL)
	res.ManifestURL = rawURL
	if err != nil {
		res.Status = StatusError
		res.Error = err.Error()
		return res
	}
	res.ManifestURL = manifestURL

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, manifestURL, nil)
	if err != nil {
		res.Status = StatusError
		res.Error = fmt.Sprintf("build request: %v", err)
		return res
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "WebNeon/"+curVer)

	resp, err := client.Do(req)
	if err != nil {
		res.Status = StatusError
		res.Error = fmt.Sprintf("fetch manifest: %v", err)
		return res
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		res.Status = StatusError
		res.Error = fmt.Sprintf("manifest server returned HTTP %d", resp.StatusCode)
		return res
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		res.Status = StatusError
		res.Error = fmt.Sprintf("read manifest body: %v", err)
		return res
	}
	if len(body) > maxManifestBytes {
		res.Status = StatusError
		res.Error = fmt.Sprintf("manifest body exceeds %d byte limit", maxManifestBytes)
		return res
	}

	var payload manifestPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		res.Status = StatusError
		res.Error = fmt.Sprintf("parse manifest JSON: %v", err)
		return res
	}

	var rawLatest string
	if v := strings.TrimSpace(payload.Version); v != "" {
		// Standard release-manifest.json
		rawLatest = v
		res.DownloadURL = sanitizeHTTPURL(payload.SetupURL)
		res.ReleaseURL = sanitizeHTTPURL(payload.ReleaseURL)
		res.SHA256 = strings.ToLower(strings.TrimSpace(payload.SetupSHA256))
		res.PublishedAt = strings.TrimSpace(payload.PublishedAt)
		res.Notes = strings.TrimSpace(payload.Notes)
	} else if tag := strings.TrimSpace(payload.TagName); tag != "" {
		// GitHub Releases API payload
		rawLatest = tag
		if strings.Count(tag, ".") == 1 && strings.HasPrefix(strings.ToLower(tag), "v") {
			major, minor, _ := strings.Cut(tag[1:], ".")
			if isAllDigits(major) && isAllDigits(minor) {
				rawLatest += ".0"
			}
		}
		res.ReleaseURL = sanitizeHTTPURL(payload.HTMLURL)
		res.PublishedAt = strings.TrimSpace(payload.PublishedGH)
		res.Notes = strings.TrimSpace(payload.Body)
		for _, asset := range payload.Assets {
			if strings.EqualFold(strings.TrimSpace(asset.Name), portableAssetName) {
				res.DownloadURL = sanitizeHTTPURL(asset.BrowserDownloadURL)
				if d := strings.TrimSpace(asset.Digest); strings.HasPrefix(strings.ToLower(d), "sha256:") {
					res.SHA256 = strings.ToLower(strings.TrimSpace(d[len("sha256:"):]))
				}
				break
			}
		}
	} else {
		res.Status = StatusError
		res.Error = "manifest JSON missing 'version' or 'tag_name'"
		return res
	}

	latestSV, err := ParseSemVer(rawLatest)
	if err != nil {
		res.Status = StatusError
		res.Error = fmt.Sprintf("invalid latest version %q: %v", rawLatest, err)
		return res
	}
	curSV, err := ParseSemVer(curVer)
	if err != nil {
		res.Status = StatusError
		res.Error = fmt.Sprintf("invalid current version %q: %v", curVer, err)
		return res
	}

	res.LatestVersion = latestSV.String()
	if CompareSemVer(latestSV, curSV) > 0 {
		res.UpdateAvailable = true
		res.Status = StatusUpdateAvailable
	} else {
		res.UpdateAvailable = false
		res.Status = StatusUpToDate
	}
	return res
}
