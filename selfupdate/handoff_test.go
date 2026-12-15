package selfupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/saltyorg/sb-go/buildinfo"
	"github.com/saltyorg/sb-go/release"
)

// fakeBinaryMarker separates this test binary's own ELF image from what a fake
// release of it answers to `version --json`, and how its `completion install`
// behaves. The trial run has an empty environment, so the answers have to
// travel inside the file.
const fakeBinaryMarker = "\x00fake-sb-release\x00"

// fakeRecordVariable names a file where the fake's `completion install` notes
// that it ran, and as which file.
const fakeRecordVariable = "SB_GO_TEST_FAKE_RECORD"

func TestMain(m *testing.M) {
	switch {
	case slices.Equal(os.Args[1:], []string{"version", "--json"}):
		os.Exit(answerAsFakeBinary())
	case slices.Equal(os.Args[1:], []string{"completion", "install"}):
		os.Exit(installAsFakeBinary())
	}
	os.Exit(m.Run())
}

// fakeAnswers returns what the running fake binary answers to `version
// --json` and how its `completion install` behaves.
func fakeAnswers() (version, completion string, ok bool) {
	executable, err := os.Executable()
	if err != nil {
		return "", "", false
	}
	content, err := os.ReadFile(executable)
	if err != nil {
		return "", "", false
	}
	index := bytes.LastIndex(content, []byte(fakeBinaryMarker))
	if index < 0 {
		return "", "", false
	}
	version, completion, _ = strings.Cut(string(content[index+len(fakeBinaryMarker):]), "\x00")
	return version, completion, true
}

func installAsFakeBinary() int {
	_, completion, ok := fakeAnswers()
	if !ok {
		return 92
	}
	if record := os.Getenv(fakeRecordVariable); record != "" {
		executable, _ := os.Executable()
		if err := os.WriteFile(record, []byte(executable), 0600); err != nil {
			return 94
		}
	}
	switch completion {
	case "hang":
		time.Sleep(time.Minute)
	case "fail":
		fmt.Println("Installed bash completion: /usr/local/share/bash-completion/completions/sb.bash")
		fmt.Fprintln(os.Stderr, "✗ could not write /etc/fish/completions/sb.fish")
		return 1
	}
	fmt.Println("Installed bash completion: /usr/local/share/bash-completion/completions/sb.bash")
	fmt.Println("Skipped zsh completion: shell is not installed")
	return 0
}

func answerAsFakeBinary() int {
	answer, _, ok := fakeAnswers()
	if !ok {
		return 92
	}
	if answer == "hang" {
		time.Sleep(time.Minute)
	}
	if answer == "crash" {
		fmt.Fprintln(os.Stderr, "version `GLIBC_9.99' not found")
		return 1
	}
	if len(os.Environ()) != 0 {
		return 93
	}
	fmt.Println(answer)
	return 0
}

// fakeBinary returns an executable that gives answer to `version --json`
// and whose `completion install` succeeds.
func fakeBinary(t *testing.T, answer string) []byte {
	t.Helper()
	return fakeBinaryWithCompletion(t, answer, "ok")
}

// fakeBinaryWithCompletion returns an executable that gives answer to `version
// --json` and whose `completion install` behaves as completion says: ok, fail
// or hang.
func fakeBinaryWithCompletion(t *testing.T, answer, completion string) []byte {
	t.Helper()
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("released sb binaries are linux/amd64")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	return append(append(content, fakeBinaryMarker...), answer+"\x00"+completion...)
}

func versionJSON(version, channel string) string {
	return fmt.Sprintf(`{"schema":1,"version":%q,"git_commit":"abc1234","channel":%q}`, version, channel)
}

const (
	sbRustPath = "/repos/saltyorg/sb-rust/releases"
	sbGoPath   = "/repos/saltyorg/sb-go/releases"
)

// fakeReleases serves the release API of both repositories, through the proxy
// and directly, and their downloads.
type fakeReleases struct {
	t         *testing.T
	server    *httptest.Server
	responses map[string]http.HandlerFunc
	downloads map[string][]byte

	mu       sync.Mutex
	requests []string
}

func newFakeReleases(t *testing.T) *fakeReleases {
	t.Helper()
	fake := &fakeReleases{
		t:         t,
		responses: make(map[string]http.HandlerFunc),
		downloads: make(map[string][]byte),
	}
	fake.server = httptest.NewTLSServer(http.HandlerFunc(fake.serve))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeReleases) serve(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/version" {
		asked, err := url.Parse(r.URL.Query().Get("url"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		path = asked.Path
	}
	f.mu.Lock()
	f.requests = append(f.requests, path)
	f.mu.Unlock()
	if respond, ok := f.responses[path]; ok {
		respond(w, r)
		return
	}
	if content, ok := f.downloads[path]; ok {
		_, _ = w.Write(content)
		return
	}
	http.NotFound(w, r)
}

func (f *fakeReleases) requested(part string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.requests, func(path string) bool { return strings.Contains(path, part) })
}

// publish serves content as name and returns its release asset.
func (f *fakeReleases) publish(repository, tag, name string, content []byte) Asset {
	path := fmt.Sprintf("/%s/releases/download/%s/%s", repository, tag, name)
	f.downloads[path] = content
	return Asset{
		ID:                 int64(len(f.downloads)),
		Name:               name,
		Size:               int64(len(content)),
		Digest:             fmt.Sprintf("sha256:%x", sha256.Sum256(content)),
		BrowserDownloadURL: f.server.URL + path,
	}
}

func (f *fakeReleases) list(path string, releases ...Release) {
	if releases == nil {
		releases = []Release{}
	}
	body, err := json.Marshal(releases)
	if err != nil {
		f.t.Fatal(err)
	}
	f.responses[path] = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }
}

func (f *fakeReleases) source(verbose bool, reporter Reporter) *Source {
	f.t.Helper()
	source, err := NewSource(f.server.URL+"/version", verbose, reporter)
	if err != nil {
		f.t.Fatal(err)
	}
	source.GitHubURL = f.server.URL + sbGoPath
	source.HandoffURL = f.server.URL + sbRustPath
	source.Client = f.server.Client()
	source.Client.Timeout = 20 * time.Second
	return source
}

type handoffReporter struct {
	infos, warnings []string
}

func (r *handoffReporter) Info(message string)    { r.infos = append(r.infos, message) }
func (r *handoffReporter) Warning(message string) { r.warnings = append(r.warnings, message) }

func (r *handoffReporter) moveFailures() []string {
	return slices.DeleteFunc(slices.Clone(r.warnings), func(message string) bool {
		return !strings.Contains(message, "Could not move to the new sb")
	})
}

const installedBinary = "installed sb-go 0.1.7"

// installedSB is an sb-go 0.1.7 that self-updates from fake's releases.
type installedSB struct {
	t        *testing.T
	fake     *fakeReleases
	target   string
	reporter *handoffReporter
	options  Options
	verbose  bool
}

func newInstalledSB(t *testing.T, fake *fakeReleases) *installedSB {
	t.Helper()
	target := filepath.Join(t.TempDir(), "sb")
	if err := os.WriteFile(target, []byte(installedBinary), 0755); err != nil {
		t.Fatal(err)
	}
	return &installedSB{
		t: t, fake: fake, target: target, reporter: &handoffReporter{},
		options: Options{
			BuildInfo:  buildinfo.Info{Version: "0.1.7"},
			AutoAccept: true,
			Executable: func() (string, error) { return target, nil },
		},
	}
}

func (i *installedSB) run(ctx context.Context) (bool, error) {
	i.t.Helper()
	return Run(ctx, i.fake.source(i.verbose, i.reporter), i.reporter, i.options)
}

func (i *installedSB) requireInstalled(want []byte) {
	i.t.Helper()
	got, err := os.ReadFile(i.target)
	if err != nil {
		i.t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		i.t.Fatalf("installed binary is not the expected one (%d bytes, want %d)", len(got), len(want))
	}
	i.requireNoStagedFiles()
}

func (i *installedSB) requireNoStagedFiles() {
	i.t.Helper()
	staged, err := filepath.Glob(filepath.Join(filepath.Dir(i.target), ".sb-update-*"))
	if err != nil {
		i.t.Fatal(err)
	}
	if len(staged) != 0 {
		i.t.Fatalf("staged files left behind: %v", staged)
	}
}

// publishNewerSBGo publishes sb-go 0.1.8 and returns its binary.
func publishNewerSBGo(t *testing.T, fake *fakeReleases) []byte {
	t.Helper()
	content := fakeBinary(t, "sb-go 0.1.8")
	fake.list(sbGoPath, Release{TagName: "0.1.8", Assets: []Asset{
		fake.publish("sb-go", "0.1.8", "sb_linux_amd64", content),
	}})
	return content
}

func TestRunHandsOffToStableSBRust(t *testing.T) {
	tests := map[string]func(stable Release) []Release{
		"only release": func(stable Release) []Release { return []Release{stable} },
		"behind newer prereleases and drafts": func(stable Release) []Release {
			return []Release{
				{TagName: "3.0.0", Draft: true},
				{TagName: "2.0.0-rc.1", Prerelease: true},
				{TagName: "1.1.0-rc.1"},
				stable,
				{TagName: "1.0.0-rc.4", Prerelease: true},
			}
		},
	}
	for name, releases := range tests {
		t.Run(name, func(t *testing.T) {
			fake := newFakeReleases(t)
			publishNewerSBGo(t, fake)
			content := fakeBinary(t, versionJSON("1.0.0", "release"))
			fake.list(sbRustPath, releases(Release{TagName: "1.0.0", Assets: []Asset{
				fake.publish("sb-rust", "1.0.0", "sb_linux_amd64_beta", []byte("beta")),
				fake.publish("sb-rust", "1.0.0", "sb_linux_arm64", []byte("arm64")),
				fake.publish("sb-rust", "1.0.0", "sb_linux_amd64", content),
			}})...)
			sb := newInstalledSB(t, fake)
			sb.options.OptionalMessage = "Re-run the update command"

			updated, err := sb.run(t.Context())
			if err != nil || !updated {
				t.Fatalf("Run() = %t, %v", updated, err)
			}
			sb.requireInstalled(content)
			info, err := os.Stat(sb.target)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0755 {
				t.Fatalf("installed mode = %o", info.Mode().Perm())
			}
			if fake.requested("sb-go") || fake.requested("beta") {
				t.Fatalf("unexpected requests: %v", fake.requests)
			}
			if !slices.Equal(sb.reporter.warnings, []string{"Re-run the update command"}) {
				t.Fatalf("warnings = %q", sb.reporter.warnings)
			}
		})
	}
}

// recordCompletion returns the file that the fake's `completion install`
// writes to when it runs.
func recordCompletion(t *testing.T) string {
	t.Helper()
	record := filepath.Join(t.TempDir(), "completion-install")
	t.Setenv(fakeRecordVariable, record)
	return record
}

// sb-go's completion files call a command the new sb doesn't have, so the new
// sb replaces them as soon as it is in place, whatever the user runs next.
func TestRunInstallsCompletionOfNewSB(t *testing.T) {
	for name, message := range map[string]string{"sb update": "Re-run the update command", "sb self-update": ""} {
		t.Run(name, func(t *testing.T) {
			record := recordCompletion(t)
			fake := newFakeReleases(t)
			want := publishHandoff(t, fake)
			sb := newInstalledSB(t, fake)
			sb.options.OptionalMessage = message

			if updated, err := sb.run(t.Context()); err != nil || !updated {
				t.Fatalf("Run() = %t, %v", updated, err)
			}
			sb.requireInstalled(want)
			ranAs, err := os.ReadFile(record)
			if err != nil {
				t.Fatalf("completion install did not run: %v", err)
			}
			if string(ranAs) != sb.target {
				t.Fatalf("completion install ran as %q, want the installed %q", ranAs, sb.target)
			}
			if !slices.Contains(sb.reporter.infos, "Installed bash completion: /usr/local/share/bash-completion/completions/sb.bash") ||
				!slices.Contains(sb.reporter.infos, "Skipped zsh completion: shell is not installed") {
				t.Fatalf("infos = %q, want the output of completion install", sb.reporter.infos)
			}
			var wantWarnings []string
			if message != "" {
				wantWarnings = []string{message}
			}
			if !slices.Equal(sb.reporter.warnings, wantWarnings) {
				t.Fatalf("warnings = %q, want %q", sb.reporter.warnings, wantWarnings)
			}
		})
	}
}

// The new sb is in place either way; only completion is left to do.
func TestRunKeepsHandoffWhenCompletionInstallFails(t *testing.T) {
	for name, behaviour := range map[string]string{"fails": "fail", "does not finish": "hang"} {
		t.Run(name, func(t *testing.T) {
			original := completionTimeout
			completionTimeout = 200 * time.Millisecond
			t.Cleanup(func() { completionTimeout = original })
			recordCompletion(t)
			fake := newFakeReleases(t)
			content := fakeBinaryWithCompletion(t, versionJSON("1.0.0", "release"), behaviour)
			fake.list(sbRustPath, Release{TagName: "1.0.0", Assets: []Asset{
				fake.publish("sb-rust", "1.0.0", "sb_linux_amd64", content),
			}})
			publishNewerSBGo(t, fake)
			sb := newInstalledSB(t, fake)

			updated, err := sb.run(t.Context())
			if err != nil || !updated {
				t.Fatalf("Run() = %t, %v", updated, err)
			}
			sb.requireInstalled(content)
			if len(sb.reporter.warnings) != 1 || !strings.Contains(sb.reporter.warnings[0], "sudo sb completion install") ||
				strings.Contains(sb.reporter.warnings[0], "\n") {
				t.Fatalf("warnings = %q, want one naming sudo sb completion install", sb.reporter.warnings)
			}
			if behaviour == "fail" && !slices.Contains(sb.reporter.infos, "✗ could not write /etc/fish/completions/sb.fish") {
				t.Fatalf("infos = %q, want the output of completion install", sb.reporter.infos)
			}
		})
	}
}

// Only a binary that replaced sb-go installs its completion.
func TestRunInstallsNoCompletionWithoutHandoff(t *testing.T) {
	record := recordCompletion(t)
	fake := newFakeReleases(t)
	fake.list(sbRustPath, Release{TagName: "1.0.0", Assets: []Asset{
		fake.publish("sb-rust", "1.0.0", "sb_linux_amd64", fakeBinary(t, versionJSON("1.0.0", "beta"))),
	}})
	want := publishNewerSBGo(t, fake)
	sb := newInstalledSB(t, fake)
	if updated, err := sb.run(t.Context()); err != nil || !updated {
		t.Fatalf("Run() = %t, %v", updated, err)
	}
	sb.requireInstalled(want)
	if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completion install ran without a hand-off: %v", err)
	}
}

func TestRunStaysQuietlyOnSBGoWithoutRegularRelease(t *testing.T) {
	tests := map[string][]Release{
		"no releases": {},
		"prerelease":  {{TagName: "1.0.0-rc.4", Prerelease: true}},
		"prerelease without a prerelease tag": {
			{TagName: "1.0.0", Prerelease: true},
		},
		"prerelease tag not marked as one": {{TagName: "1.0.0-rc.5"}},
		"draft":                            {{TagName: "1.0.0", Draft: true}},
		"tag that is no version":           {{TagName: "nightly"}},
	}
	for name, releases := range tests {
		t.Run(name, func(t *testing.T) {
			fake := newFakeReleases(t)
			want := publishNewerSBGo(t, fake)
			content := fakeBinary(t, versionJSON("1.0.0", "release"))
			for i := range releases {
				releases[i].Assets = []Asset{fake.publish("sb-rust", releases[i].TagName, "sb_linux_amd64", content)}
			}
			fake.list(sbRustPath, releases...)
			sb := newInstalledSB(t, fake)

			updated, err := sb.run(t.Context())
			if err != nil || !updated {
				t.Fatalf("Run() = %t, %v", updated, err)
			}
			sb.requireInstalled(want)
			if len(sb.reporter.warnings) != 0 {
				t.Fatalf("warnings = %q, want none", sb.reporter.warnings)
			}
			if fake.requested("sb-rust/releases/download") {
				t.Fatalf("sb-rust was downloaded: %v", fake.requests)
			}
		})
	}
}

func TestRunFallsBackToSBGo(t *testing.T) {
	good := func(t *testing.T) []byte { return fakeBinary(t, versionJSON("1.0.0", "release")) }
	stable := func(assets ...Asset) Release { return Release{TagName: "1.0.0", Assets: assets} }
	tests := map[string]struct {
		publish func(*testing.T, *fakeReleases)
		reason  string
	}{
		"lookup fails": {func(_ *testing.T, fake *fakeReleases) {
			fake.responses[sbRustPath] = func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "private \x1b[31mbody", http.StatusBadGateway)
			}
		}, "HTTP 502"},
		"lookup answers no release list": {func(_ *testing.T, fake *fakeReleases) {
			fake.responses[sbRustPath] = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }
		}, "invalid JSON"},
		"only a beta asset": {func(t *testing.T, fake *fakeReleases) {
			fake.list(sbRustPath, stable(fake.publish("sb-rust", "1.0.0", "sb_linux_amd64_beta", good(t))))
		}, "missing sb_linux_amd64"},
		"missing digest": {func(t *testing.T, fake *fakeReleases) {
			asset := fake.publish("sb-rust", "1.0.0", "sb_linux_amd64", good(t))
			asset.Digest = ""
			fake.list(sbRustPath, stable(asset))
		}, "missing a SHA-256 digest"},
		"mismatched digest": {func(t *testing.T, fake *fakeReleases) {
			asset := fake.publish("sb-rust", "1.0.0", "sb_linux_amd64", good(t))
			asset.Digest = testAssetDigest
			fake.list(sbRustPath, stable(asset))
		}, "SHA-256 mismatch"},
		"download missing": {func(t *testing.T, fake *fakeReleases) {
			asset := fake.publish("sb-rust", "1.0.0", "sb_linux_amd64", good(t))
			clear(fake.downloads)
			fake.list(sbRustPath, stable(asset))
		}, "404"},
		"not an executable": {func(_ *testing.T, fake *fakeReleases) {
			fake.list(sbRustPath, stable(fake.publish("sb-rust", "1.0.0", "sb_linux_amd64", []byte("<html>"))))
		}, "ELF"},
		"does not start": {func(t *testing.T, fake *fakeReleases) {
			fake.list(sbRustPath, stable(fake.publish("sb-rust", "1.0.0", "sb_linux_amd64", fakeBinary(t, "crash"))))
		}, "GLIBC_9.99"},
		"cannot be started": {func(t *testing.T, fake *fakeReleases) {
			content := good(t)
			content[16] = 1 // ELF e_type ET_REL: an object file, which exec refuses
			fake.list(sbRustPath, stable(fake.publish("sb-rust", "1.0.0", "sb_linux_amd64", content)))
		}, "new sb: the new sb does not run on this host"},
		"does not answer": {func(t *testing.T, fake *fakeReleases) {
			original := trialRunTimeout
			trialRunTimeout = 100 * time.Millisecond
			t.Cleanup(func() { trialRunTimeout = original })
			fake.list(sbRustPath, stable(fake.publish("sb-rust", "1.0.0", "sb_linux_amd64", fakeBinary(t, "hang"))))
		}, "did not answer version --json"},
		"reports no version": {func(t *testing.T, fake *fakeReleases) {
			fake.list(sbRustPath, stable(fake.publish("sb-rust", "1.0.0", "sb_linux_amd64", fakeBinary(t, "hello"))))
		}, "version --json"},
		"reports another version": {func(t *testing.T, fake *fakeReleases) {
			fake.list(sbRustPath, stable(fake.publish("sb-rust", "1.0.0", "sb_linux_amd64", fakeBinary(t, versionJSON("1.0.0-rc.4", "release")))))
		}, `version "1.0.0-rc.4"`},
		"reports the beta channel": {func(t *testing.T, fake *fakeReleases) {
			fake.list(sbRustPath, stable(fake.publish("sb-rust", "1.0.0", "sb_linux_amd64", fakeBinary(t, versionJSON("1.0.0", "beta")))))
		}, `channel "beta"`},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			fake := newFakeReleases(t)
			test.publish(t, fake)
			want := publishNewerSBGo(t, fake)
			sb := newInstalledSB(t, fake)

			updated, err := sb.run(t.Context())
			if err != nil || !updated {
				t.Fatalf("Run() = %t, %v", updated, err)
			}
			sb.requireInstalled(want)
			failures := sb.reporter.moveFailures()
			if len(failures) != 1 || !strings.Contains(failures[0], test.reason) {
				t.Fatalf("move failures = %q, want one naming %q", failures, test.reason)
			}
			if strings.ContainsAny(failures[0], "\n\x1b") {
				t.Fatalf("move failure is not one plain line: %q", failures[0])
			}
		})
	}
}

// A host that can't move yet, on the newest sb-go, goes on with its update.
func TestRunKeepsCurrentSBGoWhenHandoffFails(t *testing.T) {
	fake := newFakeReleases(t)
	fake.list(sbRustPath, Release{TagName: "1.0.0"})
	fake.list(sbGoPath, Release{TagName: "0.1.7", Assets: []Asset{
		fake.publish("sb-go", "0.1.7", "sb_linux_amd64", []byte(installedBinary)),
	}})
	sb := newInstalledSB(t, fake)
	updated, err := sb.run(t.Context())
	if err != nil || updated {
		t.Fatalf("Run() = %t, %v", updated, err)
	}
	sb.requireInstalled([]byte(installedBinary))
	if len(sb.reporter.moveFailures()) != 1 {
		t.Fatalf("warnings = %q", sb.reporter.warnings)
	}
}

func publishHandoff(t *testing.T, fake *fakeReleases) []byte {
	t.Helper()
	content := fakeBinary(t, versionJSON("1.0.0", "release"))
	fake.list(sbRustPath, Release{TagName: "1.0.0", Assets: []Asset{
		fake.publish("sb-rust", "1.0.0", "sb_linux_amd64", content),
	}})
	return content
}

func TestRunAsksBeforeHandoff(t *testing.T) {
	failed := errors.New("no answer")
	tests := map[string]struct {
		answer  bool
		err     error
		updated bool
	}{
		"accepted": {answer: true, updated: true},
		"declined": {},
		"unread":   {err: failed},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			fake := newFakeReleases(t)
			publishNewerSBGo(t, fake)
			want := publishHandoff(t, fake)
			if !test.updated {
				want = []byte(installedBinary)
			}
			sb := newInstalledSB(t, fake)
			sb.options.AutoAccept = false
			var questions []string
			sb.options.Confirm = func(question string) (bool, error) {
				questions = append(questions, question)
				return test.answer, test.err
			}
			updated, err := sb.run(t.Context())
			if !errors.Is(err, test.err) || updated != test.updated {
				t.Fatalf("Run() = %t, %v", updated, err)
			}
			sb.requireInstalled(want)
			if len(questions) != 1 || !strings.Contains(questions[0], "new sb") {
				t.Fatalf("questions = %q", questions)
			}
			if !test.updated && fake.requested("download") {
				t.Fatalf("downloaded without consent: %v", fake.requests)
			}
		})
	}
}

func TestRunDoesNotHandOffDisabledBuild(t *testing.T) {
	fake := newFakeReleases(t)
	want := publishHandoff(t, fake)
	sb := newInstalledSB(t, fake)
	sb.options.BuildInfo.DisableSelfUpdate = true
	if updated, err := sb.run(t.Context()); err != nil || updated {
		t.Fatalf("Run() = %t, %v", updated, err)
	}
	sb.requireInstalled([]byte(installedBinary))
	if len(fake.requests) != 0 {
		t.Fatalf("disabled build made requests: %v", fake.requests)
	}

	sb.options.Force = true
	if updated, err := sb.run(t.Context()); err != nil || !updated {
		t.Fatalf("forced Run() = %t, %v", updated, err)
	}
	sb.requireInstalled(want)
}

func TestRunStopsWhenCanceledDuringHandoff(t *testing.T) {
	fake := newFakeReleases(t)
	publishNewerSBGo(t, fake)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake.responses[sbRustPath] = func(http.ResponseWriter, *http.Request) {
		cancel()
		<-ctx.Done()
	}
	sb := newInstalledSB(t, fake)
	if updated, err := sb.run(ctx); !errors.Is(err, context.Canceled) || updated {
		t.Fatalf("Run() = %t, %v", updated, err)
	}
	sb.requireInstalled([]byte(installedBinary))
	if len(sb.reporter.moveFailures()) != 0 || fake.requested("sb-go") {
		t.Fatalf("went on after cancellation: warnings %q, requests %v", sb.reporter.warnings, fake.requests)
	}
}

func TestRunFallsBackWhenActivationLeavesSBGoInPlace(t *testing.T) {
	fake := newFakeReleases(t)
	publishHandoff(t, fake)
	fake.list(sbGoPath, Release{TagName: "0.1.7", Assets: []Asset{
		fake.publish("sb-go", "0.1.7", "sb_linux_amd64", []byte(installedBinary)),
	}})
	replaceActivate(t, func(string, string, os.FileMode) error { return errors.New("device or resource busy") })
	sb := newInstalledSB(t, fake)
	if updated, err := sb.run(t.Context()); err != nil || updated {
		t.Fatalf("Run() = %t, %v", updated, err)
	}
	sb.requireInstalled([]byte(installedBinary))
	if failures := sb.reporter.moveFailures(); len(failures) != 1 || !strings.Contains(failures[0], "busy") {
		t.Fatalf("move failures = %q", failures)
	}
}

// Once the new sb is in place, sb-go must neither go on nor replace it again.
func TestRunStopsWhenActivationFailsAfterReplacing(t *testing.T) {
	fake := newFakeReleases(t)
	publishNewerSBGo(t, fake)
	want := publishHandoff(t, fake)
	failed := errors.New("sync directory")
	replaceActivate(t, func(staged, target string, mode os.FileMode) error {
		return errors.Join(release.Activate(staged, target, mode), failed)
	})
	sb := newInstalledSB(t, fake)
	if updated, err := sb.run(t.Context()); !errors.Is(err, failed) || updated {
		t.Fatalf("Run() = %t, %v", updated, err)
	}
	sb.requireInstalled(want)
}

func replaceActivate(t *testing.T, replacement func(string, string, os.FileMode) error) {
	t.Helper()
	original := activateHandoff
	activateHandoff = replacement
	t.Cleanup(func() { activateHandoff = original })
}

func TestNewSourceNamesBothRepositories(t *testing.T) {
	source, err := NewSource("https://svm.example/version", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if source.GitHubURL != "https://api.github.com"+sbGoPath || source.HandoffURL != "https://api.github.com"+sbRustPath {
		t.Fatalf("GitHubURL = %q, HandoffURL = %q", source.GitHubURL, source.HandoffURL)
	}
}

func TestRunReportsMissingRegularReleaseWhenVerbose(t *testing.T) {
	fake := newFakeReleases(t)
	fake.list(sbRustPath, Release{TagName: "1.0.0-rc.4", Prerelease: true})
	publishNewerSBGo(t, fake)
	sb := newInstalledSB(t, fake)
	sb.verbose = true
	if _, err := sb.run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(sb.reporter.infos, func(message string) bool {
		return strings.HasPrefix(message, "Debug: ") && strings.Contains(message, "no regular release")
	}) {
		t.Fatalf("infos = %q", sb.reporter.infos)
	}
}

// Failures of the connection are named without the URL, which is signed.
// System call errors look like network errors to net.Error but aren't.
func TestDescribeDownload(t *testing.T) {
	tests := map[string]struct {
		err  error
		want string
	}{
		"connection": {
			&url.Error{Op: "Get", URL: "https://assets.example/sb?signature=secret", Err: errors.New("connection reset")},
			"download failed: network request failed (connection reset)",
		},
		"timeout":   {context.DeadlineExceeded, "download failed: timed out"},
		"full disk": {&os.PathError{Op: "write", Path: "/x", Err: syscall.ENOSPC}, "write /x: no space left on device"},
		"digest":    {errors.New("SHA-256\nmismatch"), "SHA-256 mismatch"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if got := describeDownload(fmt.Errorf("wrapped: %w", test.err)); strings.TrimPrefix(got, "wrapped: ") != test.want {
				t.Fatalf("describeDownload() = %q, want %q", got, test.want)
			}
		})
	}
}
