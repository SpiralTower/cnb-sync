package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveLoadRoundTripAndPermissions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "private", "cnb-sync-conf.conf")
	cfg := Defaults()
	cfg.Language = LanguageEnglish
	cfg.RestoreMode = RestoreMerge
	cfg.WebDAV = WebDAVConfig{
		BaseURL:    "https://example.com/dav/",
		Username:   "alice",
		Password:   "webdav-secret",
		Auth:       AuthDigest,
		RemoteRoot: "/root/",
		CAFile:     "",
	}
	cfg.Archive.Password = "global-secret"
	cfg.Profiles = []Profile{{
		Name:      "app_1",
		SourceDir: "/srv/app/../app/",
		RemoteDir: "app/",
		Password:  "profile-secret",
	}}

	if err := Save(configPath, cfg); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	loaded, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if loaded.WebDAV.BaseURL != "https://example.com/dav" {
		t.Fatalf("BaseURL = %q", loaded.WebDAV.BaseURL)
	}
	if loaded.RestoreMode != RestoreMerge || !loaded.RestoreModeConfigured() {
		t.Fatalf("RestoreMode = %q, configured = %v", loaded.RestoreMode, loaded.RestoreModeConfigured())
	}
	if loaded.WebDAV.RemoteRoot != "/root" {
		t.Fatalf("RemoteRoot = %q", loaded.WebDAV.RemoteRoot)
	}
	if loaded.Profiles[0].SourceDir != "/srv/app" {
		t.Fatalf("SourceDir = %q", loaded.Profiles[0].SourceDir)
	}
	if got := loaded.Profiles[0].EncryptionPassword(loaded); got != "profile-secret" {
		t.Fatalf("profile password = %q", got)
	}
	loaded.Profiles[0].Password = ""
	if got := loaded.Profiles[0].EncryptionPassword(loaded); got != "global-secret" {
		t.Fatalf("inherited password = %q", got)
	}

	assertMode(t, filepath.Dir(configPath), 0o700)
	assertMode(t, configPath, 0o600)
}

func TestLoadRejectsUnknownAndMistypedFields(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"unknown": "language: zh-CN\nwebdav:\n  base_url: https://example.com\n  unexpected: true\n",
		"type":    "language: zh-CN\nwebdav:\n  insecure_skip_verify: not-a-bool\n",
		"multi":   "language: zh-CN\n---\nlanguage: en-US\n",
	}
	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := writeConfig(t, content)
			if _, err := Load(path); err == nil {
				t.Fatal("Load() succeeded, want error")
			}
		})
	}
}

func TestRestoreModePresenceDistinguishesMissingFromAsk(t *testing.T) {
	t.Parallel()
	missing := writeConfig(t, "language: zh-CN\n")
	cfg, err := Load(missing)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RestoreMode != RestoreAsk || cfg.RestoreModeConfigured() {
		t.Fatalf("missing mode = %q, configured = %v", cfg.RestoreMode, cfg.RestoreModeConfigured())
	}

	explicit := writeConfig(t, "language: zh-CN\nrestore_mode: ask\n")
	cfg, err = Load(explicit)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RestoreMode != RestoreAsk || !cfg.RestoreModeConfigured() {
		t.Fatalf("explicit mode = %q, configured = %v", cfg.RestoreMode, cfg.RestoreModeConfigured())
	}
}

func TestValidateRejectsInvalidConfiguration(t *testing.T) {
	t.Parallel()
	tests := map[string]func(*Config){
		"language":     func(cfg *Config) { cfg.Language = "fr-FR" },
		"restore mode": func(cfg *Config) { cfg.RestoreMode = "automatic" },
		"base URL":     func(cfg *Config) { cfg.WebDAV.BaseURL = "relative" },
		"URL credentials": func(cfg *Config) {
			cfg.WebDAV.BaseURL = "https://user:pass@example.com/dav"
		},
		"auth": func(cfg *Config) { cfg.WebDAV.Auth = "negotiate" },
		"remote traversal": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "app", SourceDir: "/srv/app", RemoteDir: "/../escape"}}
		},
		"duplicate name": func(cfg *Config) {
			cfg.Profiles = []Profile{
				{Name: "app", SourceDir: "/srv/a", RemoteDir: "/a"},
				{Name: "app", SourceDir: "/srv/b", RemoteDir: "/b"},
			}
		},
		"unsafe name": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "../app", SourceDir: "/srv/app", RemoteDir: "/app"}}
		},
		"relative source": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "app", SourceDir: "srv/app", RemoteDir: "/app"}}
		},
		"root source": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "app", SourceDir: "/", RemoteDir: "/app"}}
		},
		"root temp": func(cfg *Config) {
			cfg.Storage.TempDir = "/"
		},
		"empty remote dir": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "app", SourceDir: "/srv/app"}}
		},
		"missing CA": func(cfg *Config) {
			cfg.WebDAV.CAFile = "/does/not/exist.pem"
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := Defaults()
			mutate(&cfg)
			cfg.Normalize()
			if err := cfg.Validate(); err == nil {
				t.Fatal("Validate() succeeded, want error")
			}
		})
	}
}

func TestValidateForExecutionDoesNotUseAnotherProfilePassword(t *testing.T) {
	t.Parallel()
	cfg := Defaults()
	cfg.WebDAV.BaseURL = "https://example.com/dav"
	cfg.WebDAV.Username = "alice"
	cfg.Profiles = []Profile{
		{Name: "one", SourceDir: "/srv/one", RemoteDir: "/one", Password: "one-secret"},
		{Name: "two", SourceDir: "/srv/two", RemoteDir: "/two"},
	}
	if err := cfg.ValidateForExecution(cfg.Profiles[1]); err == nil {
		t.Fatal("ValidateForExecution() used another profile's password")
	}
}

func TestLoadFixesUnsafePermissions(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, "language: zh-CN\n")
	if err := os.Chmod(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	assertMode(t, filepath.Dir(path), 0o700)
	assertMode(t, path, 0o600)
}

func TestValidateUploadRequiresReadableDirectory(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "app")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Defaults()
	cfg.WebDAV.BaseURL = "https://example.com/dav"
	cfg.WebDAV.Username = "alice"
	cfg.Archive.Password = "secret"
	profile := Profile{Name: "app", SourceDir: source, RemoteDir: "/app"}
	if err := ValidateUpload(cfg, profile); err != nil {
		t.Fatalf("ValidateUpload() error = %v", err)
	}
	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	if err := ValidateUpload(cfg, profile); err == nil || !strings.Contains(err.Error(), "not accessible") {
		t.Fatalf("ValidateUpload() = %v, want missing source error", err)
	}
}

func TestValidateUploadRejectsSymlinkedSourceRoot(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(base, "app")
	if err := os.Symlink(target, source); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"plain":          source,
		"trailing slash": source + string(os.PathSeparator),
	} {
		t.Run(name, func(t *testing.T) {
			cfg := uploadConfig(t, base)
			profile := Profile{Name: "app", SourceDir: path, RemoteDir: "/app"}
			err := ValidateUpload(cfg, profile)
			if err == nil || !strings.Contains(err.Error(), "symbolic link") {
				t.Fatalf("ValidateUpload() = %v, want symbolic link error", err)
			}
		})
	}
}

func TestValidateUploadRejectsTempDirectoryWithinSource(t *testing.T) {
	t.Parallel()
	tests := map[string]func(t *testing.T, source string) string{
		"same directory": func(_ *testing.T, source string) string {
			return source
		},
		"nested directory": func(_ *testing.T, source string) string {
			return filepath.Join(source, "work")
		},
		"nested below symlink": func(t *testing.T, source string) string {
			t.Helper()
			alias := filepath.Join(t.TempDir(), "source-alias")
			if err := os.Symlink(source, alias); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(alias, "work")
		},
	}
	for name, tempDir := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			source := filepath.Join(base, "source", "app")
			if err := os.MkdirAll(source, 0o700); err != nil {
				t.Fatal(err)
			}
			cfg := uploadConfig(t, base)
			cfg.Storage.TempDir = tempDir(t, source)
			profile := Profile{Name: "app", SourceDir: source, RemoteDir: "/app"}

			err := ValidateUpload(cfg, profile)
			if err == nil || !strings.Contains(err.Error(), "inside source_dir") {
				t.Fatalf("ValidateUpload() = %v, want temp directory overlap error", err)
			}
		})
	}
}

func uploadConfig(t *testing.T, base string) Config {
	t.Helper()
	cfg := Defaults()
	cfg.WebDAV.BaseURL = "https://example.com/dav"
	cfg.WebDAV.Username = "alice"
	cfg.Storage.TempDir = filepath.Join(base, "work")
	cfg.Archive.Password = "secret"
	return cfg
}

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config", "cnb-sync-conf.conf")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %o, want %o", path, got, want)
	}
}
