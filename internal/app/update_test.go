package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SpiralTower/cnb-sync/internal/config"
	"github.com/SpiralTower/cnb-sync/internal/update"
)

type latestResult struct {
	version update.Version
	err     error
}

type fakeUpdateService struct {
	latestResults []latestResult
	latestCalls   int
	installErr    error
	installs      []update.Version
}

func (f *fakeUpdateService) Latest(context.Context) (update.Version, error) {
	index := f.latestCalls
	f.latestCalls++
	if len(f.latestResults) == 0 {
		return update.Version{}, errors.New("no fake latest result")
	}
	if index >= len(f.latestResults) {
		index = len(f.latestResults) - 1
	}
	result := f.latestResults[index]
	return result.version, result.err
}

func (f *fakeUpdateService) Install(_ context.Context, version update.Version) error {
	if f.installErr != nil {
		return f.installErr
	}
	f.installs = append(f.installs, version)
	return nil
}

func TestUpdateCommandInstallsWithoutConfiguration(t *testing.T) {
	t.Parallel()
	configPath := filepath.Join(t.TempDir(), "missing", "cnb-sync-conf.conf")
	latest := mustUpdateVersion(t, "v1.3.0")
	updater := &fakeUpdateService{latestResults: []latestResult{{version: latest}}}
	var out, errOut bytes.Buffer
	application := New("v1.2.3", strings.NewReader(""), &out, &errOut, false)
	application.ConfigPath = configPath
	application.Updater = updater

	if code := application.Run([]string{"--update"}); code != 0 {
		t.Fatalf("Run() code = %d, stderr = %q", code, errOut.String())
	}
	if len(updater.installs) != 1 || updater.installs[0] != latest {
		t.Fatalf("installed versions = %v", updater.installs)
	}
	if !strings.Contains(out.String(), "发现新版本 v1.3.0") ||
		!strings.Contains(out.String(), "更新完成：v1.3.0") ||
		!strings.Contains(out.String(), "请重新启动") {
		t.Fatalf("update output = %q", out.String())
	}
	if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("--update touched the config path: %v", err)
	}
}

func TestUpdateCommandAlreadyLatest(t *testing.T) {
	t.Parallel()
	for _, latestVersion := range []string{"v1.2.3", "v1.2.2"} {
		t.Run(latestVersion, func(t *testing.T) {
			t.Parallel()
			latest := mustUpdateVersion(t, latestVersion)
			updater := &fakeUpdateService{latestResults: []latestResult{{version: latest}}}
			var out, errOut bytes.Buffer
			application := New("v1.2.3", strings.NewReader(""), &out, &errOut, false)
			application.ConfigPath = filepath.Join(t.TempDir(), "config")
			application.Updater = updater

			if code := application.Run([]string{"--update"}); code != 0 {
				t.Fatalf("Run() code = %d, stderr = %q", code, errOut.String())
			}
			if len(updater.installs) != 0 {
				t.Fatalf("installed versions = %v", updater.installs)
			}
			if !strings.Contains(out.String(), "当前已是最新版本：v1.2.3") {
				t.Fatalf("update output = %q", out.String())
			}
		})
	}
}

func TestUpdateCommandFailuresAreNonzero(t *testing.T) {
	t.Parallel()
	latest := mustUpdateVersion(t, "v1.3.0")
	tests := map[string]struct {
		version    string
		result     latestResult
		installErr error
		want       string
	}{
		"check": {
			version: "v1.2.3",
			result:  latestResult{err: errors.New("network unavailable")},
			want:    "network unavailable",
		},
		"permission": {
			version:    "v1.2.3",
			result:     latestResult{version: latest},
			installErr: fmt.Errorf("replace executable: %w", fs.ErrPermission),
			want:       "cnb-sync --update",
		},
		"development": {
			version: "dev",
			result:  latestResult{version: latest},
			want:    "开发构建不支持自动更新",
		},
		"invalid current version": {
			version: "test",
			result:  latestResult{version: latest},
			want:    "无法解析当前版本",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			updater := &fakeUpdateService{
				latestResults: []latestResult{test.result},
				installErr:    test.installErr,
			}
			var out, errOut bytes.Buffer
			application := New(test.version, strings.NewReader(""), &out, &errOut, false)
			application.ConfigPath = filepath.Join(t.TempDir(), "config")
			application.Updater = updater

			if code := application.Run([]string{"--update"}); code == 0 {
				t.Fatalf("Run() succeeded; output = %q", out.String())
			}
			if !strings.Contains(errOut.String(), test.want) {
				t.Fatalf("stderr = %q, want %q", errOut.String(), test.want)
			}
		})
	}
}

func TestInteractiveStartupShowsVersionAndDefaultsToNoUpdate(t *testing.T) {
	t.Parallel()
	configPath := writeUpdateTestConfig(t, config.LanguageEnglish)
	latest := mustUpdateVersion(t, "v1.3.0")
	updater := &fakeUpdateService{latestResults: []latestResult{{version: latest}}}
	var out, errOut bytes.Buffer
	application := New("v1.2.3", strings.NewReader("\n\n0\n"), &out, &errOut, true)
	application.ConfigPath = configPath
	application.Updater = updater

	if code := application.Run(nil); code != 0 {
		t.Fatalf("Run() code = %d, stderr = %q", code, errOut.String())
	}
	if len(updater.installs) != 0 {
		t.Fatalf("default answer installed %v", updater.installs)
	}
	output := out.String()
	versionIndex := strings.Index(output, "cnb-sync v1.2.3")
	availableIndex := strings.Index(output, "New version v1.3.0 is available")
	configIndex := strings.Index(output, "Follow the current configuration?")
	menuIndex := strings.Index(output, "Select an operation")
	if versionIndex < 0 || availableIndex < versionIndex || configIndex < availableIndex || menuIndex < configIndex {
		t.Fatalf("startup output order is wrong: %q", output)
	}
	if !strings.Contains(output, "[y/N]") || !strings.Contains(output, "Update skipped") {
		t.Fatalf("startup update prompt/default = %q", output)
	}
}

func TestInteractiveStartupUpdateSuccessAndFailure(t *testing.T) {
	t.Parallel()
	latest := mustUpdateVersion(t, "v1.3.0")
	tests := map[string]struct {
		installErr error
		input      string
		wantMenu   bool
		wantError  string
	}{
		"success exits": {
			input:    "y\n",
			wantMenu: false,
		},
		"install failure continues": {
			installErr: fmt.Errorf("replace executable: %w", fs.ErrPermission),
			input:      "y\n\n0\n",
			wantMenu:   true,
			wantError:  "cnb-sync --update",
		},
		"check failure continues": {
			input:     "\n0\n",
			wantMenu:  true,
			wantError: "Update check failed",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := latestResult{version: latest}
			if strings.Contains(name, "check failure") {
				result = latestResult{err: errors.New("network unavailable")}
			}
			updater := &fakeUpdateService{
				latestResults: []latestResult{result},
				installErr:    test.installErr,
			}
			var out, errOut bytes.Buffer
			application := New("v1.2.3", strings.NewReader(test.input), &out, &errOut, true)
			application.ConfigPath = writeUpdateTestConfig(t, config.LanguageEnglish)
			application.Updater = updater

			if code := application.Run(nil); code != 0 {
				t.Fatalf("Run() code = %d, stderr = %q", code, errOut.String())
			}
			hasMenu := strings.Contains(out.String(), "Select an operation")
			if hasMenu != test.wantMenu {
				t.Fatalf("menu present = %v, want %v; output = %q", hasMenu, test.wantMenu, out.String())
			}
			if test.wantError != "" && !strings.Contains(errOut.String(), test.wantError) {
				t.Fatalf("stderr = %q, want %q", errOut.String(), test.wantError)
			}
		})
	}
}

func TestStartupCheckRunsBeforeFirstConfigurationPrompt(t *testing.T) {
	t.Parallel()
	latest := mustUpdateVersion(t, "v1.2.3")
	updater := &fakeUpdateService{latestResults: []latestResult{{version: latest}}}
	var out, errOut bytes.Buffer
	application := New("v1.2.3", strings.NewReader(""), &out, &errOut, true)
	application.ConfigPath = filepath.Join(t.TempDir(), "missing", "config")
	application.Updater = updater

	if code := application.Run(nil); code == 0 {
		t.Fatal("Run() succeeded after first-run input ended")
	}
	output := out.String()
	versionIndex := strings.Index(output, "cnb-sync v1.2.3")
	latestIndex := strings.Index(output, "已是最新版本")
	languageIndex := strings.Index(output, "请选择语言")
	if versionIndex < 0 || latestIndex < versionIndex || languageIndex < latestIndex {
		t.Fatalf("first-run update order is wrong: %q", output)
	}
}

func TestStartupUpdateIsSkippedForNonTTYDevelopmentAndExplicitCommands(t *testing.T) {
	t.Parallel()
	latest := mustUpdateVersion(t, "v1.3.0")
	tests := map[string]struct {
		version string
		tty     bool
		args    []string
		input   string
	}{
		"non TTY": {
			version: "v1.2.3",
			input:   "\n0\n",
		},
		"development": {
			version: "dev",
			tty:     true,
			input:   "\n0\n",
		},
		"explicit version command": {
			version: "v1.2.3",
			tty:     true,
			args:    []string{"--version"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			updater := &fakeUpdateService{latestResults: []latestResult{{version: latest}}}
			var out, errOut bytes.Buffer
			application := New(test.version, strings.NewReader(test.input), &out, &errOut, test.tty)
			application.ConfigPath = writeUpdateTestConfig(t, config.LanguageEnglish)
			application.Updater = updater

			if code := application.Run(test.args); code != 0 {
				t.Fatalf("Run() code = %d, stderr = %q", code, errOut.String())
			}
			if updater.latestCalls != 0 {
				t.Fatalf("startup checked for updates %d times", updater.latestCalls)
			}
		})
	}
}

func TestMenuCheckUpdates(t *testing.T) {
	current := mustUpdateVersion(t, "v1.2.3")
	newer := mustUpdateVersion(t, "v1.3.0")
	tests := map[string]struct {
		results         []latestResult
		installErr      error
		input           string
		wantMenuCount   int
		wantInstall     bool
		wantOutput      string
		wantErrorOutput string
	}{
		"already latest": {
			results:       []latestResult{{version: current}, {version: current}},
			input:         "\n8\n0\n",
			wantMenuCount: 2,
			wantOutput:    "Already up to date",
		},
		"new version defaults to no": {
			results:       []latestResult{{version: current}, {version: newer}},
			input:         "\n8\n\n0\n",
			wantMenuCount: 2,
			wantOutput:    "Update skipped",
		},
		"new version installs and exits": {
			results:       []latestResult{{version: current}, {version: newer}},
			input:         "\n8\ny\n",
			wantMenuCount: 1,
			wantInstall:   true,
			wantOutput:    "Update complete: v1.3.0",
		},
		"install failure returns to menu": {
			results:         []latestResult{{version: current}, {version: newer}},
			installErr:      fmt.Errorf("replace executable: %w", fs.ErrPermission),
			input:           "\n8\ny\n0\n",
			wantMenuCount:   2,
			wantOutput:      "Update failed",
			wantErrorOutput: "cnb-sync --update",
		},
		"check failure returns to menu": {
			results:         []latestResult{{version: current}, {err: errors.New("network unavailable")}},
			input:           "\n8\n0\n",
			wantMenuCount:   2,
			wantOutput:      "Update check failed",
			wantErrorOutput: "network unavailable",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			updater := &fakeUpdateService{
				latestResults: test.results,
				installErr:    test.installErr,
			}
			var out, errOut bytes.Buffer
			application := New("v1.2.3", strings.NewReader(test.input), &out, &errOut, true)
			application.ConfigPath = writeUpdateTestConfig(t, config.LanguageEnglish)
			application.Updater = updater

			if code := application.Run(nil); code != 0 {
				t.Fatalf("Run() code = %d, stderr = %q", code, errOut.String())
			}
			if got := strings.Count(out.String(), "Select an operation"); got != test.wantMenuCount {
				t.Fatalf("menu prompts = %d, want %d; output = %q", got, test.wantMenuCount, out.String())
			}
			if test.wantInstall && len(updater.installs) != 1 {
				t.Fatalf("installs = %v, want one", updater.installs)
			}
			if !test.wantInstall && len(updater.installs) != 0 {
				t.Fatalf("unexpected installs = %v", updater.installs)
			}
			combined := out.String() + errOut.String()
			if !strings.Contains(combined, test.wantOutput) {
				t.Fatalf("output = %q, want %q", combined, test.wantOutput)
			}
			if test.wantErrorOutput != "" && !strings.Contains(errOut.String(), test.wantErrorOutput) {
				t.Fatalf("stderr = %q, want %q", errOut.String(), test.wantErrorOutput)
			}
		})
	}
}

func TestUpdateHelpDocumentsSourceDefaultsAndRestart(t *testing.T) {
	t.Parallel()
	var out, errOut bytes.Buffer
	application := New("v1.2.3", strings.NewReader(""), &out, &errOut, false)
	application.ConfigPath = writeUpdateTestConfig(t, config.LanguageEnglish)
	if code := application.Run([]string{"--help"}); code != 0 {
		t.Fatalf("help code = %d, stderr = %q", code, errOut.String())
	}
	for _, want := range []string{"--update", "GitHub Releases", "[N]", "sudo", "Restart"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("help output does not contain %q: %q", want, out.String())
		}
	}
}

func writeUpdateTestConfig(t *testing.T, language string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.Language = language
	if err := config.Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustUpdateVersion(t *testing.T, value string) update.Version {
	t.Helper()
	version, err := update.ParseVersion(value)
	if err != nil {
		t.Fatal(err)
	}
	return version
}
