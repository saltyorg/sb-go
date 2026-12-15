package selfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/saltyorg/sb-go/executor"
	"github.com/saltyorg/sb-go/release"

	"github.com/Masterminds/semver/v3"
)

const handoffChannel = "release"

// Replaced in tests.
var (
	activateHandoff   = release.Activate
	trialRunTimeout   = 10 * time.Second
	completionTimeout = time.Minute
)

type handoffResult int

const (
	// handoffSkipped leaves the update to sb-go's own releases.
	handoffSkipped handoffResult = iota
	handoffDeclined
	handoffDone
)

// handOff replaces sb-go with sb-rust's newest regular release. Without one,
// or when it can't be installed, sb-go's own update goes on. An error means
// that nothing may go on: the run was canceled, the question wasn't answered,
// or sb-go has been replaced already.
func handOff(ctx context.Context, source *Source, reporter Reporter, options Options) (handoffResult, error) {
	skip := func(reason string) (handoffResult, error) {
		if err := ctx.Err(); err != nil {
			return handoffSkipped, fmt.Errorf("move to the new sb: %w", err)
		}
		reporter.Warning(fmt.Sprintf("Could not move to the new sb: %s; using sb-go's own releases instead", reason))
		return handoffSkipped, nil
	}

	source.debugf("looking for a regular release in repository: saltyorg/sb-rust")
	releases, err := source.lookup(ctx, source.HandoffURL, handoffUsabilityError)
	if err != nil {
		source.debugf("sb-rust release lookup failed: %v", err)
		return skip("release lookup " + describeLookup(err))
	}
	latest, found, err := selectHandoff(releases)
	if err != nil {
		return skip(release.Summarize(err))
	}
	if !found {
		source.debugf("saltyorg/sb-rust has no regular release yet")
		return handoffSkipped, nil
	}

	reporter.Info(fmt.Sprintf("The new sb, which replaces sb-go, is available: %s (current: sb-go %s)", latest.Version, options.BuildInfo.Version))
	confirmed, err := confirmUpdate(options, "Do you want to replace sb-go with the new sb")
	if err != nil {
		return handoffSkipped, err
	}
	if !confirmed {
		reporter.Warning("Move to the new sb cancelled")
		return handoffDeclined, nil
	}

	target, err := executablePath(options)
	if err != nil {
		return handoffSkipped, err
	}
	staged, err := downloadBinary(ctx, source, latest, target)
	if err != nil {
		return skip(describeDownload(err))
	}
	defer func() { _ = os.Remove(staged) }()
	if err := tryHandoffBinary(ctx, staged, latest.Version); err != nil {
		return skip(release.Summarize(err))
	}
	if err := activateHandoff(staged, target, 0755); err != nil {
		// The staged file is gone once it has replaced sb-go.
		if _, statErr := os.Lstat(staged); statErr == nil {
			return skip(release.Summarize(err))
		}
		return handoffSkipped, fmt.Errorf("move to the new sb: %w", err)
	}

	reporter.Info(fmt.Sprintf("Successfully moved to the new sb, version %s", latest.Version))
	installCompletion(ctx, target, reporter)
	if options.OptionalMessage != "" {
		reporter.Warning(options.OptionalMessage)
	}
	return handoffDone, nil
}

// installCompletion replaces sb-go's shell completion, which calls commands
// the new sb doesn't have, with the new sb's for every installed shell. The
// move is done either way.
func installCompletion(ctx context.Context, target string, reporter Reporter) {
	ctx, cancel := context.WithTimeout(ctx, completionTimeout)
	defer cancel()
	result, err := executor.Run(ctx, target,
		executor.WithArgs("completion", "install"),
		executor.WithWorkingDir("/"),
		executor.WithOutputMode(executor.OutputModeCombined),
	)
	if result != nil {
		for line := range strings.Lines(string(result.Combined)) {
			if line = strings.TrimSpace(line); line != "" {
				reporter.Info(line)
			}
		}
	}
	if err == nil {
		return
	}
	if ctx.Err() != nil {
		err = fmt.Errorf("it did not finish: %w", ctx.Err())
	}
	reporter.Warning(fmt.Sprintf("Could not install shell completion for the new sb (%s); run sudo sb completion install", release.Summarize(err)))
}

// selectHandoff returns sb-rust's newest regular release. A prerelease tag
// counts as a prerelease even when the release isn't marked as one.
func selectHandoff(releases []Release) (Candidate, bool, error) {
	regular := slices.DeleteFunc(slices.Clone(releases), func(candidate Release) bool {
		version, err := parseTag(candidate.TagName)
		return err != nil || version.Prerelease() != ""
	})
	newest, version := newestStable(regular)
	if newest == nil {
		return Candidate{}, false, nil
	}
	asset, err := newest.binary()
	if err != nil {
		return Candidate{}, false, err
	}
	return Candidate{Version: version, Asset: asset}, true, nil
}

// handoffUsabilityError accepts a list without a regular release: that is the
// answer until sb-rust has one.
func handoffUsabilityError(releases []Release) error {
	if _, _, err := selectHandoff(releases); err != nil {
		return release.InvalidResponse("returned unusable release metadata: "+err.Error(), nil)
	}
	return nil
}

// describeDownload names a network failure without its URL, which can be long
// and signed.
func describeDownload(err error) string {
	_, requestFailed := errors.AsType[*url.Error](err)
	networkErr, ok := errors.AsType[net.Error](err)
	if requestFailed || ok && networkErr.Timeout() {
		return "download failed: " + release.Describe(err)
	}
	return release.Summarize(err)
}

// tryHandoffBinary runs the staged binary, which unlike sb-go depends on the
// host's C library, and checks that it is the release asked for.
func tryHandoffBinary(ctx context.Context, staged string, want *semver.Version) error {
	if err := os.Chmod(staged, 0755); err != nil {
		return fmt.Errorf("make the new sb executable: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, trialRunTimeout)
	defer cancel()
	result, err := executor.Run(ctx, staged,
		executor.WithArgs("version", "--json"),
		executor.WithEnv([]string{}),
		executor.WithWorkingDir(filepath.Dir(staged)),
		executor.WithOutputMode(executor.OutputModeCapture),
	)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("the new sb did not answer version --json: %w", ctx.Err())
		}
		if stderr := strings.TrimSpace(string(result.Stderr)); stderr != "" {
			err = fmt.Errorf("%w: %s", err, stderr)
		}
		return fmt.Errorf("the new sb does not run on this host: %w", err)
	}
	var reported struct {
		Version string `json:"version"`
		Channel string `json:"channel"`
	}
	if err := json.Unmarshal(result.Stdout, &reported); err != nil {
		return fmt.Errorf("the new sb gave an unusable answer to version --json: %w", err)
	}
	if reported.Version != want.String() {
		return fmt.Errorf("the new sb reports version %q, not %q", reported.Version, want)
	}
	if reported.Channel != handoffChannel {
		return fmt.Errorf("the new sb reports channel %q, not %q", reported.Channel, handoffChannel)
	}
	return nil
}
