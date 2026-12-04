package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"golang.org/x/sys/unix"
)

func TestMain(m *testing.M) {
	archiveScryptWorkFactor = 10
	os.Exit(m.Run())
}

func TestCreateExtractRoundTripPreservesTreeMetadataAndSymlinks(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	sourceRoot := filepath.Join(base, "source")
	source := filepath.Join(sourceRoot, "app")
	mustMkdir(t, filepath.Join(source, "nested"), 0o750)
	writeFile(t, filepath.Join(source, "visible.txt"), []byte("visible"), 0o640)
	writeFile(t, filepath.Join(source, ".hidden"), []byte("hidden"), 0o600)
	writeFile(t, filepath.Join(source, `literal\backslash.txt`), []byte("backslash"), 0o600)
	writeFile(t, filepath.Join(source, "nested", "run.sh"), []byte("#!/bin/sh\n"), 0o751)
	if err := os.Symlink("../visible.txt", filepath.Join(source, "nested", "link")); err != nil {
		t.Fatal(err)
	}
	symlinkTime := time.Date(2025, 4, 3, 1, 30, 0, 0, time.UTC)
	setSymlinkTime(t, filepath.Join(source, "nested", "link"), symlinkTime)
	sourceTime := time.Date(2025, 4, 3, 2, 1, 0, 0, time.UTC)
	fileTime := sourceTime.Add(2 * time.Hour)
	chmodTime(t, filepath.Join(source, "visible.txt"), fileTime)
	chmodTime(t, filepath.Join(source, ".hidden"), fileTime)
	chmodTime(t, filepath.Join(source, "nested", "run.sh"), fileTime)
	chmodTime(t, filepath.Join(source, "nested"), sourceTime)
	chmodTime(t, source, sourceTime)

	archivePath := filepath.Join(base, "archive.tar.gz.age")
	if err := CreateEncryptedArchive(source, "app", "secret", archivePath); err != nil {
		t.Fatalf("CreateEncryptedArchive() error = %v", err)
	}
	destination := filepath.Join(base, "extracted")
	mustMkdir(t, destination, 0o700)
	if err := ExtractTo(archivePath, destination, "secret"); err != nil {
		t.Fatalf("ExtractTo() error = %v", err)
	}

	readFileEqual(t, filepath.Join(destination, "visible.txt"), []byte("visible"))
	readFileEqual(t, filepath.Join(destination, ".hidden"), []byte("hidden"))
	readFileEqual(t, filepath.Join(destination, `literal\backslash.txt`), []byte("backslash"))
	readFileEqual(t, filepath.Join(destination, "nested", "run.sh"), []byte("#!/bin/sh\n"))
	assertTreeMode(t, filepath.Join(destination, "visible.txt"), 0o640)
	assertTreeMode(t, filepath.Join(destination, "nested", "run.sh"), 0o751)
	assertTreeMode(t, destination, 0o750)
	assertTreeTime(t, filepath.Join(destination, "visible.txt"), fileTime)
	assertTreeTime(t, destination, sourceTime)
	target, err := os.Readlink(filepath.Join(destination, "nested", "link"))
	if err != nil {
		t.Fatal(err)
	}
	if target != "../visible.txt" {
		t.Fatalf("symlink target = %q", target)
	}
	assertLinkTime(t, filepath.Join(destination, "nested", "link"), symlinkTime)
}

func TestCreateEncryptedArchiveRejectsReservedTransactionPaths(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		sourceName string
		nested     string
	}{
		"source root": {
			sourceName: ".cnb-sync-txn-app",
		},
		"nested path": {
			sourceName: "app",
			nested:     ".cnb-sync-txn-old",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			source := filepath.Join(base, "source", test.sourceName)
			mustMkdir(t, source, 0o755)
			if test.nested != "" {
				mustMkdir(t, filepath.Join(source, test.nested), 0o700)
			}
			archivePath := filepath.Join(base, "archive.age")
			err := CreateEncryptedArchive(source, "app", "secret", archivePath)
			if err == nil || !strings.Contains(err.Error(), "reserved transaction") {
				t.Fatalf("CreateEncryptedArchive() error = %v, want reserved transaction path error", err)
			}
			if _, statErr := os.Stat(archivePath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("archive was published despite validation error: %v", statErr)
			}
		})
	}
}

func TestRestoreFullyReplacesExistingTarget(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, 0o750)
	writeFile(t, filepath.Join(source, "current.txt"), []byte("current"), 0o640)
	archivePath := filepath.Join(base, "archive.tar.gz.age")
	if err := CreateEncryptedArchive(source, "app", "secret", archivePath); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(base, "restore", "app")
	mustMkdir(t, target, 0o755)
	writeFile(t, filepath.Join(target, "current.txt"), []byte("old"), 0o600)
	writeFile(t, filepath.Join(target, "stale.txt"), []byte("stale"), 0o600)
	if err := Restore(archivePath, target, "secret", RestoreOptions{Mode: RestoreReplace}); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	readFileEqual(t, filepath.Join(target, "current.txt"), []byte("current"))
	if _, err := os.Stat(filepath.Join(target, "stale.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale file still exists: %v", err)
	}
	assertTreeMode(t, filepath.Join(target, "current.txt"), 0o640)
}

func TestRestoreCreatesMissingTarget(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, 0o755)
	writeFile(t, filepath.Join(source, "file"), []byte("data"), 0o644)
	archivePath := filepath.Join(base, "archive.tar.gz.age")
	if err := CreateEncryptedArchive(source, "app", "secret", archivePath); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "new", "parent", "app")
	if err := Restore(archivePath, target, "secret", RestoreOptions{Mode: RestoreReplace}); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	readFileEqual(t, filepath.Join(target, "file"), []byte("data"))
}

func TestRestoreWrongPasswordAndCorruptArchiveLeaveTargetUntouched(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, 0o755)
	writeFile(t, filepath.Join(source, "file"), []byte("data"), 0o644)
	archivePath := filepath.Join(base, "archive.tar.gz.age")
	if err := CreateEncryptedArchive(source, "app", "secret", archivePath); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "target")
	mustMkdir(t, target, 0o755)
	writeFile(t, filepath.Join(target, "sentinel"), []byte("keep"), 0o644)

	if err := Restore(archivePath, target, "wrong", RestoreOptions{Mode: RestoreReplace}); err == nil {
		t.Fatal("Restore() accepted wrong password")
	}
	readFileEqual(t, filepath.Join(target, "sentinel"), []byte("keep"))

	corrupt := filepath.Join(base, "corrupt.age")
	writeFile(t, corrupt, []byte("not an age archive"), 0o600)
	if err := Restore(corrupt, target, "secret", RestoreOptions{Mode: RestoreReplace}); err == nil {
		t.Fatal("Restore() accepted corrupt archive")
	}
	readFileEqual(t, filepath.Join(target, "sentinel"), []byte("keep"))
}

func TestExtractRejectsUnsafeArchives(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		headers []tar.Header
		body    []byte
	}{
		"absolute path": {
			headers: []tar.Header{{Name: "/app/file", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}},
			body:    []byte("x"),
		},
		"path traversal": {
			headers: []tar.Header{{Name: "app/../../escape", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}},
			body:    []byte("x"),
		},
		"root is file": {
			headers: []tar.Header{{Name: "app", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}},
			body:    []byte("x"),
		},
		"multiple roots": {
			headers: []tar.Header{
				{Name: "app/", Typeflag: tar.TypeDir, Mode: 0o755},
				{Name: "other/file", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1},
			},
			body: []byte("x"),
		},
		"absolute symlink": {
			headers: []tar.Header{
				{Name: "app/", Typeflag: tar.TypeDir, Mode: 0o755},
				{Name: "app/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
			},
		},
		"escaping symlink": {
			headers: []tar.Header{
				{Name: "app/", Typeflag: tar.TypeDir, Mode: 0o755},
				{Name: "app/link", Typeflag: tar.TypeSymlink, Linkname: "../../outside"},
			},
		},
		"unsupported type": {
			headers: []tar.Header{
				{Name: "app/", Typeflag: tar.TypeDir, Mode: 0o755},
				{Name: "app/pipe", Typeflag: tar.TypeFifo},
			},
		},
		"path below symlink": {
			headers: []tar.Header{
				{Name: "app/", Typeflag: tar.TypeDir, Mode: 0o755},
				{Name: "app/link", Typeflag: tar.TypeSymlink, Linkname: "."},
				{Name: "app/link/file", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1},
			},
			body: []byte("x"),
		},
		"duplicate path": {
			headers: []tar.Header{
				{Name: "app/", Typeflag: tar.TypeDir, Mode: 0o755},
				{Name: "app/file", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1},
				{Name: "app/file", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1},
			},
			body: []byte("xx"),
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			archive := filepath.Join(base, "unsafe.age")
			writeTestArchive(t, archive, "secret", test.headers, test.body)
			destination := filepath.Join(base, "out")
			mustMkdir(t, destination, 0o700)
			if err := ExtractTo(archive, destination, "secret"); err == nil {
				t.Fatal("ExtractTo() accepted unsafe archive")
			}
		})
	}
}

func setSymlinkTime(t *testing.T, path string, at time.Time) {
	t.Helper()
	timestamp := unix.NsecToTimespec(at.UnixNano())
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{timestamp, timestamp}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
}

func TestSwapDirectoryRollsBackWhenCandidateMoveFails(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	target := filepath.Join(base, "target")
	candidate := filepath.Join(base, "candidate")
	mustMkdir(t, target, 0o755)
	writeFile(t, filepath.Join(target, "sentinel"), []byte("keep"), 0o644)
	mustMkdir(t, candidate, 0o755)
	writeFile(t, filepath.Join(candidate, "new"), []byte("new"), 0o644)

	ops := &failCandidateRename{candidate: candidate}
	if err := swapDirectory(candidate, target, ops); err == nil {
		t.Fatal("swapDirectory() succeeded, want error")
	}
	readFileEqual(t, filepath.Join(target, "sentinel"), []byte("keep"))
	if _, err := os.Stat(filepath.Join(target, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("new tree exists after rollback: %v", err)
	}
	readFileEqual(t, filepath.Join(candidate, "new"), []byte("new"))
}

func TestArchiveNameUTCAndParsing(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 3, 4, 5, 6, 0, time.FixedZone("offset", 8*60*60))
	name := ArchiveName("app_1", at)
	if name != "app_1_20261202T200506Z.tar.gz.age" {
		t.Fatalf("ArchiveName() = %q", name)
	}
	parsed, ok := ParseArchiveName("app_1", name)
	if !ok || !parsed.Equal(at) {
		t.Fatalf("ParseArchiveName() = %v, %v", parsed, ok)
	}
	if _, ok := ParseArchiveName("other", name); ok {
		t.Fatal("ParseArchiveName() accepted wrong profile")
	}
}

type failCandidateRename struct {
	candidate string
	failed    bool
}

func (f *failCandidateRename) Lstat(name string) (os.FileInfo, error) {
	return os.Lstat(name)
}

func (f *failCandidateRename) Rename(oldpath, newpath string) error {
	if oldpath == f.candidate && !f.failed {
		f.failed = true
		return errors.New("injected rename failure")
	}
	return os.Rename(oldpath, newpath)
}

func (f *failCandidateRename) RemoveAll(name string) error {
	return os.RemoveAll(name)
}

func writeTestArchive(t *testing.T, path, password string, headers []tar.Header, body []byte) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	recipient, err := age.NewScryptRecipient(password)
	if err != nil {
		t.Fatal(err)
	}
	recipient.SetWorkFactor(archiveScryptWorkFactor)
	ageWriter, err := age.Encrypt(file, recipient)
	if err != nil {
		t.Fatal(err)
	}
	gzipWriter := gzip.NewWriter(ageWriter)
	tarWriter := tar.NewWriter(gzipWriter)
	bodyReader := bytes.NewReader(body)
	for _, header := range headers {
		copy := header
		if err := tarWriter.WriteHeader(&copy); err != nil {
			t.Fatal(err)
		}
		if copy.Size > 0 {
			if _, err := io.CopyN(tarWriter, bodyReader, copy.Size); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ageWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func mustMkdir(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(path, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func readFileEqual(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s = %q, want %q", path, got, want)
	}
}

func assertTreeMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want.Perm() {
		t.Fatalf("%s mode = %o, want %o", path, got, want.Perm())
	}
}

func assertTreeTime(t *testing.T, path string, want time.Time) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.ModTime().UTC(); !got.Equal(want.UTC()) {
		t.Fatalf("%s mtime = %v, want %v", path, got, want.UTC())
	}
}

func assertLinkTime(t *testing.T, path string, want time.Time) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.ModTime().UTC(); !got.Equal(want.UTC()) {
		t.Fatalf("%s symlink mtime = %v, want %v", path, got, want.UTC())
	}
}

func chmodTime(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}
