package app

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SpiralTower/cnb-sync/internal/backup"
	"github.com/SpiralTower/cnb-sync/internal/config"
)

func TestExplicitCommandsEndToEnd(t *testing.T) {
	t.Parallel()
	server := newAppDAV(t)
	defer server.Close()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, filepath.Join(source, "nested"), 0o750)
	writeAppFile(t, filepath.Join(source, "current.txt"), []byte("current"), 0o640)
	writeAppFile(t, filepath.Join(source, ".hidden"), []byte("hidden"), 0o600)
	writeAppFile(t, filepath.Join(source, "nested", "old.txt"), []byte("old"), 0o644)
	if err := os.Symlink("current.txt", filepath.Join(source, "link")); err != nil {
		t.Fatal(err)
	}
	before := snapshotTree(t, source)

	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.Language = config.LanguageEnglish
	cfg.WebDAV = config.WebDAVConfig{
		BaseURL:    server.URL(),
		Username:   "user",
		Password:   "pass",
		Auth:       config.AuthBasic,
		RemoteRoot: "/backup",
	}
	cfg.Storage.TempDir = filepath.Join(base, "work")
	cfg.Archive.Password = "archive-secret"
	cfg.Profiles = []config.Profile{{
		Name:      "app",
		SourceDir: source,
		RemoteDir: "/app",
	}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	fixedNow := time.Date(2026, 12, 3, 8, 9, 10, 0, time.UTC)
	run := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		application := New("test", strings.NewReader(""), &out, &errOut, false)
		application.ConfigPath = configPath
		application.Now = func() time.Time { return fixedNow }
		code := application.Run(args)
		return code, out.String(), errOut.String()
	}

	code, output, errOutput := run("--upload", "app", "--yes")
	if code != 0 {
		t.Fatalf("upload code = %d, stderr = %q", code, errOutput)
	}
	if !strings.Contains(output, "Upload complete") {
		t.Fatalf("upload output = %q", output)
	}

	code, output, errOutput = run("--list", "app")
	if code != 0 {
		t.Fatalf("list code = %d, stderr = %q", code, errOutput)
	}
	if !strings.Contains(output, "app_20261203T080910Z.tar.gz.age") {
		t.Fatalf("list output = %q", output)
	}

	writeAppFile(t, filepath.Join(source, "current.txt"), []byte("modified"), 0o600)
	writeAppFile(t, filepath.Join(source, "extra.txt"), []byte("extra"), 0o600)
	if err := os.Remove(filepath.Join(source, "nested", "old.txt")); err != nil {
		t.Fatal(err)
	}
	code, output, errOutput = run("--download", "app", "--yes")
	if code != 0 {
		t.Fatalf("download code = %d, stderr = %q", code, errOutput)
	}
	if !strings.Contains(output, "Restore complete") {
		t.Fatalf("download output = %q", output)
	}
	readAppFileEqual(t, filepath.Join(source, "current.txt"), []byte("current"))
	readAppFileEqual(t, filepath.Join(source, "nested", "old.txt"), []byte("old"))
	if _, err := os.Stat(filepath.Join(source, "extra.txt")); !os.IsNotExist(err) {
		t.Fatalf("extra file was not removed: %v", err)
	}
	after := snapshotTree(t, source)
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("restored tree differs from backup\nbefore: %#v\nafter:  %#v", before, after)
	}

	writeAppFile(t, filepath.Join(source, "current.txt"), []byte("changed again"), 0o600)
	writeAppFile(t, filepath.Join(source, "merge-only.txt"), []byte("keep me"), 0o600)
	code, output, errOutput = run("--download", "app", "--merge", "--yes")
	if code != 0 {
		t.Fatalf("merge download code = %d, stderr = %q", code, errOutput)
	}
	if !strings.Contains(output, "overwrite current.txt") || !strings.Contains(output, "merge nested") {
		t.Fatalf("merge item output = %q", output)
	}
	readAppFileEqual(t, filepath.Join(source, "current.txt"), []byte("current"))
	readAppFileEqual(t, filepath.Join(source, "merge-only.txt"), []byte("keep me"))

	code, _, errOutput = run("--upload", "app", "--yes")
	if code == 0 || !strings.Contains(errOutput, "does not overwrite") {
		t.Fatalf("conflict code = %d, stderr = %q", code, errOutput)
	}
}

func TestBareCommandSelectsLanguageAndUsesConfig(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o755)
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.WebDAV.BaseURL = "https://example.com/dav"
	cfg.WebDAV.Username = "user"
	cfg.Archive.Password = "secret"
	cfg.Profiles = []config.Profile{{Name: "app", SourceDir: source, RemoteDir: "/app"}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	input := strings.NewReader("2\n\n5\n")
	var out, errOut bytes.Buffer
	application := New("test", input, &out, &errOut, true)
	application.ConfigPath = configPath
	code := application.Run(nil)
	if code != 0 {
		t.Fatalf("Run() code = %d, stderr = %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Select an operation") || !strings.Contains(out.String(), "5. Exit") {
		t.Fatalf("output did not use selected English language: %q", out.String())
	}
	reloaded, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Language != config.LanguageChinese {
		t.Fatalf("bare language selection changed persisted language to %q", reloaded.Language)
	}
}

func TestMenuDownloadPreservesSessionLanguage(t *testing.T) {
	t.Parallel()
	server := newAppDAV(t)
	defer server.Close()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o755)
	writeAppFile(t, filepath.Join(source, "current.txt"), []byte("archived"), 0o600)

	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.RestoreMode = config.RestoreReplace
	cfg.WebDAV = config.WebDAVConfig{
		BaseURL:    server.URL(),
		Username:   "user",
		Password:   "pass",
		Auth:       config.AuthBasic,
		RemoteRoot: "/backup",
	}
	cfg.Storage.TempDir = filepath.Join(base, "work")
	cfg.Archive.Password = "archive-secret"
	cfg.Profiles = []config.Profile{{Name: "app", SourceDir: source, RemoteDir: "/app"}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	run := func(tty bool, input string, args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		application := New("test", strings.NewReader(input), &out, &errOut, tty)
		application.ConfigPath = configPath
		application.Now = func() time.Time {
			return time.Date(2026, 12, 3, 8, 9, 10, 0, time.UTC)
		}
		code := application.Run(args)
		return code, out.String(), errOut.String()
	}
	if code, _, errOut := run(false, "", "--upload", "app", "--yes"); code != 0 {
		t.Fatalf("upload code = %d, stderr = %q", code, errOut)
	}

	code, output, errOutput := run(true, "2\n\n3\n\n\ny\n5\n")
	if code != 0 {
		t.Fatalf("menu code = %d, stderr = %q, output = %q", code, errOutput, output)
	}
	if got := strings.Count(output, "Select an operation"); got != 2 {
		t.Fatalf("menu returned in a different language after download: %d English menus, output = %q", got, output)
	}
	if strings.Contains(output, "Select restore mode") {
		t.Fatalf("configured restore mode unexpectedly prompted: %q", output)
	}
	reloaded, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Language != config.LanguageChinese {
		t.Fatalf("download persisted session language %q", reloaded.Language)
	}
}

func TestInteractiveDownloadChoosesAndPersistsMergeMode(t *testing.T) {
	t.Parallel()
	server := newAppDAV(t)
	defer server.Close()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, filepath.Join(source, "nested"), 0o755)
	writeAppFile(t, filepath.Join(source, "current.txt"), []byte("archived"), 0o600)
	writeAppFile(t, filepath.Join(source, "nested", "archived.txt"), []byte("nested"), 0o600)

	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.Language = config.LanguageEnglish
	cfg.WebDAV = config.WebDAVConfig{
		BaseURL:    server.URL(),
		Username:   "user",
		Password:   "pass",
		Auth:       config.AuthBasic,
		RemoteRoot: "/backup",
	}
	cfg.Storage.TempDir = filepath.Join(base, "work")
	cfg.Archive.Password = "archive-secret"
	cfg.Profiles = []config.Profile{{Name: "app", SourceDir: source, RemoteDir: "/app"}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	run := func(tty bool, input string, args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		application := New("test", strings.NewReader(input), &out, &errOut, tty)
		application.ConfigPath = configPath
		application.Now = func() time.Time {
			return time.Date(2026, 12, 3, 8, 9, 10, 0, time.UTC)
		}
		code := application.Run(args)
		return code, out.String(), errOut.String()
	}
	if code, _, errOut := run(false, "", "--upload", "app", "--yes"); code != 0 {
		t.Fatalf("upload code = %d, stderr = %q", code, errOut)
	}

	configData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	configData = bytes.ReplaceAll(configData, []byte("restore_mode: ask\n"), nil)
	if err := os.WriteFile(configPath, configData, 0o600); err != nil {
		t.Fatal(err)
	}
	writeAppFile(t, filepath.Join(source, "current.txt"), []byte("changed"), 0o600)
	writeAppFile(t, filepath.Join(source, "keep.txt"), []byte("keep"), 0o600)

	code, output, errOutput := run(true, "2\ny\n\ny\n", "--download", "app")
	if code != 0 {
		t.Fatalf("interactive download code = %d, stderr = %q", code, errOutput)
	}
	if !strings.Contains(output, "Select restore mode") ||
		!strings.Contains(output, "overwrite current.txt") ||
		!strings.Contains(output, "merge nested") ||
		!strings.Contains(output, "conflicting paths will be replaced entirely") {
		t.Fatalf("interactive merge output = %q", output)
	}
	readAppFileEqual(t, filepath.Join(source, "current.txt"), []byte("archived"))
	readAppFileEqual(t, filepath.Join(source, "keep.txt"), []byte("keep"))

	reloaded, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.RestoreMode != config.RestoreMerge || !reloaded.RestoreModeConfigured() {
		t.Fatalf("persisted restore mode = %q, configured = %v", reloaded.RestoreMode, reloaded.RestoreModeConfigured())
	}
}

func TestMissingRestoreModeCanBeSavedAsAsk(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.ReplaceAll(data, []byte("restore_mode: ask\n"), nil)
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RestoreModeConfigured() {
		t.Fatal("test config unexpectedly contains restore_mode")
	}
	cfg.Language = config.LanguageEnglish

	var out, errOut bytes.Buffer
	input := strings.NewReader("1\nn\n")
	application := New("test", input, &out, &errOut, true)
	application.terminal = newTerminal(input, &out, &errOut, true)
	application.ConfigPath = configPath
	mode, err := application.chooseRestoreMode(&cfg, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if mode != backup.RestoreReplace {
		t.Fatalf("mode = %q", mode)
	}
	reloaded, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.RestoreMode != config.RestoreAsk || !reloaded.RestoreModeConfigured() {
		t.Fatalf("persisted mode = %q, configured = %v", reloaded.RestoreMode, reloaded.RestoreModeConfigured())
	}
	if reloaded.Language != config.LanguageChinese {
		t.Fatalf("saving restore mode persisted session language %q", reloaded.Language)
	}
}

func TestDownloadPreflightRejectsMergeSymlinkBeforeRemoteAccess(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	mustAppMkdir(t, outside, 0o755)
	target := filepath.Join(base, "source", "app")
	mustAppMkdir(t, filepath.Dir(target), 0o755)
	if err := os.Symlink(outside, target); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.Language = config.LanguageEnglish
	cfg.WebDAV = config.WebDAVConfig{
		BaseURL:    "http://127.0.0.1:1/dav",
		Username:   "user",
		Password:   "pass",
		Auth:       config.AuthBasic,
		RemoteRoot: "/backup",
	}
	cfg.Storage.TempDir = filepath.Join(base, "work")
	cfg.Archive.Password = "secret"
	cfg.Profiles = []config.Profile{{Name: "app", SourceDir: target, RemoteDir: "/app"}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	application := New("test", strings.NewReader(""), &out, &errOut, false)
	application.ConfigPath = configPath
	code := application.Run([]string{"--download", "app", "--merge", "--yes"})
	if code == 0 {
		t.Fatal("download succeeded with a symlink merge target")
	}
	if !strings.Contains(errOut.String(), "must not be a symbolic link") {
		t.Fatalf("stderr = %q", errOut.String())
	}
}

func TestExplicitHelpUsesConfiguredLanguage(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o755)
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.Language = config.LanguageEnglish
	cfg.WebDAV.BaseURL = "https://example.com/dav"
	cfg.WebDAV.Username = "user"
	cfg.Archive.Password = "secret"
	cfg.Profiles = []config.Profile{{Name: "app", SourceDir: source, RemoteDir: "/app"}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	application := New("v1.2.3", strings.NewReader(""), &out, &errOut, false)
	application.ConfigPath = configPath
	if code := application.Run([]string{"--help"}); code != 0 {
		t.Fatalf("help code = %d", code)
	}
	if !strings.Contains(out.String(), "Usage:") {
		t.Fatalf("help output = %q", out.String())
	}
	if !strings.Contains(out.String(), "--merge") {
		t.Fatalf("help output does not document --merge: %q", out.String())
	}
}

func TestParseOptions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		args    []string
		command string
		profile string
		yes     bool
		merge   bool
		wantErr bool
	}{
		{args: nil, command: commandMenu},
		{args: []string{"--upload", "app", "--yes"}, command: commandUpload, profile: "app", yes: true},
		{args: []string{"--download=app"}, command: commandDownload, profile: "app"},
		{args: []string{"--download", "app", "--merge"}, command: commandDownload, profile: "app", merge: true},
		{args: []string{"--list", "one", "two"}, wantErr: true},
		{args: []string{"--upload", "--list"}, wantErr: true},
		{args: []string{"--upload", "app", "--merge"}, wantErr: true},
		{args: []string{"--list", "app", "--merge"}, wantErr: true},
		{args: []string{"--yes"}, wantErr: true},
		{args: []string{"--unknown"}, wantErr: true},
	}
	for _, test := range tests {
		got, err := parseOptions(test.args)
		if test.wantErr {
			if err == nil {
				t.Fatalf("parseOptions(%v) succeeded", test.args)
			}
			continue
		}
		if err != nil {
			t.Fatalf("parseOptions(%v) error = %v", test.args, err)
		}
		if got.command != test.command || got.profile != test.profile || got.yes != test.yes || got.merge != test.merge {
			t.Fatalf("parseOptions(%v) = %+v", test.args, got)
		}
	}
}

func TestChooseUsesDefaultForLatestArchive(t *testing.T) {
	t.Parallel()
	var out, errOut bytes.Buffer
	ui := newTerminal(strings.NewReader("\n"), &out, &errOut, true)
	choice, err := ui.choose(config.LanguageEnglish, "Select", "Select", 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	if choice != 1 {
		t.Fatalf("default choice = %d, want latest archive at index 1", choice)
	}
}

func TestSanitizeErrorRedactsCredentialAssignments(t *testing.T) {
	t.Parallel()
	got := sanitizeError(errors.New("request failed password=top-secret"))
	if strings.Contains(got, "top-secret") || !strings.Contains(got, "[redacted]") {
		t.Fatalf("sanitizeError() = %q", got)
	}
}

func TestEnsurePrivateDirectoryDoesNotChmodExistingDirectory(t *testing.T) {
	t.Parallel()
	directory := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDirectory(directory); err != nil {
		t.Fatalf("ensurePrivateDirectory() error = %v", err)
	}
	info, err := os.Stat(directory)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("existing directory mode = %o, want 0755", got)
	}
}

func TestEnsurePrivateDirectoryCreatesPrivateDirectory(t *testing.T) {
	t.Parallel()
	directory := filepath.Join(t.TempDir(), "missing", "work")
	if err := ensurePrivateDirectory(directory); err != nil {
		t.Fatalf("ensurePrivateDirectory() error = %v", err)
	}
	info, err := os.Stat(directory)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("created directory mode = %o, want 0700", got)
	}
}

func TestEnsurePrivateDirectoryRejectsSymlink(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDirectory(link); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("ensurePrivateDirectory() = %v, want symbolic link error", err)
	}
}

func TestSecretUsesHiddenTerminalRead(t *testing.T) {
	t.Parallel()
	input, err := os.CreateTemp(t.TempDir(), "terminal-*")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()

	var out bytes.Buffer
	ui := newTerminal(input, &out, io.Discard, true)
	ui.isTerminal = func(int) bool { return true }
	called := false
	ui.readPassword = func(fd int) ([]byte, error) {
		called = true
		if fd != int(input.Fd()) {
			t.Fatalf("password fd = %d, want %d", fd, input.Fd())
		}
		return []byte("typed-secret"), nil
	}

	got, err := ui.secret(config.LanguageEnglish, "Secret", "Secret", "")
	if err != nil {
		t.Fatalf("secret() error = %v", err)
	}
	if !called {
		t.Fatal("secret() used the regular prompt")
	}
	if got != "typed-secret" {
		t.Fatalf("secret() = %q", got)
	}
	if !strings.HasSuffix(out.String(), "\n") {
		t.Fatalf("secret prompt did not finish its line: %q", out.String())
	}
}

func TestNonInteractiveProfileSelectionRequiresArgument(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o755)
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.WebDAV.BaseURL = "https://example.com/dav"
	cfg.WebDAV.Username = "user"
	cfg.Archive.Password = "secret"
	cfg.Profiles = []config.Profile{{Name: "app", SourceDir: source, RemoteDir: "/app"}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	application := New("test", strings.NewReader(""), &out, &errOut, false)
	application.ConfigPath = configPath
	if code := application.Run([]string{"--list"}); code == 0 {
		t.Fatal("non-interactive --list without profile succeeded")
	}
	if !strings.Contains(errOut.String(), "必须指定备份项") {
		t.Fatalf("stderr = %q", errOut.String())
	}
}

func TestConfigWizardCreatesNormalizedProtectedConfig(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	input := strings.Join([]string{
		"",
		"http://example.com/dav/",
		"user",
		"webdav-pass",
		"",
		"",
		"",
		"",
		filepath.Join(base, "work"),
		"archive-pass",
		"",
		"1",
		"app",
		filepath.Join(base, "source"),
		"",
		"",
		"4",
		"",
	}, "\n")
	var out, errOut bytes.Buffer
	application := New("test", strings.NewReader(input), &out, &errOut, true)
	application.ConfigPath = configPath
	if code := application.Run([]string{"--config"}); code != 0 {
		t.Fatalf("config code = %d, stderr = %q, output = %q", code, errOut.String(), out.String())
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WebDAV.BaseURL != "http://example.com/dav" {
		t.Fatalf("BaseURL = %q", cfg.WebDAV.BaseURL)
	}
	if cfg.WebDAV.Username != "user" || cfg.WebDAV.Auth != config.AuthBasic {
		t.Fatalf("WebDAV = %+v", cfg.WebDAV)
	}
	if cfg.Archive.Password != "archive-pass" {
		t.Fatalf("archive password was not persisted")
	}
	if cfg.RestoreMode != config.RestoreAsk {
		t.Fatalf("restore mode = %q, want ask", cfg.RestoreMode)
	}
	if len(cfg.Profiles) != 1 || cfg.Profiles[0].Name != "app" || cfg.Profiles[0].RemoteDir != "/app" {
		t.Fatalf("profiles = %+v", cfg.Profiles)
	}
	dirInfo, err := os.Stat(filepath.Dir(configPath))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("config directory mode = %o", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("config file mode = %o", fileInfo.Mode().Perm())
	}
}

type appDAV struct {
	server *httptest.Server
	mu     sync.Mutex
	files  map[string][]byte
	dirs   map[string]struct{}
}

func newAppDAV(t *testing.T) *appDAV {
	t.Helper()
	dav := &appDAV{
		files: make(map[string][]byte),
		dirs:  map[string]struct{}{"/dav/": {}, "/dav/backup/": {}},
	}
	dav.server = httptest.NewServer(http.HandlerFunc(dav.serveHTTP))
	return dav
}

func (d *appDAV) Close() { d.server.Close() }
func (d *appDAV) URL() string {
	return d.server.URL + "/dav"
}

func (d *appDAV) serveHTTP(w http.ResponseWriter, r *http.Request) {
	user, password, ok := r.BasicAuth()
	if !ok || user != "user" || password != "pass" {
		w.Header().Set("WWW-Authenticate", `Basic realm="dav"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case "MKCOL":
		d.mu.Lock()
		d.dirs[r.URL.Path] = struct{}{}
		d.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	case http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		d.mu.Lock()
		d.files[r.URL.Path] = data
		d.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	case http.MethodGet:
		d.mu.Lock()
		data, found := d.files[r.URL.Path]
		d.mu.Unlock()
		if !found {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
		_, _ = w.Write(data)
	case "PROPFIND":
		d.propfind(w, r)
	case "MOVE":
		d.move(w, r)
	case http.MethodDelete:
		d.mu.Lock()
		delete(d.files, r.URL.Path)
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unsupported", http.StatusMethodNotAllowed)
	}
}

func (d *appDAV) propfind(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, directory := d.dirs[r.URL.Path]
	data, file := d.files[r.URL.Path]
	if !directory && !file {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:">`)
	appDAVResponse(w, r.URL.Path, directory, int64(len(data)))
	if directory {
		for _, child := range d.children(r.URL.Path) {
			appDAVResponse(w, child.name, child.isDir, child.size)
		}
	}
	_, _ = io.WriteString(w, `</d:multistatus>`)
}

type appDAVChild struct {
	name  string
	isDir bool
	size  int64
}

func (d *appDAV) children(parent string) []appDAVChild {
	if !strings.HasSuffix(parent, "/") {
		parent += "/"
	}
	names := make(map[string]struct{})
	for name := range d.files {
		if rest, ok := strings.CutPrefix(name, parent); ok && rest != "" && !strings.Contains(rest, "/") {
			names[name] = struct{}{}
		}
	}
	for name := range d.dirs {
		if rest, ok := strings.CutPrefix(name, parent); ok && rest != "" {
			rest = strings.TrimSuffix(rest, "/")
			if !strings.Contains(rest, "/") {
				names[parent+rest+"/"] = struct{}{}
			}
		}
	}
	children := make([]appDAVChild, 0, len(names))
	for name := range names {
		_, isDir := d.dirs[name]
		children = append(children, appDAVChild{name: name, isDir: isDir, size: int64(len(d.files[name]))})
	}
	sort.Slice(children, func(i, j int) bool { return children[i].name < children[j].name })
	return children
}

func appDAVResponse(w io.Writer, name string, isDir bool, size int64) {
	escaped := (&url.URL{Path: name}).EscapedPath()
	_, _ = fmt.Fprintf(w, `<d:response><d:href>%s</d:href><d:propstat><d:prop>`, escaped)
	if isDir {
		_, _ = io.WriteString(w, `<d:resourcetype><d:collection/></d:resourcetype>`)
	} else {
		_, _ = fmt.Fprintf(w, `<d:resourcetype/><d:getcontentlength>%d</d:getcontentlength>`, size)
	}
	_, _ = io.WriteString(w, `<d:getlastmodified>Thu, 03 Dec 2026 10:00:00 GMT</d:getlastmodified></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
}

func (d *appDAV) move(w http.ResponseWriter, r *http.Request) {
	destination, err := url.Parse(r.Header.Get("Destination"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	data, found := d.files[r.URL.Path]
	if !found {
		http.NotFound(w, r)
		return
	}
	if _, exists := d.files[destination.Path]; exists && r.Header.Get("Overwrite") != "T" {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	d.files[destination.Path] = data
	delete(d.files, r.URL.Path)
	w.WriteHeader(http.StatusCreated)
}

func mustAppMkdir(t *testing.T, name string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(name, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, mode); err != nil {
		t.Fatal(err)
	}
}

func writeAppFile(t *testing.T, name string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(name, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, mode); err != nil {
		t.Fatal(err)
	}
}

func readAppFileEqual(t *testing.T, name string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s = %q, want %q", name, got, want)
	}
}

type treeEntry struct {
	Path       string
	Type       os.FileMode
	Mode       os.FileMode
	ModTime    time.Time
	Size       int64
	ContentSHA string
	LinkTarget string
}

func snapshotTree(t *testing.T, root string) []treeEntry {
	t.Helper()
	entries := make([]treeEntry, 0)
	err := filepath.WalkDir(root, func(name string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := os.Lstat(name)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		item := treeEntry{
			Path:    filepath.ToSlash(relative),
			Type:    info.Mode().Type(),
			Mode:    info.Mode().Perm(),
			ModTime: info.ModTime().UTC(),
		}
		switch {
		case info.Mode().IsRegular():
			item.Size = info.Size()
			data, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			item.ContentSHA = fmt.Sprintf("%x", sum)
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(name)
			if err != nil {
				return err
			}
			item.LinkTarget = target
		}
		entries = append(entries, item)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries
}
