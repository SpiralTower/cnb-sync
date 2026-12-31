package app

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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
	"golang.org/x/sys/unix"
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
		Name:       "app",
		SourceDirs: []string{source},
		RemoteDir:  "/app",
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
	if !strings.Contains(output, source+" overwrite current.txt") || !strings.Contains(output, source+" merge nested") {
		t.Fatalf("merge item output = %q", output)
	}
	readAppFileEqual(t, filepath.Join(source, "current.txt"), []byte("current"))
	readAppFileEqual(t, filepath.Join(source, "merge-only.txt"), []byte("keep me"))

	code, _, errOutput = run("--upload", "app", "--yes")
	if code == 0 || !strings.Contains(errOutput, "does not overwrite") {
		t.Fatalf("conflict code = %d, stderr = %q", code, errOutput)
	}
}

func TestUploadDownloadPreservesMetadataAndWarnsForSocket(t *testing.T) {
	t.Parallel()
	server := newAppDAV(t)
	defer server.Close()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o750)
	filePath := filepath.Join(source, "metadata.txt")
	writeAppFile(t, filePath, []byte("metadata"), 0o640)
	const xattrName = "user.cnb-sync"
	const xattrValue = "preserved\x00value"
	if err := unix.Setxattr(filePath, xattrName, []byte(xattrValue), 0); err != nil {
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
			t.Skip("filesystem does not support user xattrs")
		}
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside.txt")
	writeAppFile(t, outside, []byte("outside"), 0o600)
	if err := os.Symlink(outside, filepath.Join(source, "absolute-link")); err != nil {
		t.Fatal(err)
	}
	socketPath := filepath.Join(source, "control.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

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
		Name:       "app",
		SourceDirs: []string{source},
		RemoteDir:  "/app",
	}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		application := New("test", strings.NewReader(""), &out, &errOut, false)
		application.ConfigPath = configPath
		application.Now = func() time.Time {
			return time.Date(2026, 12, 5, 9, 10, 11, 0, time.UTC)
		}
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
	if !strings.Contains(errOutput, "Warning: ignoring Unix socket") ||
		!strings.Contains(errOutput, "警告：忽略 Unix 套接字") ||
		!strings.Contains(errOutput, socketPath) {
		t.Fatalf("socket warning = %q", errOutput)
	}

	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	code, output, errOutput = run("--download", "app", "--yes")
	if code != 0 {
		t.Fatalf("download code = %d, stderr = %q", code, errOutput)
	}
	if !strings.Contains(output, "Restore complete") {
		t.Fatalf("download output = %q", output)
	}
	readAppFileEqual(t, filePath, []byte("metadata"))
	size, err := unix.Getxattr(filePath, xattrName, nil)
	if err != nil {
		t.Fatal(err)
	}
	xattr := make([]byte, size)
	size, err = unix.Getxattr(filePath, xattrName, xattr)
	if err != nil {
		t.Fatal(err)
	}
	if string(xattr[:size]) != xattrValue {
		t.Fatalf("xattr = %q, want %q", xattr[:size], xattrValue)
	}
	link, err := os.Readlink(filepath.Join(source, "absolute-link"))
	if err != nil {
		t.Fatal(err)
	}
	if link != outside {
		t.Fatalf("absolute symlink target = %q, want %q", link, outside)
	}
	readAppFileEqual(t, outside, []byte("outside"))
	if _, err := os.Lstat(socketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket was restored: %v", err)
	}
}

func TestMultipartUploadListDownloadAndRestore(t *testing.T) {
	server := newAppDAV(t)
	defer server.Close()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o755)
	content := make([]byte, 1536*1024)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	writeAppFile(t, filepath.Join(source, "large.bin"), content, 0o640)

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
	cfg.Upload = config.UploadConfig{PartSizeMiB: 1, Concurrency: 4, Retries: 0}
	cfg.Profiles = []config.Profile{{
		Name: "app", SourceDirs: []string{source}, RemoteDir: "/app", MultipartUpload: true,
	}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	fixedNow := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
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
	name := "app_20261205T120000Z.tar.gz.age"
	category := "/dav/backup/app/"
	manifestPath := category + name + ".manifest.json"
	server.mu.Lock()
	manifestData, ok := server.files[manifestPath]
	server.mu.Unlock()
	if !ok {
		t.Fatalf("remote files do not contain %s", manifestPath)
	}
	var manifest struct {
		SetID string `json:"set_id"`
		Parts []struct {
			Name string `json:"name"`
		} `json:"parts"`
	}
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Parts) < 2 {
		t.Fatalf("archive produced %d parts, want multiple parts", len(manifest.Parts))
	}
	if server.hasFile(category + name) {
		t.Fatal("multipart upload also published a legacy single-file archive")
	}

	code, output, errOutput = run("--list", "app")
	if code != 0 || !strings.Contains(output, name) {
		t.Fatalf("list code = %d, stderr = %q, output = %q", code, errOutput, output)
	}

	writeAppFile(t, filepath.Join(source, "large.bin"), []byte("modified"), 0o600)
	writeAppFile(t, filepath.Join(source, "keep.txt"), []byte("keep"), 0o600)
	before := snapshotTree(t, source)
	partPath := fmt.Sprintf("%s%s.parts/%s/%s", category, name, manifest.SetID, manifest.Parts[0].Name)
	server.mu.Lock()
	corruptPart := append([]byte(nil), server.files[partPath]...)
	originalPart := append([]byte(nil), corruptPart...)
	corruptPart[0] ^= 0xff
	server.files[partPath] = corruptPart
	server.mu.Unlock()

	code, _, errOutput = run("--download", "app", "--yes")
	if code == 0 || !strings.Contains(errOutput, "sha256") {
		t.Fatalf("corrupt download code = %d, stderr = %q", code, errOutput)
	}
	if after := snapshotTree(t, source); !reflect.DeepEqual(before, after) {
		t.Fatalf("failed multipart download modified the restore target\nbefore: %#v\nafter:  %#v", before, after)
	}

	server.mu.Lock()
	server.files[partPath] = originalPart
	server.mu.Unlock()
	missingPath := fmt.Sprintf("%s%s.parts/%s/%s", category, name, manifest.SetID, manifest.Parts[1].Name)
	server.mu.Lock()
	missingPart := append([]byte(nil), server.files[missingPath]...)
	delete(server.files, missingPath)
	server.mu.Unlock()
	code, _, errOutput = run("--download", "app", "--yes")
	if code == 0 || !strings.Contains(errOutput, "part") {
		t.Fatalf("missing-part download code = %d, stderr = %q", code, errOutput)
	}
	if after := snapshotTree(t, source); !reflect.DeepEqual(before, after) {
		t.Fatalf("failed missing-part download modified the restore target\nbefore: %#v\nafter:  %#v", before, after)
	}
	server.mu.Lock()
	server.files[missingPath] = missingPart
	server.mu.Unlock()

	code, output, errOutput = run("--download", "app", "--yes")
	if code != 0 {
		t.Fatalf("download code = %d, stderr = %q", code, errOutput)
	}
	if !strings.Contains(output, "Restore complete") {
		t.Fatalf("download output = %q", output)
	}
	readAppFileEqual(t, filepath.Join(source, "large.bin"), content)
	if _, err := os.Stat(filepath.Join(source, "keep.txt")); !os.IsNotExist(err) {
		t.Fatalf("replace restore kept extra file: %v", err)
	}
}

func TestMultipartDownloadHonorsConfiguredRetries(t *testing.T) {
	server := newAppDAV(t)
	defer server.Close()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o755)
	content := make([]byte, 1536*1024)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	writeAppFile(t, filepath.Join(source, "large.bin"), content, 0o640)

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
	cfg.Upload = config.UploadConfig{PartSizeMiB: 1, Concurrency: 2, Retries: 0}
	cfg.Profiles = []config.Profile{{
		Name: "app", SourceDirs: []string{source}, RemoteDir: "/app", MultipartUpload: true,
	}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	fixedNow := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	run := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		application := New("test", strings.NewReader(""), &out, &errOut, false)
		application.ConfigPath = configPath
		application.Now = func() time.Time { return fixedNow }
		code := application.Run(args)
		return code, out.String(), errOut.String()
	}

	if code, _, errOutput := run("--upload", "app", "--yes"); code != 0 {
		t.Fatalf("upload code = %d, stderr = %q", code, errOutput)
	}
	server.failDownload("part-000000", 1)
	code, _, errOutput := run("--download", "app", "--yes")
	if code == 0 || !strings.Contains(errOutput, "part-000000") {
		t.Fatalf("download code = %d, stderr = %q; retries: 0 should not retry", code, errOutput)
	}
}

func TestResumeCommandCompletesFailedMultipartUpload(t *testing.T) {
	server := newAppDAV(t)
	defer server.Close()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o755)
	content := make([]byte, 1536*1024)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	writeAppFile(t, filepath.Join(source, "large.bin"), content, 0o640)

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
	cfg.Upload = config.UploadConfig{PartSizeMiB: 1, Concurrency: 4, Retries: 0}
	cfg.Profiles = []config.Profile{{
		Name: "app", SourceDirs: []string{source}, RemoteDir: "/app", MultipartUpload: true,
	}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	server.failPart("part-000001", 1)

	fixedNow := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	run := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		application := New("test", strings.NewReader(""), &out, &errOut, false)
		application.ConfigPath = configPath
		application.Now = func() time.Time { return fixedNow }
		code := application.Run(args)
		return code, out.String(), errOut.String()
	}
	code, _, errOutput := run("--upload", "app", "--yes")
	if code == 0 {
		t.Fatal("upload unexpectedly succeeded after an injected part failure")
	}
	name := "app_20261205T120000Z.tar.gz.age"
	localPath := filepath.Join(cfg.Storage.TempDir, name)
	if _, err := os.Stat(localPath); err != nil {
		t.Fatalf("failed upload removed the local archive: %v", err)
	}
	if server.hasFile("/dav/backup/app/" + name + ".manifest.json") {
		t.Fatal("failed upload published the final manifest")
	}
	if !server.hasFile("/dav/backup/app/" + name + ".upload.json") {
		t.Fatal("failed upload did not retain the staging manifest")
	}

	code, output, errOutput := run("--resume", "app")
	if code != 0 {
		t.Fatalf("resume code = %d, stderr = %q", code, errOutput)
	}
	if !strings.Contains(output, "Selected local archive: "+localPath) ||
		!strings.Contains(output, "Resume complete") {
		t.Fatalf("resume output = %q", output)
	}
	if !server.hasFile("/dav/backup/app/" + name + ".manifest.json") {
		t.Fatal("resume did not publish the final manifest")
	}

	code, output, errOutput = run("--resume", "app")
	if code != 0 || !strings.Contains(output, "already complete") {
		t.Fatalf("completed resume code = %d, stderr = %q, output = %q", code, errOutput, output)
	}
}

func TestBareCommandUsesConfiguredLanguageWithoutPrompt(t *testing.T) {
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
	cfg.Profiles = []config.Profile{{Name: "app", SourceDirs: []string{source}, RemoteDir: "/app"}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	input := strings.NewReader("\n0\n")
	var out, errOut bytes.Buffer
	application := New("test", input, &out, &errOut, true)
	application.ConfigPath = configPath
	code := application.Run(nil)
	if code != 0 {
		t.Fatalf("Run() code = %d, stderr = %q", code, errOut.String())
	}
	if strings.Contains(out.String(), "Select language") {
		t.Fatalf("bare command prompted for a configured language: %q", out.String())
	}
	if !strings.Contains(out.String(), "Select an operation") || !strings.Contains(out.String(), "0. Exit") {
		t.Fatalf("output did not use selected English language: %q", out.String())
	}
	reloaded, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Language != config.LanguageEnglish {
		t.Fatalf("bare command changed persisted language to %q", reloaded.Language)
	}
}

func TestBareMenuPromptsForMissingLanguageAndPersistsIt(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o755)
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.WebDAV.BaseURL = "https://example.com/dav"
	cfg.WebDAV.Username = "user"
	cfg.Archive.Password = "secret"
	cfg.Profiles = []config.Profile{{Name: "app", SourceDirs: []string{source}, RemoteDir: "/app"}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	removeTopLevelLanguage(t, configPath)

	input := strings.NewReader("2\n\n0\n")
	var out, errOut bytes.Buffer
	application := New("test", input, &out, &errOut, true)
	application.ConfigPath = configPath
	if code := application.Run(nil); code != 0 {
		t.Fatalf("Run() code = %d, stderr = %q", code, errOut.String())
	}
	if got := strings.Count(out.String(), "请选择语言"); got != 1 {
		t.Fatalf("language prompts = %d, output = %q", got, out.String())
	}
	if !strings.Contains(out.String(), "Select an operation") {
		t.Fatalf("menu did not use the selected language: %q", out.String())
	}
	reloaded, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Language != config.LanguageEnglish || !reloaded.LanguageConfigured() {
		t.Fatalf("persisted language = %q, configured = %v", reloaded.Language, reloaded.LanguageConfigured())
	}
}

func TestConfigPersistsMissingLanguageBeforePromptsComplete(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	removeTopLevelLanguage(t, configPath)

	var out, errOut bytes.Buffer
	application := New("test", strings.NewReader("2\n"), &out, &errOut, true)
	application.ConfigPath = configPath
	if code := application.Run([]string{"--config=settings"}); code == 0 {
		t.Fatal("config command unexpectedly completed after input ended")
	}
	reloaded, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Language != config.LanguageEnglish || !reloaded.LanguageConfigured() {
		t.Fatalf("language was not persisted immediately: %q configured=%v", reloaded.Language, reloaded.LanguageConfigured())
	}
}

func TestConfigSettingsUpdatesOnlyGlobalSettings(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o755)
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.Language = config.LanguageEnglish
	cfg.WebDAV = config.WebDAVConfig{
		BaseURL:    "https://old.example/dav",
		Username:   "old-user",
		Password:   "old-webdav-password",
		Auth:       config.AuthDigest,
		RemoteRoot: "/old-root",
	}
	cfg.Storage.TempDir = filepath.Join(base, "old-work")
	cfg.Archive.Password = "old-archive-password"
	cfg.Profiles = []config.Profile{{
		Name:            "app",
		SourceDirs:      []string{source},
		RestoreMode:     config.RestoreMerge,
		RemoteDir:       "/app",
		Password:        "profile-password",
		MultipartUpload: true,
	}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	before, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}

	newWork := filepath.Join(base, "new-work")
	input := strings.Join([]string{
		"https://new.example/dav/",
		"new-user",
		"new-webdav-password",
		"1",
		"/new-root",
		"",
		"",
		newWork,
		"128",
		"2",
		"1",
		"new-archive-password",
	}, "\n")
	var out, errOut bytes.Buffer
	application := New("test", strings.NewReader(input), &out, &errOut, true)
	application.ConfigPath = configPath
	if code := application.Run([]string{"--config=settings"}); code != 0 {
		t.Fatalf("config settings code = %d, stderr = %q, output = %q", code, errOut.String(), out.String())
	}
	if strings.Contains(out.String(), "Profiles:") || strings.Contains(out.String(), "备份项：") {
		t.Fatalf("settings command entered the profile editor: %q", out.String())
	}

	after, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after.Profiles, before.Profiles) {
		t.Fatalf("settings command changed profiles\nbefore: %#v\nafter:  %#v", before.Profiles, after.Profiles)
	}
	if after.Language != config.LanguageEnglish || !after.LanguageConfigured() {
		t.Fatalf("settings command changed language to %q (configured=%v)", after.Language, after.LanguageConfigured())
	}
	if after.WebDAV.BaseURL != "https://new.example/dav" ||
		after.WebDAV.Username != "new-user" ||
		after.WebDAV.Password != "new-webdav-password" ||
		after.WebDAV.Auth != config.AuthBasic ||
		after.WebDAV.RemoteRoot != "/new-root" {
		t.Fatalf("updated WebDAV = %+v", after.WebDAV)
	}
	if after.Storage.TempDir != newWork {
		t.Fatalf("temp dir = %q, want %q", after.Storage.TempDir, newWork)
	}
	if after.Upload.PartSizeMiB != 128 || after.Upload.Concurrency != 2 || after.Upload.Retries != 1 {
		t.Fatalf("updated upload = %+v", after.Upload)
	}
	if after.Archive.Password != "new-archive-password" {
		t.Fatal("settings command did not update the default archive password")
	}
}

func TestConfigProfilesUpdatesOnlyProfiles(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o755)
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.Language = config.LanguageEnglish
	cfg.WebDAV = config.WebDAVConfig{
		BaseURL:    "https://example.com/dav",
		Username:   "user",
		Password:   "webdav-password",
		Auth:       config.AuthDigest,
		RemoteRoot: "/backup",
	}
	cfg.Storage.TempDir = filepath.Join(base, "work")
	cfg.Archive.Password = "archive-password"
	cfg.Upload = config.UploadConfig{PartSizeMiB: 64, Concurrency: 3, Retries: 2}
	cfg.Profiles = []config.Profile{{
		Name:        "app",
		SourceDirs:  []string{source},
		RestoreMode: config.RestoreReplace,
		RemoteDir:   "/app",
	}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	before, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}

	input := strings.Join([]string{
		"2",
		"1",
		"renamed",
		"",
		"/renamed",
		"",
		"",
		"2",
		"4",
		"4",
	}, "\n")
	var out, errOut bytes.Buffer
	application := New("test", strings.NewReader(input), &out, &errOut, true)
	application.ConfigPath = configPath
	if code := application.Run([]string{"--config=profiles"}); code != 0 {
		t.Fatalf("config profiles code = %d, stderr = %q, output = %q", code, errOut.String(), out.String())
	}
	if strings.Contains(out.String(), "WebDAV URL") || strings.Contains(out.String(), "WebDAV 地址") {
		t.Fatalf("profiles command entered global settings: %q", out.String())
	}

	after, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after.WebDAV, before.WebDAV) ||
		!reflect.DeepEqual(after.Storage, before.Storage) ||
		!reflect.DeepEqual(after.Archive, before.Archive) ||
		!reflect.DeepEqual(after.Upload, before.Upload) {
		t.Fatalf("profiles command changed global settings\nbefore: %+v %+v %+v %+v\nafter:  %+v %+v %+v %+v",
			before.WebDAV, before.Storage, before.Archive, before.Upload,
			after.WebDAV, after.Storage, after.Archive, after.Upload)
	}
	if after.Language != config.LanguageEnglish || !after.LanguageConfigured() {
		t.Fatalf("profiles command changed language to %q (configured=%v)", after.Language, after.LanguageConfigured())
	}
	if len(after.Profiles) != 1 ||
		after.Profiles[0].Name != "renamed" ||
		after.Profiles[0].RemoteDir != "/renamed" ||
		after.Profiles[0].RestoreMode != config.RestoreMerge {
		t.Fatalf("updated profiles = %#v", after.Profiles)
	}
}

func TestExplicitCommandWithMissingLanguageUsesChineseWithoutWriting(t *testing.T) {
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
	cfg.Profiles = []config.Profile{{Name: "app", SourceDirs: []string{source}, RemoteDir: "/app"}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	removeTopLevelLanguage(t, configPath)
	before, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	application := New("test", strings.NewReader(""), &out, &errOut, false)
	application.ConfigPath = configPath
	if code := application.Run([]string{"--list"}); code == 0 {
		t.Fatal("explicit command without a profile unexpectedly succeeded")
	}
	if strings.Contains(out.String(), "Select language") || !strings.Contains(errOut.String(), "必须指定备份项") {
		t.Fatalf("output = %q, stderr = %q", out.String(), errOut.String())
	}
	after, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatal("explicit command wrote the missing language back to config")
	}
}

func TestMenuSwitchLanguagePersistsAndChangesSession(t *testing.T) {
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
	cfg.Profiles = []config.Profile{{Name: "app", SourceDirs: []string{source}, RemoteDir: "/app"}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	input := strings.NewReader("\n6\n1\n0\n")
	var out, errOut bytes.Buffer
	application := New("test", input, &out, &errOut, true)
	application.ConfigPath = configPath
	if code := application.Run(nil); code != 0 {
		t.Fatalf("Run() code = %d, stderr = %q, output = %q", code, errOut.String(), out.String())
	}
	if !strings.Contains(out.String(), "4. Edit profiles") ||
		!strings.Contains(out.String(), "5. Update settings") ||
		!strings.Contains(out.String(), "6. Switch language") ||
		!strings.Contains(out.String(), "7. Resume an unfinished multipart upload") ||
		!strings.Contains(out.String(), "8. Check for updates") {
		t.Fatalf("English menu numbering = %q", out.String())
	}
	if !strings.Contains(out.String(), "4. 编辑备份项") ||
		!strings.Contains(out.String(), "5. 更新配置") ||
		!strings.Contains(out.String(), "6. 切换语言") ||
		!strings.Contains(out.String(), "7. 继续未完成的分片上传") ||
		!strings.Contains(out.String(), "8. 检查更新") {
		t.Fatalf("Chinese menu numbering = %q", out.String())
	}
	if got := strings.Count(out.String(), "请选择操作"); got != 1 {
		t.Fatalf("menu did not switch to Chinese after language change: %q", out.String())
	}
	reloaded, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Language != config.LanguageChinese {
		t.Fatalf("switched language = %q", reloaded.Language)
	}
	if !reflect.DeepEqual(reloaded.Profiles, cfg.Profiles) {
		t.Fatalf("language switch changed profiles: %#v", reloaded.Profiles)
	}
}

func TestMenuSeparatesProfileAndSettingsEditors(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o755)
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.Language = config.LanguageEnglish
	cfg.WebDAV = config.WebDAVConfig{
		BaseURL:    "https://old.example/dav",
		Username:   "old-user",
		Password:   "webdav-password",
		Auth:       config.AuthBasic,
		RemoteRoot: "/backup",
	}
	cfg.Storage.TempDir = filepath.Join(base, "work")
	cfg.Archive.Password = "archive-password"
	cfg.Profiles = []config.Profile{{
		Name:        "app",
		SourceDirs:  []string{source},
		RestoreMode: config.RestoreAsk,
		RemoteDir:   "/app",
	}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	input := strings.Join([]string{
		"",
		"4",
		"2",
		"1",
		"renamed",
		"",
		"/renamed",
		"",
		"",
		"",
		"4",
		"4",
		"5",
		"https://new.example/dav",
		"new-user",
		"",
		"",
		"",
		"",
		"",
		"",
		"",
		"",
		"",
		"",
		"0",
	}, "\n")
	var out, errOut bytes.Buffer
	application := New("test", strings.NewReader(input), &out, &errOut, true)
	application.ConfigPath = configPath
	if code := application.Run(nil); code != 0 {
		t.Fatalf("Run() code = %d, stderr = %q, output = %q", code, errOut.String(), out.String())
	}
	if got := strings.Count(out.String(), "Select an operation"); got != 3 {
		t.Fatalf("menu did not return after both saved editors: %d menu prompts, output = %q", got, out.String())
	}
	settingsStart := strings.Index(out.String(), "WebDAV URL")
	if settingsStart < 0 || strings.Contains(out.String()[settingsStart:], "Profiles:") {
		t.Fatalf("profile editor ran during settings update: output = %q", out.String())
	}

	reloaded, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Profiles) != 1 ||
		reloaded.Profiles[0].Name != "renamed" ||
		reloaded.Profiles[0].RemoteDir != "/renamed" ||
		reloaded.Profiles[0].RestoreMode != config.RestoreAsk {
		t.Fatalf("menu profile edit was lost: %#v", reloaded.Profiles)
	}
	if reloaded.WebDAV.BaseURL != "https://new.example/dav" ||
		reloaded.WebDAV.Username != "new-user" ||
		reloaded.WebDAV.Password != "webdav-password" {
		t.Fatalf("menu settings edit = %+v", reloaded.WebDAV)
	}
	if reloaded.Language != config.LanguageEnglish {
		t.Fatalf("menu settings changed language to %q", reloaded.Language)
	}
}

func TestMenuFirstRunCompletesSetupBeforeShowingMenu(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o755)
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	input := strings.Join([]string{
		"2",
		"",
		"http://example.com/dav",
		"user",
		"webdav-password",
		"",
		"",
		"",
		"",
		filepath.Join(base, "work"),
		"",
		"",
		"",
		"archive-password",
		"1",
		"app",
		source,
		"",
		"",
		"",
		"",
		"",
		"4",
		"4",
		"0",
	}, "\n")
	var out, errOut bytes.Buffer
	application := New("test", strings.NewReader(input), &out, &errOut, true)
	application.ConfigPath = configPath
	if code := application.Run(nil); code != 0 {
		t.Fatalf("Run() code = %d, stderr = %q, output = %q", code, errOut.String(), out.String())
	}
	profilesIndex := strings.Index(out.String(), "Profiles:")
	menuIndex := strings.Index(out.String(), "\n1. Upload backup")
	if profilesIndex < 0 || menuIndex < 0 || menuIndex < profilesIndex {
		t.Fatalf("menu appeared before first-run setup completed: %q", out.String())
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Language != config.LanguageEnglish ||
		cfg.WebDAV.BaseURL != "http://example.com/dav" ||
		len(cfg.Profiles) != 1 ||
		cfg.Profiles[0].RestoreMode != config.RestoreAsk {
		t.Fatalf("first-run config = %+v", cfg)
	}
}

func TestMenuEmptyInputExitsByDefault(t *testing.T) {
	t.Parallel()
	configPath := filepath.Join(t.TempDir(), "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.Language = config.LanguageEnglish
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	application := New("test", strings.NewReader("\n\n"), &out, &errOut, true)
	application.ConfigPath = configPath
	if code := application.Run(nil); code != 0 {
		t.Fatalf("Run() code = %d, stderr = %q", code, errOut.String())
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
		Name: "app", SourceDirs: []string{source}, RestoreMode: config.RestoreReplace, RemoteDir: "/app",
	}}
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

	code, output, errOutput := run(true, "\n3\n1\n\ny\n0\n")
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
	if reloaded.Language != config.LanguageEnglish {
		t.Fatalf("download persisted session language %q", reloaded.Language)
	}
}

func TestInteractiveAskModeDoesNotPersistSelection(t *testing.T) {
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
	cfg.Profiles = []config.Profile{{Name: "app", SourceDirs: []string{source}, RemoteDir: "/app"}}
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

	writeAppFile(t, filepath.Join(source, "current.txt"), []byte("changed"), 0o600)
	writeAppFile(t, filepath.Join(source, "keep.txt"), []byte("keep"), 0o600)

	code, output, errOutput := run(true, "2\n\ny\n", "--download", "app")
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
	if reloaded.Profiles[0].RestoreMode != config.RestoreAsk {
		t.Fatalf("interactive choice persisted restore mode %q", reloaded.Profiles[0].RestoreMode)
	}
}

func TestDownloadOptionsCanChangeAndSaveRestoreMode(t *testing.T) {
	tests := []struct {
		name             string
		replacementMode  string
		save             string
		wantSavedMode    string
		wantTargetFile   string
		wantLocalExtra   bool
		wantSaveQuestion bool
	}{
		{
			name:             "change for one download",
			replacementMode:  "3",
			save:             "n",
			wantSavedMode:    config.RestoreReplace,
			wantTargetFile:   "local",
			wantLocalExtra:   true,
			wantSaveQuestion: true,
		},
		{
			name:             "change and save",
			replacementMode:  "2",
			save:             "y",
			wantSavedMode:    config.RestoreMerge,
			wantTargetFile:   "archived",
			wantLocalExtra:   true,
			wantSaveQuestion: true,
		},
		{
			name:             "unchanged mode does not ask to save",
			replacementMode:  "1",
			wantSavedMode:    config.RestoreReplace,
			wantTargetFile:   "archived",
			wantLocalExtra:   false,
			wantSaveQuestion: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newAppDAV(t)
			defer server.Close()
			base := t.TempDir()
			source := filepath.Join(base, "source", "app")
			mustAppMkdir(t, source, 0o755)
			writeAppFile(t, filepath.Join(source, "target.txt"), []byte("archived"), 0o600)
			writeAppFile(t, filepath.Join(source, "missing.txt"), []byte("missing"), 0o600)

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
				Name:        "app",
				SourceDirs:  []string{source},
				RestoreMode: config.RestoreReplace,
				RemoteDir:   "/app",
			}}
			if err := config.Save(configPath, cfg); err != nil {
				t.Fatal(err)
			}
			fixedNow := func() time.Time {
				return time.Date(2026, 12, 3, 8, 9, 10, 0, time.UTC)
			}
			upload := New("test", strings.NewReader(""), io.Discard, io.Discard, false)
			upload.ConfigPath = configPath
			upload.Now = fixedNow
			if code := upload.Run([]string{"--upload", "app", "--yes"}); code != 0 {
				t.Fatalf("upload code = %d", code)
			}

			writeAppFile(t, filepath.Join(source, "target.txt"), []byte("local"), 0o600)
			writeAppFile(t, filepath.Join(source, "local.txt"), []byte("local extra"), 0o600)
			if err := os.Remove(filepath.Join(source, "missing.txt")); err != nil {
				t.Fatal(err)
			}

			steps := []string{"", "O", test.replacementMode}
			if test.wantSaveQuestion {
				steps = append(steps, test.save)
			}
			steps = append(steps, "y")
			var out, errOut bytes.Buffer
			download := New("test", strings.NewReader(strings.Join(steps, "\n")+"\n"), &out, &errOut, true)
			download.ConfigPath = configPath
			download.Now = fixedNow
			if code := download.Run([]string{"--download", "app"}); code != 0 {
				t.Fatalf("download code = %d, stderr = %q, output = %q", code, errOut.String(), out.String())
			}
			if got := strings.Count(out.String(), "[y/N/O]"); got != 2 {
				t.Fatalf("confirmation count = %d, want 2; output = %q", got, out.String())
			}
			if got := strings.Contains(out.String(), "Save this restore mode"); got != test.wantSaveQuestion {
				t.Fatalf("save question = %v, want %v; output = %q", got, test.wantSaveQuestion, out.String())
			}
			readAppFileEqual(t, filepath.Join(source, "target.txt"), []byte(test.wantTargetFile))
			if _, err := os.Stat(filepath.Join(source, "local.txt")); (err == nil) != test.wantLocalExtra {
				t.Fatalf("local.txt existence = %v, want %v", err == nil, test.wantLocalExtra)
			}
			reloaded, err := config.Load(configPath)
			if err != nil {
				t.Fatal(err)
			}
			if reloaded.Profiles[0].RestoreMode != test.wantSavedMode {
				t.Fatalf("saved mode = %q, want %q", reloaded.Profiles[0].RestoreMode, test.wantSavedMode)
			}
		})
	}
}

func TestChooseRestoreModeUsesProfileModeAndMergeOverride(t *testing.T) {
	t.Parallel()
	application := New("test", strings.NewReader(""), io.Discard, io.Discard, false)
	tests := []struct {
		name    string
		profile config.Profile
		merge   bool
		yes     bool
		want    backup.RestoreMode
	}{
		{name: "replace", profile: config.Profile{RestoreMode: config.RestoreReplace}, want: backup.RestoreReplace},
		{name: "merge", profile: config.Profile{RestoreMode: config.RestoreMerge}, want: backup.RestoreMerge},
		{name: "ask yes", profile: config.Profile{RestoreMode: config.RestoreAsk}, yes: true, want: backup.RestoreReplace},
		{name: "ask non-interactive", profile: config.Profile{RestoreMode: config.RestoreAsk}, want: backup.RestoreReplace},
		{name: "merge flag", profile: config.Profile{RestoreMode: config.RestoreReplace}, merge: true, want: backup.RestoreMerge},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mode, err := application.chooseRestoreMode(config.LanguageEnglish, test.profile, test.merge, test.yes)
			if err != nil {
				t.Fatal(err)
			}
			if mode != test.want {
				t.Fatalf("mode = %q, want %q", mode, test.want)
			}
		})
	}
}

func TestDownloadPreflightRejectsMergeSymlinkBeforeRemoteAccess(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	mustAppMkdir(t, outside, 0o755)
	target := filepath.Join(base, "source", "app")
	mustAppMkdir(t, filepath.Dir(target), 0o755)
	mustAppMkdir(t, target, 0o755)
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
	cfg.Profiles = []config.Profile{{Name: "app", SourceDirs: []string{target}, RemoteDir: "/app"}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, target); err != nil {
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
	cfg.Profiles = []config.Profile{{Name: "app", SourceDirs: []string{source}, RemoteDir: "/app"}}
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
	if !strings.Contains(out.String(), "--resume") {
		t.Fatalf("help output does not document --resume: %q", out.String())
	}
	if !strings.Contains(out.String(), "--update") {
		t.Fatalf("help output does not document --update: %q", out.String())
	}
	if !strings.Contains(out.String(), "--config=profiles") ||
		!strings.Contains(out.String(), "--config=settings") {
		t.Fatalf("help output does not document both config commands: %q", out.String())
	}
	if !strings.Contains(out.String(), "replace, merge, or ask") {
		t.Fatalf("help output does not document all restore modes: %q", out.String())
	}
}

func TestParseOptions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		args    []string
		command string
		section string
		profile string
		yes     bool
		merge   bool
		wantErr bool
	}{
		{args: nil, command: commandMenu},
		{args: []string{"--upload", "app", "--yes"}, command: commandUpload, profile: "app", yes: true},
		{args: []string{"--download=app"}, command: commandDownload, profile: "app"},
		{args: []string{"--download", "app", "--merge"}, command: commandDownload, profile: "app", merge: true},
		{args: []string{"--resume", "app"}, command: commandResume, profile: "app"},
		{args: []string{"--resume=app"}, command: commandResume, profile: "app"},
		{args: []string{"--update"}, command: commandUpdate},
		{args: []string{"--config=profiles"}, command: commandConfig, section: configSectionProfiles},
		{args: []string{"--config=settings"}, command: commandConfig, section: configSectionSettings},
		{args: []string{"--list", "one", "two"}, wantErr: true},
		{args: []string{"--upload", "--list"}, wantErr: true},
		{args: []string{"--update", "--list"}, wantErr: true},
		{args: []string{"--update", "app"}, wantErr: true},
		{args: []string{"--upload", "app", "--merge"}, wantErr: true},
		{args: []string{"--list", "app", "--merge"}, wantErr: true},
		{args: []string{"--yes"}, wantErr: true},
		{args: []string{"--unknown"}, wantErr: true},
		{args: []string{"--config"}, wantErr: true},
		{args: []string{"--config="}, wantErr: true},
		{args: []string{"--config=other"}, wantErr: true},
		{args: []string{"--config", "settings"}, wantErr: true},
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
		if got.command != test.command || got.configSection != test.section ||
			got.profile != test.profile || got.yes != test.yes || got.merge != test.merge {
			t.Fatalf("parseOptions(%v) = %+v", test.args, got)
		}
	}
}

func TestConfigCommandRejectsBareAndUnknownSections(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"--config"},
		{"--config=unknown"},
		{"--config", "settings"},
	} {
		configPath := filepath.Join(t.TempDir(), "config", "cnb-sync-conf.conf")
		var out, errOut bytes.Buffer
		application := New("test", strings.NewReader(""), &out, &errOut, true)
		application.ConfigPath = configPath
		if code := application.Run(args); code != 2 {
			t.Fatalf("Run(%v) code = %d, want 2", args, code)
		}
		if !strings.Contains(errOut.String(), "--config=profiles") ||
			!strings.Contains(errOut.String(), "--config=settings") {
			t.Fatalf("Run(%v) error = %q", args, errOut.String())
		}
		if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Run(%v) touched config path: %v", args, err)
		}
	}
}

func TestConfigCommandsDoNotOverwriteInvalidConfig(t *testing.T) {
	t.Parallel()
	for _, section := range []string{configSectionProfiles, configSectionSettings} {
		section := section
		t.Run(section, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			configDir := filepath.Join(base, "config")
			mustAppMkdir(t, configDir, 0o700)
			configPath := filepath.Join(configDir, "cnb-sync-conf.conf")
			original := []byte("language: [invalid\n")
			if err := os.WriteFile(configPath, original, 0o600); err != nil {
				t.Fatal(err)
			}

			var out, errOut bytes.Buffer
			application := New("test", strings.NewReader(""), &out, &errOut, true)
			application.ConfigPath = configPath
			if code := application.Run([]string{"--config=" + section}); code != 1 {
				t.Fatalf("config code = %d, stderr = %q", code, errOut.String())
			}
			if !strings.Contains(errOut.String(), "parse config") {
				t.Fatalf("config error = %q", errOut.String())
			}
			after, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, original) {
				t.Fatalf("invalid config was overwritten\nbefore: %q\nafter:  %q", original, after)
			}
		})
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

func TestLatestLocalArchiveSelectsNewestMatchingProfile(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	for _, name := range []string{
		"app_20261203T080910Z.tar.gz.age",
		"app_20261205T120000Z.tar.gz.age",
		"other_20261206T120000Z.tar.gz.age",
		"notes.txt",
	} {
		writeAppFile(t, filepath.Join(directory, name), []byte(name), 0o600)
	}
	name, selected, err := latestLocalArchive(directory, "app", config.LanguageEnglish)
	if err != nil {
		t.Fatal(err)
	}
	if name != "app_20261205T120000Z.tar.gz.age" || selected != filepath.Join(directory, name) {
		t.Fatalf("selected archive = %q, %q", name, selected)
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
	cfg.Profiles = []config.Profile{{Name: "app", SourceDirs: []string{source}, RemoteDir: "/app"}}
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
	for _, section := range []string{configSectionProfiles, configSectionSettings} {
		section := section
		t.Run(section, func(t *testing.T) {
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
				"",
				"",
				"",
				"archive-pass",
				"1",
				"app",
				filepath.Join(base, "source"),
				"",
				"",
				"",
				"",
				"",
				"4",
				"4",
			}, "\n")
			var out, errOut bytes.Buffer
			application := New("test", strings.NewReader(input), &out, &errOut, true)
			application.ConfigPath = configPath
			if code := application.Run([]string{"--config=" + section}); code != 0 {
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
			if cfg.Upload.PartSizeMiB != 256 || cfg.Upload.Concurrency != 4 || cfg.Upload.Retries != 3 {
				t.Fatalf("upload defaults were not persisted: %+v", cfg.Upload)
			}
			if len(cfg.Profiles) != 1 || cfg.Profiles[0].Name != "app" || cfg.Profiles[0].RemoteDir != "/app" {
				t.Fatalf("profiles = %+v", cfg.Profiles)
			}
			if !reflect.DeepEqual(cfg.Profiles[0].SourceDirs, []string{filepath.Join(base, "source")}) {
				t.Fatalf("source dirs = %#v", cfg.Profiles[0].SourceDirs)
			}
			if cfg.Profiles[0].RestoreMode != config.RestoreAsk {
				t.Fatalf("profile restore mode = %q, want ask", cfg.Profiles[0].RestoreMode)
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
		})
	}
}

func TestPromptProfileCollectsSourceDirsAndProfileRestoreMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name               string
		current            config.Profile
		input              string
		wantDirs           []string
		wantRestore        string
		wantMultipart      bool
		wantRestoreDefault string
	}{
		{
			name:               "new profile asks by default",
			input:              "app\n/srv/app\n/etc/app\n\n\n\n\n\n4\n",
			wantDirs:           []string{"/srv/app", "/etc/app"},
			wantRestore:        config.RestoreAsk,
			wantRestoreDefault: "4",
		},
		{
			name:               "new profile stores merge choice",
			input:              "app\n/srv/app\n\n\n\ny\n2\n4\n",
			wantDirs:           []string{"/srv/app"},
			wantRestore:        config.RestoreMerge,
			wantMultipart:      true,
			wantRestoreDefault: "4",
		},
		{
			name: "editing replace profile defaults to replace",
			current: config.Profile{
				Name: "app", SourceDirs: []string{"/srv/app", "/etc/app"},
				RestoreMode: config.RestoreReplace, RemoteDir: "/app", Password: "secret",
			},
			input:              "\n\n\n\n\n\n4\n",
			wantDirs:           []string{"/srv/app", "/etc/app"},
			wantRestore:        config.RestoreReplace,
			wantRestoreDefault: "1",
		},
		{
			name: "editing merge profile defaults to merge",
			current: config.Profile{
				Name: "app", SourceDirs: []string{"/srv/app", "/etc/app"},
				RestoreMode: config.RestoreMerge, RemoteDir: "/app",
			},
			input:              "\n\n\n\n\n\n4\n",
			wantDirs:           []string{"/srv/app", "/etc/app"},
			wantRestore:        config.RestoreMerge,
			wantRestoreDefault: "2",
		},
		{
			name: "editing ask profile defaults to ask",
			current: config.Profile{
				Name: "app", SourceDirs: []string{"/srv/app", "/etc/app"},
				RestoreMode: config.RestoreAsk, RemoteDir: "/app",
			},
			input:              "\n\n\n\n\n\n4\n",
			wantDirs:           []string{"/srv/app", "/etc/app"},
			wantRestore:        config.RestoreAsk,
			wantRestoreDefault: "4",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var out, errOut bytes.Buffer
			ui := newTerminal(strings.NewReader(test.input), &out, &errOut, true)
			application := &App{terminal: ui}
			profile, err := application.promptProfile(config.LanguageChinese, test.current)
			if err != nil {
				t.Fatalf("promptProfile() error = %v\noutput = %q\nstderr = %q", err, out.String(), errOut.String())
			}
			if !reflect.DeepEqual(profile.SourceDirs, test.wantDirs) {
				t.Fatalf("SourceDirs = %#v, want %#v", profile.SourceDirs, test.wantDirs)
			}
			if profile.RestoreMode != test.wantRestore {
				t.Fatalf("RestoreMode = %q, want %q", profile.RestoreMode, test.wantRestore)
			}
			if profile.MultipartUpload != test.wantMultipart {
				t.Fatalf("MultipartUpload = %v, want %v", profile.MultipartUpload, test.wantMultipart)
			}
			if !strings.Contains(out.String(), "该备份项恢复方式：1. 完整替换  2. 合并覆盖  3. 本地优先  4. 每次询问") {
				t.Fatalf("restore mode choices = %q", out.String())
			}
			if !strings.Contains(out.String(), "恢复方式 ["+test.wantRestoreDefault+"]:") {
				t.Fatalf("restore mode default = %q", out.String())
			}
			if strings.Contains(out.String(), "是否每次询问恢复模式") {
				t.Fatalf("standalone restore mode question is still present: %q", out.String())
			}
		})
	}
}

func TestDeleteProfileRequiresExactY(t *testing.T) {
	t.Parallel()
	for _, answer := range []string{"", "n"} {
		answer := answer
		t.Run("answer "+answer, func(t *testing.T) {
			t.Parallel()
			cfg := config.Defaults()
			cfg.Profiles = []config.Profile{
				{Name: "first", SourceDirs: []string{"/srv/first"}, RemoteDir: "/first"},
				{Name: "second", SourceDirs: []string{"/srv/second"}, RemoteDir: "/second"},
			}
			var out, errOut bytes.Buffer
			application := &App{terminal: newTerminal(
				strings.NewReader("3\n1\n"+answer+"\n4\n"), &out, &errOut, true,
			)}
			if err := application.editProfiles(&cfg); err != nil {
				t.Fatal(err)
			}
			if len(cfg.Profiles) != 2 {
				t.Fatalf("profiles after answer %q = %+v", answer, cfg.Profiles)
			}
			if !strings.Contains(out.String(), "first") ||
				!strings.Contains(out.String(), "[y/N]") {
				t.Fatalf("delete confirmation output = %q", out.String())
			}
		})
	}

	cfg := config.Defaults()
	cfg.Profiles = []config.Profile{
		{Name: "first", SourceDirs: []string{"/srv/first"}, RemoteDir: "/first"},
		{Name: "second", SourceDirs: []string{"/srv/second"}, RemoteDir: "/second"},
	}
	application := &App{terminal: newTerminal(
		strings.NewReader("3\n1\ny\n4\n"), io.Discard, io.Discard, true,
	)}
	if err := application.editProfiles(&cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Profiles) != 1 || cfg.Profiles[0].Name != "second" {
		t.Fatalf("profiles after y = %+v", cfg.Profiles)
	}
}

func TestRestoreOverrideManagerAddsAndNormalizesRule(t *testing.T) {
	t.Parallel()
	var out, errOut bytes.Buffer
	application := &App{terminal: newTerminal(
		strings.NewReader("1\n/srv/app/./config\n\n4\n"),
		&out, &errOut, true,
	)}
	rules, err := application.promptRestoreOverrides(config.LanguageEnglish, []string{"/srv/app"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []config.RestoreOverride{{Path: "/srv/app/config", Mode: config.RestoreKeep}}
	if !reflect.DeepEqual(rules, want) {
		t.Fatalf("rules = %+v, want %+v; output = %q", rules, want, out.String())
	}
}

type appDAV struct {
	server        *httptest.Server
	mu            sync.Mutex
	files         map[string][]byte
	fileSizes     map[string]int64
	dirs          map[string]struct{}
	failParts     map[string]int
	failDownloads map[string]int
}

func newAppDAV(t *testing.T) *appDAV {
	t.Helper()
	dav := &appDAV{
		files:         make(map[string][]byte),
		fileSizes:     make(map[string]int64),
		dirs:          map[string]struct{}{"/dav/": {}, "/dav/backup/": {}},
		failParts:     make(map[string]int),
		failDownloads: make(map[string]int),
	}
	dav.server = httptest.NewServer(http.HandlerFunc(dav.serveHTTP))
	return dav
}

func (d *appDAV) Close() { d.server.Close() }
func (d *appDAV) URL() string {
	return d.server.URL + "/dav"
}

func (d *appDAV) hasFile(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.files[name]
	return ok
}

func (d *appDAV) failPart(name string, failures int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failParts[name] = failures
}

func (d *appDAV) failDownload(name string, failures int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failDownloads[name] = failures
}

func (d *appDAV) addArchive(name string, size int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	category := "/dav/backup/app/"
	archivePath := category + name
	d.dirs[category] = struct{}{}
	d.files[archivePath] = []byte("archive")
	d.fileSizes[archivePath] = size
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
		d.mu.Lock()
		base := filepath.Base(r.URL.Path)
		if d.failParts[base] > 0 {
			d.failParts[base]--
			d.mu.Unlock()
			http.Error(w, "injected part failure", http.StatusInternalServerError)
			return
		}
		d.mu.Unlock()
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		d.mu.Lock()
		d.files[r.URL.Path] = data
		d.fileSizes[r.URL.Path] = int64(len(data))
		d.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	case http.MethodGet:
		d.mu.Lock()
		base := filepath.Base(r.URL.Path)
		if d.failDownloads[base] > 0 {
			d.failDownloads[base]--
			d.mu.Unlock()
			http.Error(w, "injected download failure", http.StatusInternalServerError)
			return
		}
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
		delete(d.fileSizes, r.URL.Path)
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
		size := d.fileSizes[name]
		if size == 0 {
			size = int64(len(d.files[name]))
		}
		children = append(children, appDAVChild{name: name, isDir: isDir, size: size})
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
	d.fileSizes[destination.Path] = d.fileSizes[r.URL.Path]
	delete(d.files, r.URL.Path)
	delete(d.fileSizes, r.URL.Path)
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

func removeTopLevelLanguage(t *testing.T, configPath string) {
	t.Helper()
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte("language: zh-CN\n"), nil, 1)
	data = bytes.Replace(data, []byte("language: en-US\n"), nil, 1)
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatal(err)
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
