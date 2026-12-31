package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSourceDirsAcceptsScalarOrSequenceAndSavesAsSequence(t *testing.T) {
	t.Parallel()
	for name, value := range map[string]string{
		"scalar":   "/srv/app",
		"sequence": "\n      - /srv/app\n      - /etc/app",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := writeConfig(t, "profiles:\n  - name: app\n    source_dirs: "+value+"\n    remote_dir: /app\n")
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"/srv/app"}
			if name == "sequence" {
				want = []string{"/srv/app", "/etc/app"}
			}
			if !reflect.DeepEqual(cfg.Profiles[0].SourceDirs, want) {
				t.Fatalf("SourceDirs = %#v, want %#v", cfg.Profiles[0].SourceDirs, want)
			}
			if err := Save(path, cfg); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			yamlText := string(data)
			if !strings.Contains(yamlText, "source_dirs:\n      - /srv/app") {
				t.Fatalf("saved config does not use a source_dirs sequence:\n%s", yamlText)
			}
		})
	}
}

func TestSaveLoadRoundTripAndPermissions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "private", "cnb-sync-conf.conf")
	cfg := Defaults()
	cfg.Language = LanguageEnglish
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
		Name:        "app_1",
		SourceDirs:  []string{"/srv/app/../app/", "/etc/app/"},
		RestoreMode: RestoreMerge,
		RemoteDir:   "app/",
		Password:    "profile-secret",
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
	if loaded.WebDAV.RemoteRoot != "/root" {
		t.Fatalf("RemoteRoot = %q", loaded.WebDAV.RemoteRoot)
	}
	if got, want := loaded.Profiles[0].SourceDirs, []string{"/srv/app", "/etc/app"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("SourceDirs = %#v, want %#v", got, want)
	}
	if loaded.Profiles[0].RestoreMode != RestoreMerge {
		t.Fatalf("profile RestoreMode = %q", loaded.Profiles[0].RestoreMode)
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

func TestUploadDefaultsAndMultipartProfileRoundTrip(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, strings.TrimSpace(`
profiles:
  - name: app
    source_dirs: /srv/app
    remote_dir: /app
    multipart_upload: true
`)+"\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Upload.PartSizeMiB != 256 || cfg.Upload.Concurrency != 4 || cfg.Upload.Retries != 3 {
		t.Fatalf("default upload config = %+v", cfg.Upload)
	}
	if !cfg.Profiles[0].MultipartUpload {
		t.Fatal("multipart_upload was not loaded")
	}
	cfg.Upload.Concurrency = 8
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Upload.Concurrency != 8 || !reloaded.Profiles[0].MultipartUpload {
		t.Fatalf("reloaded config = upload %+v, profile %+v", reloaded.Upload, reloaded.Profiles[0])
	}
}

func TestProfileRestoreModeDefaultsToAskAndLegacyFieldsAreRejected(t *testing.T) {
	t.Parallel()
	missing := writeConfig(t, "profiles:\n  - name: app\n    source_dirs: /srv/app\n    remote_dir: /app\n")
	cfg, err := Load(missing)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Profiles[0].RestoreMode != RestoreAsk {
		t.Fatalf("missing mode = %q", cfg.Profiles[0].RestoreMode)
	}
	for name, content := range map[string]string{
		"top-level restore mode": "language: zh-CN\nrestore_mode: ask\n",
		"legacy source dir":      "profiles:\n  - name: app\n    source_dir: /srv/app\n    remote_dir: /app\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := Load(writeConfig(t, content)); err == nil {
				t.Fatal("Load() accepted legacy configuration")
			}
		})
	}
}

func TestLanguagePresenceTracksMissingField(t *testing.T) {
	t.Parallel()
	missing, err := Load(writeConfig(t, "webdav:\n  username: user\n"))
	if err != nil {
		t.Fatal(err)
	}
	if missing.Language != LanguageChinese || missing.LanguageConfigured() {
		t.Fatalf("missing language = %q, configured = %v", missing.Language, missing.LanguageConfigured())
	}
	explicit, err := Load(writeConfig(t, "language: en-US\n"))
	if err != nil {
		t.Fatal(err)
	}
	if explicit.Language != LanguageEnglish || !explicit.LanguageConfigured() {
		t.Fatalf("explicit language = %q, configured = %v", explicit.Language, explicit.LanguageConfigured())
	}
}

func TestProfilesKeepIndependentRestoreModes(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, strings.TrimSpace(`
profiles:
  - name: one
    source_dirs: /srv/one
    restore_mode: replace
    remote_dir: /one
  - name: two
    source_dirs: /srv/two
    restore_mode: merge
    remote_dir: /two
`)+"\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Profiles[0].RestoreMode != RestoreReplace || cfg.Profiles[1].RestoreMode != RestoreMerge {
		t.Fatalf("restore modes = %q, %q", cfg.Profiles[0].RestoreMode, cfg.Profiles[1].RestoreMode)
	}
}

func TestRestoreKeepAndOverridesRoundTripWithNormalization(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, strings.TrimSpace(`
profiles:
  - name: app
    source_dirs: /srv/./app/
    restore_mode: KEEP
    remote_dir: /app
    restore_overrides:
      - path: /srv/app/./config/../config
        mode: KEEP
      - path: /srv/app/uploads/
        mode: REPLACE
`)+"\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	profile := cfg.Profiles[0]
	want := []RestoreOverride{
		{Path: "/srv/app/config", Mode: RestoreKeep},
		{Path: "/srv/app/uploads", Mode: RestoreReplace},
	}
	if profile.RestoreMode != RestoreKeep || !reflect.DeepEqual(profile.RestoreOverrides, want) {
		t.Fatalf("profile = %+v, want restore mode keep and overrides %+v", profile, want)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reloaded.Profiles[0].RestoreOverrides, want) {
		t.Fatalf("reloaded overrides = %+v, want %+v", reloaded.Profiles[0].RestoreOverrides, want)
	}
}

func TestValidateRejectsInvalidRestoreOverrides(t *testing.T) {
	t.Parallel()
	tests := map[string][]RestoreOverride{
		"outside source": {{Path: "/etc/app/config", Mode: RestoreKeep}},
		"source root":    {{Path: "/srv/app", Mode: RestoreKeep}},
		"duplicate path": {
			{Path: "/srv/app/config", Mode: RestoreKeep},
			{Path: "/srv/app/./config/", Mode: RestoreReplace},
		},
		"ask mode": {{Path: "/srv/app/config", Mode: RestoreAsk}},
		"relative": {{Path: "app/config", Mode: RestoreKeep}},
	}
	for name, overrides := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := Defaults()
			cfg.Profiles = []Profile{{
				Name: "app", SourceDirs: []string{"/srv/app"}, RestoreMode: RestoreKeep,
				RestoreOverrides: overrides, RemoteDir: "/app",
			}}
			cfg.Normalize()
			if err := cfg.Validate(); err == nil {
				t.Fatal("Validate() succeeded for invalid restore override")
			}
		})
	}
}

func TestValidateRejectsInvalidConfiguration(t *testing.T) {
	t.Parallel()
	tests := map[string]func(*Config){
		"language": func(cfg *Config) { cfg.Language = "fr-FR" },
		"restore mode": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "app", SourceDirs: []string{"/srv/app"}, RestoreMode: "automatic", RemoteDir: "/app"}}
		},
		"base URL": func(cfg *Config) { cfg.WebDAV.BaseURL = "relative" },
		"URL credentials": func(cfg *Config) {
			cfg.WebDAV.BaseURL = "https://user:pass@example.com/dav"
		},
		"auth": func(cfg *Config) { cfg.WebDAV.Auth = "negotiate" },
		"remote traversal": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "app", SourceDirs: []string{"/srv/app"}, RemoteDir: "/../escape"}}
		},
		"duplicate name": func(cfg *Config) {
			cfg.Profiles = []Profile{
				{Name: "app", SourceDirs: []string{"/srv/a"}, RemoteDir: "/a"},
				{Name: "app", SourceDirs: []string{"/srv/b"}, RemoteDir: "/b"},
			}
		},
		"unsafe name": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "../app", SourceDirs: []string{"/srv/app"}, RemoteDir: "/app"}}
		},
		"relative source": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "app", SourceDirs: []string{"srv/app"}, RemoteDir: "/app"}}
		},
		"root source": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "app", SourceDirs: []string{"/"}, RemoteDir: "/app"}}
		},
		"empty source list": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "app", RemoteDir: "/app"}}
		},
		"duplicate source": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "app", SourceDirs: []string{"/srv/app", "/srv/app/"}, RemoteDir: "/app"}}
		},
		"same parent source": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "app", SourceDirs: []string{"/srv/app", "/srv/app/nested"}, RemoteDir: "/app"}}
		},
		"descendant source pair": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "app", SourceDirs: []string{"/srv/app/nested", "/srv/app"}, RemoteDir: "/app"}}
		},
		"root temp": func(cfg *Config) {
			cfg.Storage.TempDir = "/"
		},
		"empty remote dir": func(cfg *Config) {
			cfg.Profiles = []Profile{{Name: "app", SourceDirs: []string{"/srv/app"}}}
		},
		"missing CA": func(cfg *Config) {
			cfg.WebDAV.CAFile = "/does/not/exist.pem"
		},
		"part size": func(cfg *Config) {
			cfg.Upload.PartSizeMiB = 0
		},
		"concurrency low": func(cfg *Config) {
			cfg.Upload.Concurrency = 0
		},
		"concurrency high": func(cfg *Config) {
			cfg.Upload.Concurrency = 9
		},
		"negative retries": func(cfg *Config) {
			cfg.Upload.Retries = -1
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
		{Name: "one", SourceDirs: []string{"/srv/one"}, RemoteDir: "/one", Password: "one-secret"},
		{Name: "two", SourceDirs: []string{"/srv/two"}, RemoteDir: "/two"},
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
	profile := Profile{Name: "app", SourceDirs: []string{source}, RemoteDir: "/app"}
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
			profile := Profile{Name: "app", SourceDirs: []string{path}, RemoteDir: "/app"}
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
			profile := Profile{Name: "app", SourceDirs: []string{source}, RemoteDir: "/app"}

			err := ValidateUpload(cfg, profile)
			if err == nil || !strings.Contains(err.Error(), "inside source directory") {
				t.Fatalf("ValidateUpload() = %v, want temp directory overlap error", err)
			}
		})
	}
}

func TestValidateRejectsTempDirectoryInsideAnySourceDirectory(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	first := filepath.Join(base, "first")
	second := filepath.Join(base, "second")
	if err := os.Mkdir(first, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(second, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Defaults()
	cfg.Storage.TempDir = filepath.Join(second, "work")
	cfg.Profiles = []Profile{{
		Name: "app", SourceDirs: []string{first, second}, RestoreMode: RestoreAsk, RemoteDir: "/app",
	}}
	cfg.Normalize()
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "inside source directory") {
		t.Fatalf("Validate() = %v, want temp overlap error", err)
	}
}

func TestValidateRejectsExistingSourceFile(t *testing.T) {
	t.Parallel()
	source := filepath.Join(t.TempDir(), "app")
	if err := os.WriteFile(source, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Defaults()
	cfg.Profiles = []Profile{{
		Name: "app", SourceDirs: []string{source}, RestoreMode: RestoreAsk, RemoteDir: "/app",
	}}
	cfg.Normalize()
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("Validate() = %v, want non-directory error", err)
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
