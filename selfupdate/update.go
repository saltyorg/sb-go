package selfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/saltyorg/sb-go/buildinfo"
	"github.com/saltyorg/sb-go/release"

	"github.com/Masterminds/semver/v3"
)

const binaryAssetName = "sb_linux_amd64"

type Reporter interface {
	Info(string)
	Warning(string)
}

type Release struct {
	ID         int64   `json:"id"`
	TagName    string  `json:"tag_name"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	Assets     []Asset `json:"assets"`
}

type Asset struct {
	ID                 int64  `json:"id"`
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	Digest             string `json:"digest"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type Candidate struct {
	Version *semver.Version
	Asset   release.Asset
}

type Source struct {
	ProxyBaseURL string
	GitHubURL    string
	HandoffURL   string
	Client       *http.Client
	Verbose      bool
	Reporter     Reporter
	warnOnce     sync.Once
	successOnce  sync.Once
}

func NewSource(proxyBaseURL string, verbose bool, reporter Reporter) (*Source, error) {
	parsed, err := url.Parse(proxyBaseURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return nil, fmt.Errorf("invalid proxy URL %q", proxyBaseURL)
	}
	return &Source{
		ProxyBaseURL: proxyBaseURL,
		GitHubURL:    "https://api.github.com/repos/saltyorg/sb-go/releases",
		HandoffURL:   "https://api.github.com/repos/saltyorg/sb-rust/releases",
		Client:       release.HTTPClient(30 * time.Second),
		Verbose:      verbose,
		Reporter:     reporter,
	}, nil
}

// lookupError keeps why each source failed. Its first reason is the proxy's.
type lookupError struct {
	proxy, github error
}

func (e *lookupError) Error() string {
	return fmt.Sprintf("%v; fallback GitHub API request failed: %v", e.proxy, e.github)
}

func (e *lookupError) Unwrap() []error { return []error{e.proxy, e.github} }

// describeLookup names GitHub's reason; the proxy's is reported on its own.
func describeLookup(err error) string {
	if failed, ok := errors.AsType[*lookupError](err); ok {
		err = failed.github
	}
	return release.Describe(err)
}

func (s *Source) List(ctx context.Context) ([]Release, error) {
	return s.lookup(ctx, s.GitHubURL, func(releases []Release) error {
		if len(releases) == 0 {
			return release.InvalidResponse("returned no releases", nil)
		}
		if err := releaseListUsabilityError(releases); err != nil {
			return release.InvalidResponse("returned unusable release metadata", err)
		}
		return nil
	})
}

func (s *Source) lookup(ctx context.Context, githubURL string, usable func([]Release) error) ([]Release, error) {
	proxyURL := fmt.Sprintf("%s?url=%s", s.ProxyBaseURL, url.QueryEscape(githubURL))
	s.debugf("requesting release metadata through the SVM proxy")
	releases, proxyErr := s.list(ctx, proxyURL, usable)
	if proxyErr == nil {
		s.debugf("SVM proxy release metadata is usable")
		return releases, nil
	}
	if ctx.Err() != nil {
		return nil, proxyErr
	}
	s.warnOnce.Do(func() {
		if s.Reporter != nil && !s.Verbose {
			s.Reporter.Warning(fmt.Sprintf("SVM proxy %s; trying GitHub directly", release.Describe(proxyErr)))
		}
	})
	s.debugf("SVM proxy unavailable or unusable (%v); trying GitHub directly", proxyErr)
	releases, githubErr := s.list(ctx, githubURL, usable)
	if githubErr != nil {
		return nil, &lookupError{proxy: proxyErr, github: githubErr}
	}
	s.successOnce.Do(func() {
		if s.Reporter != nil && !s.Verbose {
			s.Reporter.Info("GitHub fallback succeeded")
		}
	})
	s.debugf("direct GitHub API fallback succeeded")
	return releases, nil
}

func (s *Source) debugf(format string, args ...any) {
	if s.Verbose && s.Reporter != nil {
		s.Reporter.Info("Debug: " + fmt.Sprintf(format, args...))
	}
}

func (s *Source) list(ctx context.Context, endpoint string, usable func([]Release) error) ([]Release, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create release request: %w", err)
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch releases: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, fmt.Errorf("%w: %s", release.HTTPStatus(resp.StatusCode), strings.TrimSpace(string(body)))
	}
	var releases []Release
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&releases); err != nil {
		return nil, release.InvalidResponse("returned invalid JSON", err)
	}
	if err := usable(releases); err != nil {
		return nil, err
	}
	return releases, nil
}

func parseTag(tag string) (*semver.Version, error) {
	return semver.NewVersion(strings.TrimPrefix(strings.TrimSpace(tag), "v"))
}

// newestStable returns the release with the highest version that is neither a
// draft nor a prerelease, or nil.
func newestStable(releases []Release) (*Release, *semver.Version) {
	var newest *Release
	var newestVersion *semver.Version
	for i := range releases {
		candidate := &releases[i]
		if candidate.Draft || candidate.Prerelease {
			continue
		}
		version, err := parseTag(candidate.TagName)
		if err != nil {
			continue
		}
		if newestVersion == nil || version.GreaterThan(newestVersion) {
			newest = candidate
			newestVersion = version
		}
	}
	return newest, newestVersion
}

// binary returns the release's validated sb asset.
func (r *Release) binary() (release.Asset, error) {
	for _, raw := range r.Assets {
		if raw.Name != binaryAssetName {
			continue
		}
		asset, err := release.NewAsset(raw.ID, raw.Name, raw.BrowserDownloadURL, raw.Size, raw.Digest)
		if err != nil {
			return release.Asset{}, fmt.Errorf("release %s has unusable %s metadata: %w", r.TagName, binaryAssetName, err)
		}
		return asset, nil
	}
	return release.Asset{}, fmt.Errorf("release %s is missing %s", r.TagName, binaryAssetName)
}

func releaseListUsabilityError(releases []Release) error {
	newest, _ := newestStable(releases)
	if newest == nil {
		return fmt.Errorf("no stable releases with valid semantic versions")
	}
	_, err := newest.binary()
	return err
}

func Select(releases []Release, current *semver.Version) (Candidate, bool, error) {
	newest, newestVersion := newestStable(releases)
	if newest == nil || !newestVersion.GreaterThan(current) {
		return Candidate{}, false, nil
	}
	asset, err := newest.binary()
	if err != nil {
		return Candidate{}, false, err
	}
	return Candidate{Version: newestVersion, Asset: asset}, true, nil
}

type Options struct {
	BuildInfo       buildinfo.Info
	AutoAccept      bool
	OptionalMessage string
	Force           bool
	Confirm         func(string) (bool, error)
	Executable      func() (string, error)
}

// confirmUpdate asks the question unless the update is already accepted.
func confirmUpdate(options Options, question string) (bool, error) {
	if options.AutoAccept {
		return true, nil
	}
	if options.Confirm == nil {
		return false, fmt.Errorf("update confirmation callback is required")
	}
	return options.Confirm(question)
}

func executablePath(options Options) (string, error) {
	executable := options.Executable
	if executable == nil {
		executable = os.Executable
	}
	target, err := executable()
	if err != nil {
		return "", fmt.Errorf("get executable path: %w", err)
	}
	return target, nil
}

// downloadBinary stages the verified candidate beside target. The caller owns
// the staged file.
func downloadBinary(ctx context.Context, source *Source, candidate Candidate, target string) (string, error) {
	source.debugf("downloading verified update for %s", candidate.Version)
	staged, err := release.DownloadVerified(ctx, source.Client, candidate.Asset, 128<<20, filepath.Dir(target), ".sb-update-*")
	if err != nil {
		return "", fmt.Errorf("binary update failed: %w", err)
	}
	if err := release.ValidateLinuxAMD64(staged); err != nil {
		_ = os.Remove(staged)
		return "", fmt.Errorf("binary update failed validation: %w", err)
	}
	return staged, nil
}

// Run moves to sb-rust's newest regular release if there is one, and otherwise
// updates from sb-go's own releases.
func Run(ctx context.Context, source *Source, reporter Reporter, options Options) (bool, error) {
	if reporter == nil {
		return false, fmt.Errorf("self-update reporter is required")
	}
	if options.BuildInfo.DisableSelfUpdate && !options.Force {
		reporter.Warning("Self-update is disabled in this build")
		return false, nil
	}
	if options.Force && options.BuildInfo.DisableSelfUpdate {
		reporter.Info("Forcing self-update despite build configuration")
	}
	source.debugf("starting self-update process")
	source.debugf("current version: %s", options.BuildInfo.Version)
	source.debugf("current git commit: %s", options.BuildInfo.GitCommit)
	source.debugf("auto-update mode: %t", options.AutoAccept)
	current, err := semver.NewVersion(options.BuildInfo.Version)
	if err != nil {
		return false, fmt.Errorf("invalid current version %q: %w", options.BuildInfo.Version, err)
	}
	switch result, err := handOff(ctx, source, reporter, options); {
	case err != nil:
		return false, err
	case result != handoffSkipped:
		return result == handoffDone, nil
	}
	source.debugf("looking for updates in repository: saltyorg/sb-go")
	releases, err := source.List(ctx)
	if err != nil {
		return false, fmt.Errorf("check for updates: %w", err)
	}
	latest, found, err := Select(releases, current)
	if err != nil {
		return false, fmt.Errorf("check for updates: %w", err)
	}
	if !found {
		source.debugf("no update available; current version is the latest")
		reporter.Info(fmt.Sprintf("Current binary is the latest version: %s", options.BuildInfo.Version))
		return false, nil
	}
	if options.AutoAccept {
		source.debugf("auto-update enabled; proceeding without confirmation")
	}
	reporter.Info(fmt.Sprintf("New sb CLI version available: %s (current: %s)", latest.Version, current))
	confirmed, err := confirmUpdate(options, "Do you want to update")
	if err != nil {
		return false, err
	}
	if !confirmed {
		reporter.Warning("Update of sb CLI cancelled")
		return false, nil
	}
	target, err := executablePath(options)
	if err != nil {
		return false, err
	}
	staged, err := downloadBinary(ctx, source, latest, target)
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(staged) }()
	if err := release.Activate(staged, target, 0755); err != nil {
		return false, fmt.Errorf("binary update failed: %w", err)
	}
	source.debugf("update successful; previous version: %s, new version: %s", current, latest.Version)
	reporter.Info(fmt.Sprintf("Successfully updated sb CLI to version: %s", latest.Version))
	if options.OptionalMessage != "" {
		reporter.Warning(options.OptionalMessage)
	}
	return true, nil
}
