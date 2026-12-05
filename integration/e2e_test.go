package integration_test

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/SpiralTower/cnb-sync/internal/config"
	"github.com/SpiralTower/cnb-sync/internal/testutil"
)

func TestBinaryUploadListAndRestore(t *testing.T) {
	base := t.TempDir()
	projectRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(base, "cnb-sync")
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	build := exec.Command("go", "build", "-trimpath", "-ldflags=-X=main.configPath="+configPath, "-o", binary, "./cmd/cnb-sync")
	build.Dir = projectRoot
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build binary: %v\n%s", err, output)
	}

	server := testutil.NewDAVServer()
	defer server.Close()
	source := filepath.Join(base, "source", "app")
	secondarySource := filepath.Join(base, "source", "config")
	mustMkdir(t, filepath.Join(source, "nested"), 0o750)
	mustMkdir(t, secondarySource, 0o700)
	writeFile(t, filepath.Join(source, "current.txt"), []byte("current"), 0o640)
	writeFile(t, filepath.Join(source, ".hidden"), []byte("hidden"), 0o600)
	writeFile(t, filepath.Join(source, "nested", "run.sh"), []byte("#!/bin/sh\n"), 0o751)
	if err := os.Symlink("../current.txt", filepath.Join(source, "nested", "link")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(secondarySource, "settings.conf"), []byte("enabled=true\n"), 0o600)
	before := snapshot(t, source)
	beforeSecondary := snapshot(t, secondarySource)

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
		SourceDirs: []string{source, secondarySource},
		RemoteDir:  "/app",
	}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	runBinary := func(args ...string) string {
		t.Helper()
		command := exec.Command(binary, args...)
		command.Stdin = strings.NewReader("")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, output)
		}
		return string(output)
	}
	if output := runBinary("--version"); !strings.Contains(output, "cnb-sync") {
		t.Fatalf("version output = %q", output)
	}
	if output := runBinary("--upload", "app", "--yes"); !strings.Contains(output, "Upload complete") {
		t.Fatalf("upload output = %q", output)
	}
	if files := server.Files(); len(files) != 1 || !strings.HasSuffix(files[0], ".tar.gz.age") {
		t.Fatalf("remote files = %v", files)
	}
	if output := runBinary("--list", "app"); !strings.Contains(output, ".tar.gz.age") {
		t.Fatalf("list output = %q", output)
	}

	writeFile(t, filepath.Join(source, "current.txt"), []byte("changed"), 0o600)
	writeFile(t, filepath.Join(source, "extra.txt"), []byte("extra"), 0o600)
	writeFile(t, filepath.Join(secondarySource, "extra.conf"), []byte("extra"), 0o600)
	writeFile(t, filepath.Join(secondarySource, "settings.conf"), []byte("changed"), 0o600)
	if err := os.Remove(filepath.Join(source, "nested", "run.sh")); err != nil {
		t.Fatal(err)
	}
	if output := runBinary("--download", "app", "--yes"); !strings.Contains(output, "Restore complete") {
		t.Fatalf("download output = %q", output)
	}
	after := snapshot(t, source)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("restored tree differs\nbefore: %#v\nafter:  %#v", before, after)
	}
	if afterSecondary := snapshot(t, secondarySource); !reflect.DeepEqual(beforeSecondary, afterSecondary) {
		t.Fatalf("restored secondary tree differs\nbefore: %#v\nafter:  %#v", beforeSecondary, afterSecondary)
	}

	writeFile(t, filepath.Join(source, "current.txt"), []byte("changed again"), 0o600)
	writeFile(t, filepath.Join(source, "merge-only.txt"), []byte("keep"), 0o600)
	writeFile(t, filepath.Join(secondarySource, "settings.conf"), []byte("changed again"), 0o600)
	writeFile(t, filepath.Join(secondarySource, "merge-only.conf"), []byte("keep"), 0o600)
	output := runBinary("--download", "app", "--merge", "--yes")
	if !strings.Contains(output, "overwrite current.txt") || !strings.Contains(output, "merge nested") {
		t.Fatalf("merge output = %q", output)
	}
	readFileEqual(t, filepath.Join(source, "current.txt"), []byte("current"))
	readFileEqual(t, filepath.Join(source, "merge-only.txt"), []byte("keep"))
	readFileEqual(t, filepath.Join(secondarySource, "settings.conf"), []byte("enabled=true\n"))
	readFileEqual(t, filepath.Join(secondarySource, "merge-only.conf"), []byte("keep"))
}

func TestBinaryMultipartUploadListAndRestore(t *testing.T) {
	base := t.TempDir()
	projectRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(base, "cnb-sync")
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	build := exec.Command("go", "build", "-trimpath", "-ldflags=-X=main.configPath="+configPath, "-o", binary, "./cmd/cnb-sync")
	build.Dir = projectRoot
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build binary: %v\n%s", err, output)
	}

	server := testutil.NewDAVServer()
	defer server.Close()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, 0o750)
	content := make([]byte, 1280*1024)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(source, "payload.bin"), content, 0o640)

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
	cfg.Upload = config.UploadConfig{PartSizeMiB: 1, Concurrency: 2, Retries: 1}
	cfg.Profiles = []config.Profile{{
		Name: "app", SourceDirs: []string{source}, RemoteDir: "/app", MultipartUpload: true,
	}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	runBinary := func(args ...string) string {
		t.Helper()
		command := exec.Command(binary, args...)
		command.Stdin = strings.NewReader("")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, output)
		}
		return string(output)
	}
	if output := runBinary("--upload", "app", "--yes"); !strings.Contains(output, "Upload complete") {
		t.Fatalf("upload output = %q", output)
	}
	files := server.Files()
	if !containsSuffix(files, ".manifest.json") {
		t.Fatalf("remote files do not contain a final manifest: %v", files)
	}
	if containsSuffix(files, ".tar.gz.age") {
		t.Fatalf("multipart upload also created a single-file archive: %v", files)
	}
	if output := runBinary("--list", "app"); !strings.Contains(output, ".tar.gz.age") {
		t.Fatalf("list output = %q", output)
	}

	writeFile(t, filepath.Join(source, "payload.bin"), []byte("changed"), 0o600)
	writeFile(t, filepath.Join(source, "extra.txt"), []byte("extra"), 0o600)
	if output := runBinary("--download", "app", "--yes"); !strings.Contains(output, "Restore complete") {
		t.Fatalf("download output = %q", output)
	}
	readFileEqual(t, filepath.Join(source, "payload.bin"), content)
	if _, err := os.Stat(filepath.Join(source, "extra.txt")); !os.IsNotExist(err) {
		t.Fatalf("restore kept extra file: %v", err)
	}
}

func containsSuffix(values []string, suffix string) bool {
	for _, value := range values {
		if strings.HasSuffix(value, suffix) {
			return true
		}
	}
	return false
}

type snapshotEntry struct {
	path    string
	typ     os.FileMode
	mode    os.FileMode
	modTime time.Time
	size    int64
	digest  string
	link    string
}

func snapshot(t *testing.T, root string) []snapshotEntry {
	t.Helper()
	entries := make([]snapshotEntry, 0)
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
		item := snapshotEntry{
			path:    filepath.ToSlash(relative),
			typ:     info.Mode().Type(),
			mode:    info.Mode().Perm(),
			modTime: info.ModTime().UTC(),
		}
		switch {
		case info.Mode().IsRegular():
			item.size = info.Size()
			data, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			digest := sha256.Sum256(data)
			item.digest = fmt.Sprintf("%x", digest)
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(name)
			if err != nil {
				return err
			}
			item.link = target
		}
		entries = append(entries, item)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].path < entries[j].path })
	return entries
}

func mustMkdir(t *testing.T, name string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(name, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, mode); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, name string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(name, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, mode); err != nil {
		t.Fatal(err)
	}
}

func readFileEqual(t *testing.T, name string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %q, want %q", name, got, want)
	}
}
