package backup

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestAbsoluteEscapingAndDanglingSymlinksRoundTrip(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, 0o755)
	outside := filepath.Join(base, "outside.txt")
	writeFile(t, outside, []byte("outside"), 0o600)
	links := map[string]string{
		"absolute":   outside,
		"escaping":   "../../outside.txt",
		"dangling":   filepath.Join(base, "missing", "target"),
		"self-cycle": "self-cycle",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(source, name)); err != nil {
			t.Fatal(err)
		}
	}

	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{source}, archivePath)); err != nil {
		t.Fatal(err)
	}
	extracted := filepath.Join(base, "extracted")
	mustMkdir(t, extracted, 0o700)
	if err := ExtractTo(archivePath, extracted, "secret"); err != nil {
		t.Fatal(err)
	}
	extractedTree := filepath.Join(extracted, "sources", "0000")
	assertLinkTargets(t, extractedTree, links)
	readFileEqual(t, outside, []byte("outside"))

	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	if err := Restore(archivePath, []string{source}, "secret", RestoreOptions{Mode: RestoreReplace}); err != nil {
		t.Fatal(err)
	}
	assertLinkTargets(t, source, links)
	readFileEqual(t, outside, []byte("outside"))

	for name := range links {
		if err := os.Remove(filepath.Join(source, name)); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(source, "extra"), []byte("keep"), 0o600)
	if err := Restore(archivePath, []string{source}, "secret", RestoreOptions{Mode: RestoreMerge}); err != nil {
		t.Fatal(err)
	}
	assertLinkTargets(t, source, links)
	readFileEqual(t, filepath.Join(source, "extra"), []byte("keep"))
	readFileEqual(t, outside, []byte("outside"))
}

func TestExtractRejectsPathBelowArchivedSymlink(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	mustMkdir(t, outside, 0o755)
	writeFile(t, filepath.Join(outside, "sentinel"), []byte("keep"), 0o600)
	archivePath := filepath.Join(base, "crafted.age")
	writeTestArchive(t, archivePath, "secret", []tar.Header{
		{Name: "app/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: os.Geteuid(), Gid: os.Getegid()},
		{Name: "app/link", Typeflag: tar.TypeSymlink, Linkname: outside, Mode: 0o777, Uid: os.Geteuid(), Gid: os.Getegid()},
		{Name: "app/link/file", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1, Uid: os.Geteuid(), Gid: os.Getegid()},
	}, []byte("x"))
	destination := filepath.Join(base, "destination")
	mustMkdir(t, destination, 0o700)
	err := ExtractTo(archivePath, destination, "secret")
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("ExtractTo() error = %v, want symlink traversal error", err)
	}
	readFileEqual(t, filepath.Join(outside, "sentinel"), []byte("keep"))
	if _, err := os.Lstat(filepath.Join(outside, "file")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("archive wrote through symlink: %v", err)
	}
}

func TestRestoreRejectsArchivePathBelowSymlinkBeforeChangingTarget(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	target := filepath.Join(base, "target")
	mustMkdir(t, target, 0o755)
	writeFile(t, filepath.Join(target, "sentinel"), []byte("keep"), 0o600)
	outside := filepath.Join(base, "outside")
	mustMkdir(t, outside, 0o755)
	manifest := []byte("version: 1\nprofile: app\nsource_dirs:\n  - " + target + "\n")
	archivePath := filepath.Join(base, "crafted.age")
	writeCustomTestArchive(t, archivePath, "secret", func(output io.Writer) error {
		writer := newStreamTarWriter(output)
		uid, gid := os.Geteuid(), os.Getegid()
		if err := writer.WriteHeader(&tar.Header{Name: "archive/", Typeflag: tar.TypeDir, Mode: 0o700, Uid: uid, Gid: gid}); err != nil {
			return err
		}
		if err := writer.WriteHeader(&tar.Header{
			Name: "archive/manifest.yaml", Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(manifest)), Uid: uid, Gid: gid,
		}); err != nil {
			return err
		}
		if _, err := writer.Write(manifest); err != nil {
			return err
		}
		if err := writer.WriteHeader(&tar.Header{Name: "archive/sources/", Typeflag: tar.TypeDir, Mode: 0o700, Uid: uid, Gid: gid}); err != nil {
			return err
		}
		if err := writer.WriteHeader(&tar.Header{Name: "archive/sources/0000/", Typeflag: tar.TypeDir, Mode: 0o700, Uid: uid, Gid: gid}); err != nil {
			return err
		}
		if err := writer.WriteHeader(&tar.Header{
			Name: "archive/sources/0000/link", Typeflag: tar.TypeSymlink, Linkname: outside, Mode: 0o777, Uid: uid, Gid: gid,
		}); err != nil {
			return err
		}
		if err := writer.WriteHeader(&tar.Header{
			Name: "archive/sources/0000/link/file", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1, Uid: uid, Gid: gid,
		}); err != nil {
			return err
		}
		if _, err := writer.Write([]byte("x")); err != nil {
			return err
		}
		return writer.Close()
	})
	err := Restore(archivePath, []string{target}, "secret", RestoreOptions{Mode: RestoreReplace})
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("Restore() error = %v, want symlink traversal error", err)
	}
	readFileEqual(t, filepath.Join(target, "sentinel"), []byte("keep"))
	if _, err := os.Lstat(filepath.Join(outside, "file")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restore wrote through archived symlink: %v", err)
	}
}

func TestExtractRejectsUnseenHardlinkAndUnknownEntry(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	tests := []struct {
		name    string
		headers []tar.Header
	}{
		{
			name: "unseen hardlink",
			headers: []tar.Header{
				{Name: "app/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: os.Geteuid(), Gid: os.Getegid()},
				{Name: "app/link", Typeflag: tar.TypeLink, Linkname: "app/missing", Mode: 0o600, Uid: os.Geteuid(), Gid: os.Getegid()},
			},
		},
		{
			name: "absolute hardlink",
			headers: []tar.Header{
				{Name: "app/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: os.Geteuid(), Gid: os.Getegid()},
				{Name: "app/file", Typeflag: tar.TypeReg, Mode: 0o600, Uid: os.Geteuid(), Gid: os.Getegid()},
				{Name: "app/link", Typeflag: tar.TypeLink, Linkname: "/app/file", Mode: 0o600, Uid: os.Geteuid(), Gid: os.Getegid()},
			},
		},
		{
			name: "escaping hardlink",
			headers: []tar.Header{
				{Name: "app/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: os.Geteuid(), Gid: os.Getegid()},
				{Name: "app/file", Typeflag: tar.TypeReg, Mode: 0o600, Uid: os.Geteuid(), Gid: os.Getegid()},
				{Name: "app/link", Typeflag: tar.TypeLink, Linkname: "app/../../outside", Mode: 0o600, Uid: os.Geteuid(), Gid: os.Getegid()},
			},
		},
		{
			name: "unknown entry",
			headers: []tar.Header{
				{Name: "app/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: os.Geteuid(), Gid: os.Getegid()},
				{Name: "app/cont", Typeflag: tar.TypeCont, Uid: os.Geteuid(), Gid: os.Getegid()},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			archivePath := filepath.Join(base, strings.ReplaceAll(test.name, " ", "-")+".age")
			writeTestArchive(t, archivePath, "secret", test.headers, nil)
			destination := filepath.Join(base, strings.ReplaceAll(test.name, " ", "-"))
			mustMkdir(t, destination, 0o700)
			if err := ExtractTo(archivePath, destination, "secret"); err == nil {
				t.Fatal("ExtractTo() accepted invalid archive")
			}
		})
	}
}

func TestHardlinksSurviveReplaceMergeAndMountPointRestore(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	first := filepath.Join(base, "source", "first")
	second := filepath.Join(base, "source", "second")
	mustMkdir(t, first, 0o755)
	mustMkdir(t, second, 0o755)
	firstFile := filepath.Join(first, "shared")
	secondFile := filepath.Join(second, "shared")
	writeFile(t, firstFile, []byte("shared"), 0o640)
	if err := os.Link(firstFile, secondFile); err != nil {
		t.Fatal(err)
	}
	hardlinkXattr := false
	if err := unix.Setxattr(firstFile, "user.hardlink", []byte("preserved"), 0); err == nil {
		hardlinkXattr = true
	} else if !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EOPNOTSUPP) {
		t.Fatal(err)
	}
	hardlinkAtime := time.Date(2025, 6, 7, 8, 9, 10, 123456789, time.UTC)
	setFileTimes(t, firstFile, hardlinkAtime, hardlinkAtime.Add(time.Hour))
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{first, second}, archivePath)); err != nil {
		t.Fatal(err)
	}

	modes := []struct {
		name   string
		mode   RestoreMode
		mounts map[string]struct{}
	}{
		{name: "replace", mode: RestoreReplace},
		{name: "merge", mode: RestoreMerge},
		{name: "mount", mode: RestoreReplace, mounts: map[string]struct{}{first: {}, second: {}}},
	}
	for _, test := range modes {
		t.Run(test.name, func(t *testing.T) {
			writeFile(t, firstFile, []byte("changed-first"), 0o600)
			writeFile(t, secondFile, []byte("changed-second"), 0o600)
			if err := Restore(archivePath, []string{first, second}, "secret", RestoreOptions{
				Mode:   test.mode,
				mounts: test.mounts,
			}); err != nil {
				t.Fatal(err)
			}
			firstInfo, err := os.Stat(firstFile)
			if err != nil {
				t.Fatal(err)
			}
			secondInfo, err := os.Stat(secondFile)
			if err != nil {
				t.Fatal(err)
			}
			if !os.SameFile(firstInfo, secondInfo) {
				t.Fatal("restored cross-source files are not hard links")
			}
			firstStat := statFile(t, firstFile)
			secondStat := statFile(t, secondFile)
			if !timespecTime(firstStat.Atim).Equal(hardlinkAtime) || !timespecTime(secondStat.Atim).Equal(hardlinkAtime) {
				t.Fatalf("hard link atimes = %v, %v; want %v", timespecTime(firstStat.Atim), timespecTime(secondStat.Atim), hardlinkAtime)
			}
			if hardlinkXattr {
				size, err := unix.Getxattr(secondFile, "user.hardlink", nil)
				if err != nil {
					t.Fatal(err)
				}
				value := make([]byte, size)
				size, err = unix.Getxattr(secondFile, "user.hardlink", value)
				if err != nil {
					t.Fatal(err)
				}
				if string(value[:size]) != "preserved" {
					t.Fatalf("hardlink xattr = %q", value[:size])
				}
			}
			readFileEqual(t, firstFile, []byte("shared"))
		})
	}
}

func TestSocketIsSkippedWithWarning(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, 0o755)
	socketPath := filepath.Join(source, "control.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	writeFile(t, filepath.Join(source, "file"), []byte("data"), 0o600)

	var warnings []string
	options := testArchiveOptions([]string{source}, filepath.Join(base, "archive.age"))
	options.OnWarning = func(path string) {
		warnings = append(warnings, path)
	}
	if err := CreateEncryptedArchive(options); err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || warnings[0] != socketPath {
		t.Fatalf("warnings = %v, want [%s]", warnings, socketPath)
	}
	destination := filepath.Join(base, "extracted")
	mustMkdir(t, destination, 0o700)
	if err := ExtractTo(options.Destination, destination, "secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(destination, "sources", "0000", "control.sock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket was archived: %v", err)
	}
	readFileEqual(t, filepath.Join(destination, "sources", "0000", "file"), []byte("data"))
}

func TestSparseFileRoundTripPreservesHoles(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, 0o755)
	sparsePath := filepath.Join(source, "sparse.bin")
	file, err := os.OpenFile(sparsePath, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	const logicalSize = int64(8 << 20)
	if _, err := file.WriteAt([]byte("HEAD"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("MIDDLE"), 2<<20); err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("TAIL"), logicalSize-4); err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(logicalSize); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(source, "z-after-sparse"), []byte("after"), 0o600)
	before, err := probeFileExtents(sparsePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.holes) == 0 {
		t.Skip("filesystem does not expose sparse holes through SEEK_HOLE")
	}

	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{source}, archivePath)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	if err := Restore(archivePath, []string{source}, "secret", RestoreOptions{Mode: RestoreReplace}); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(source, "sparse.bin")
	if err := assertSparseContent(restored, logicalSize); err != nil {
		t.Fatal(err)
	}
	after, err := probeFileExtents(restored)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.holes) == 0 {
		t.Fatal("restored sparse file was densified")
	}
	if after.dataStart(1<<20) < 2<<20 {
		t.Fatalf("data starts at %d, want the first hole to remain", after.dataStart(1<<20))
	}
	readFileEqual(t, filepath.Join(source, "z-after-sparse"), []byte("after"))
}

func TestSparseFileRoundTripAfterUnalignedEntry(t *testing.T) {
	t.Parallel()
	modes := []RestoreMode{RestoreReplace, RestoreMerge}
	for _, mode := range modes {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			source := filepath.Join(base, "source", "app")
			mustMkdir(t, source, 0o755)
			writeFile(t, filepath.Join(source, "a-regular"), []byte("12345"), 0o600)
			sparsePath := filepath.Join(source, "b-sparse")
			file, err := os.OpenFile(sparsePath, os.O_CREATE|os.O_RDWR, 0o640)
			if err != nil {
				t.Fatal(err)
			}
			const logicalSize = int64((4 << 20) + 4)
			if _, err := file.WriteAt([]byte("HEAD"), 0); err != nil {
				t.Fatal(err)
			}
			if _, err := file.WriteAt([]byte("TAIL"), logicalSize-4); err != nil {
				t.Fatal(err)
			}
			if err := file.Truncate(logicalSize); err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
			before, err := probeFileExtents(sparsePath)
			if err != nil {
				t.Fatal(err)
			}
			if len(before.holes) == 0 {
				t.Skip("filesystem does not expose sparse holes through SEEK_HOLE")
			}

			archivePath := filepath.Join(base, "archive.age")
			if err := CreateEncryptedArchive(testArchiveOptions([]string{source}, archivePath)); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(source); err != nil {
				t.Fatal(err)
			}
			if mode == RestoreMerge {
				mustMkdir(t, source, 0o755)
				writeFile(t, filepath.Join(source, "keep"), []byte("keep"), 0o600)
			}
			if err := Restore(archivePath, []string{source}, "secret", RestoreOptions{Mode: mode}); err != nil {
				t.Fatal(err)
			}
			readFileEqual(t, filepath.Join(source, "a-regular"), []byte("12345"))
			if err := assertSparseContent(filepath.Join(source, "b-sparse"), logicalSize); err != nil {
				t.Fatal(err)
			}
			probe, err := probeFileExtents(filepath.Join(source, "b-sparse"))
			if err != nil {
				t.Fatal(err)
			}
			if len(probe.holes) == 0 {
				t.Fatal("restored sparse file was densified")
			}
			if mode == RestoreMerge {
				readFileEqual(t, filepath.Join(source, "keep"), []byte("keep"))
			}
		})
	}
}

func TestMetadataAndExtendedAttributesRoundTrip(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, tarMode(0o1750))
	filePath := filepath.Join(source, "file")
	writeFile(t, filePath, []byte("data"), 0o6751)
	atime := time.Date(2025, 5, 6, 7, 8, 9, 123456789, time.UTC)
	mtime := atime.Add(2 * time.Hour)
	setFileTimes(t, filePath, atime, mtime)
	xattrs := map[string]string{
		"user.cnb-sync": "value\x00with-binary",
	}
	acl := posixACL(0o751)
	if err := unix.Setxattr(filePath, "system.posix_acl_access", acl, 0); err == nil {
		xattrs["system.posix_acl_access"] = string(acl)
	} else if !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EOPNOTSUPP) {
		t.Fatalf("set ACL xattr: %v", err)
	}
	for name, value := range xattrs {
		if err := unix.Setxattr(filePath, name, []byte(value), 0); err != nil {
			t.Fatalf("set xattr %s: %v", name, err)
		}
	}
	if err := os.Chmod(filePath, tarMode(0o6751)); err != nil {
		t.Fatal(err)
	}
	capability := fileCapability(10)
	if err := unix.Setxattr(filePath, "security.capability", capability, 0); err == nil {
		xattrs["security.capability"] = string(capability)
	} else if !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.EOPNOTSUPP) &&
		!errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EINVAL) {
		t.Fatalf("set capability xattr: %v", err)
	}
	setFileTimes(t, filePath, atime, mtime)
	if sourceStat := statFile(t, filePath); sourceStat.Mode&0o7777 != 0o6751 {
		t.Fatalf("source mode = %o, want 6751", sourceStat.Mode&0o7777)
	}
	for name := range xattrs {
		size, err := unix.Getxattr(filePath, name, nil)
		if err != nil {
			t.Fatal(err)
		}
		value := make([]byte, size)
		size, err = unix.Getxattr(filePath, name, value)
		if err != nil {
			t.Fatal(err)
		}
		xattrs[name] = string(value[:size])
	}

	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{source}, archivePath)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	if err := Restore(archivePath, []string{source}, "secret", RestoreOptions{Mode: RestoreReplace}); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(source, "file")
	stat := statFile(t, restored)
	if got, want := stat.Mode&0o7777, uint32(0o6751); got != want {
		t.Fatalf("mode = %o, want %o", got, want)
	}
	if got := timespecTime(stat.Atim); !got.Equal(atime) {
		t.Fatalf("atime = %v, want %v", got, atime)
	}
	if got := timespecTime(stat.Mtim); !got.Equal(mtime) {
		t.Fatalf("mtime = %v, want %v", got, mtime)
	}
	for name, want := range xattrs {
		got, err := unix.Getxattr(restored, name, nil)
		if err != nil {
			t.Fatalf("get xattr %s size: %v", name, err)
		}
		buffer := make([]byte, got)
		got, err = unix.Getxattr(restored, name, buffer)
		if err != nil {
			t.Fatalf("get xattr %s: %v", name, err)
		}
		if string(buffer[:got]) != want {
			t.Fatalf("xattr %s = %q, want %q", name, buffer[:got], want)
		}
	}
	if info := statDirectory(t, source); info.Mode()&os.ModeSticky == 0 {
		t.Fatal("directory sticky bit was not restored")
	}
}

func TestOwnershipRoundTripWhenPrivileged(t *testing.T) {
	t.Parallel()
	if os.Geteuid() != 0 {
		t.Skip("ownership restoration requires root")
	}
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, 0o750)
	filePath := filepath.Join(source, "owned")
	writeFile(t, filePath, []byte("owned"), 0o640)
	const uid, gid = 12345, 23456
	if err := os.Chown(source, uid, gid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(filePath, uid, gid); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{source}, archivePath)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	if err := Restore(archivePath, []string{source}, "secret", RestoreOptions{Mode: RestoreReplace}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{source, filepath.Join(source, "owned")} {
		stat := statFile(t, path)
		if stat.Uid != uid || stat.Gid != gid {
			t.Fatalf("%s owner = %d:%d, want %d:%d", path, stat.Uid, stat.Gid, uid, gid)
		}
	}
}

func TestFIFOAndDeviceHeaderRoundTrip(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, 0o755)
	if err := unix.Mkfifo(filepath.Join(source, "pipe"), 0o620); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(source, "pipe"), 0o620); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{source}, archivePath)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	if err := Restore(archivePath, []string{source}, "secret", RestoreOptions{Mode: RestoreReplace}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(source, "pipe"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeNamedPipe == 0 || info.Mode().Perm() != 0o620 {
		t.Fatalf("fifo mode = %v", info.Mode())
	}

	var stat unix.Stat_t
	stat.Rdev = unix.Mkdev(7, 11)
	header, err := archiveHeader("device", "device", &stat, tar.TypeChar, "", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if header.Devmajor != 7 || header.Devminor != 11 {
		t.Fatalf("device numbers = %d:%d, want 7:11", header.Devmajor, header.Devminor)
	}
	header, err = archiveHeader("block-device", "block-device", &stat, tar.TypeBlock, "", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if header.Devmajor != 7 || header.Devminor != 11 {
		t.Fatalf("block device numbers = %d:%d, want 7:11", header.Devmajor, header.Devminor)
	}

	devicePath := filepath.Join(source, "char-device")
	if err := unix.Mknod(devicePath, unix.S_IFCHR|0o600, int(unix.Mkdev(1, 3))); err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
			t.Log("skipping device-node creation check: CAP_MKNOD is unavailable")
			return
		}
		t.Fatal(err)
	}
	deviceArchive := filepath.Join(base, "device.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{source}, deviceArchive)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	if err := Restore(deviceArchive, []string{source}, "secret", RestoreOptions{Mode: RestoreReplace}); err != nil {
		t.Fatal(err)
	}
	deviceInfo, err := os.Lstat(filepath.Join(source, "char-device"))
	if err != nil {
		t.Fatal(err)
	}
	if deviceInfo.Mode()&os.ModeDevice == 0 || deviceInfo.Mode()&os.ModeCharDevice == 0 {
		t.Fatalf("device mode = %v", deviceInfo.Mode())
	}
}

func TestPAXSparseMapIsAccepted(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	archivePath := filepath.Join(base, "pax-sparse.age")
	body := make([]byte, 64<<10)
	copy(body, "abcde")
	copy(body[len(body)-5:], "FGHIJ")
	writeCustomTestArchive(t, archivePath, "secret", func(output io.Writer) error {
		writer := newStreamTarWriter(output)
		if err := writer.WriteHeader(&tar.Header{
			Name:     "app/",
			Typeflag: tar.TypeDir,
			Mode:     0o755,
			Uid:      os.Geteuid(),
			Gid:      os.Getegid(),
		}); err != nil {
			return err
		}
		records := map[string]string{
			"path":                 "app/sparse",
			"uid":                  fmt.Sprint(os.Geteuid()),
			"gid":                  fmt.Sprint(os.Getegid()),
			"mtime":                paxTime(time.Unix(1700000000, 0)),
			"GNU.sparse.size":      fmt.Sprint(len(body)),
			"GNU.sparse.numblocks": "2",
			"GNU.sparse.map":       fmt.Sprintf("0,5,%d,5", len(body)-5),
		}
		header := &tar.Header{
			Name:     "app/sparse",
			Typeflag: tar.TypeReg,
			Mode:     0o640,
			Size:     10,
		}
		extents := []sparseExtent{{offset: 0, length: 5}, {offset: int64(len(body) - 5), length: 5}}
		if err := writer.writeSparseEntryWithMap(header, records, extents, bytes.NewReader(body), nil); err != nil {
			return err
		}
		return writer.Close()
	})
	destination := filepath.Join(base, "extracted")
	mustMkdir(t, destination, 0o700)
	if err := ExtractTo(archivePath, destination, "secret"); err != nil {
		t.Fatal(err)
	}
	sparsePath := filepath.Join(destination, "sparse")
	if info, err := os.Stat(sparsePath); err != nil || info.Size() != int64(len(body)) {
		t.Fatalf("PAX sparse file stat = %v, %v", info, err)
	}
	data, err := os.ReadFile(sparsePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data[:5], []byte("abcde")) || !bytes.Equal(data[len(data)-5:], []byte("FGHIJ")) {
		t.Fatalf("PAX sparse content = %q", data)
	}
	probe, err := probeFileExtents(sparsePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(probe.holes) == 0 {
		t.Fatal("PAX sparse file was densified")
	}
}

func TestPAXAllHoleSparseEntryIsAccepted(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	archivePath := filepath.Join(base, "all-hole.age")
	writeCustomTestArchive(t, archivePath, "secret", func(output io.Writer) error {
		writer := newStreamTarWriter(output)
		if err := writer.WriteHeader(&tar.Header{
			Name: "app/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: os.Geteuid(), Gid: os.Getegid(),
		}); err != nil {
			return err
		}
		records := map[string]string{
			"path":                 "app/all-hole",
			"uid":                  fmt.Sprint(os.Geteuid()),
			"gid":                  fmt.Sprint(os.Getegid()),
			"mtime":                paxTime(time.Unix(1700000000, 0)),
			"GNU.sparse.size":      "65536",
			"GNU.sparse.numblocks": "0",
			"GNU.sparse.map":       "",
		}
		header := &tar.Header{Name: "app/all-hole", Typeflag: tar.TypeReg, Mode: 0o600}
		if err := writer.writeSparseEntryWithMap(header, records, nil, bytes.NewReader(nil), nil); err != nil {
			return err
		}
		return writer.Close()
	})
	destination := filepath.Join(base, "extracted")
	mustMkdir(t, destination, 0o700)
	if err := ExtractTo(archivePath, destination, "secret"); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(destination, "all-hole")
	info, err := os.Stat(restored)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 65536 {
		t.Fatalf("all-hole size = %d, want 65536", info.Size())
	}
	probe, err := probeFileExtents(restored)
	if err != nil {
		t.Fatal(err)
	}
	if len(probe.data) != 0 {
		t.Fatalf("all-hole file has data extents: %+v", probe.data)
	}
}

func TestOldGNUSparseEntryIsAccepted(t *testing.T) {
	t.Parallel()
	tarPath := requireGNUTar(t)
	base := t.TempDir()
	sourceRoot := filepath.Join(base, "source")
	source := filepath.Join(sourceRoot, "app")
	mustMkdir(t, source, 0o755)
	writeFile(t, filepath.Join(source, "a-regular"), []byte("12345"), 0o600)
	sparsePath := filepath.Join(source, "sparse")
	file, err := os.OpenFile(sparsePath, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("HEAD"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("TAIL"), 4<<20); err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate((4 << 20) + 4); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	rawTar := filepath.Join(base, "gnu-sparse.tar")
	command := exec.Command(tarPath, "--format=gnu", "--sparse", "-cf", rawTar, "-C", sourceRoot, "app")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("GNU tar: %v: %s", err, output)
	}
	raw, err := os.Open(rawTar)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	archivePath := filepath.Join(base, "gnu-sparse.age")
	writeCustomTestArchive(t, archivePath, "secret", func(output io.Writer) error {
		_, err := io.Copy(output, raw)
		return err
	})
	destination := filepath.Join(base, "extracted")
	mustMkdir(t, destination, 0o700)
	if err := ExtractTo(archivePath, destination, "secret"); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(destination, "sparse")
	probe, err := probeFileExtents(restored)
	if err != nil {
		t.Fatal(err)
	}
	if len(probe.holes) == 0 {
		t.Fatal("old GNU sparse entry was densified")
	}
	data, err := os.ReadFile(restored)
	if err != nil {
		t.Fatal(err)
	}
	if string(data[:4]) != "HEAD" || string(data[len(data)-4:]) != "TAIL" {
		t.Fatalf("old GNU sparse content = %d bytes", len(data))
	}
}

func TestGNUTarReadsCreatedSparsePAX(t *testing.T) {
	t.Parallel()
	tarPath := requireGNUTar(t)
	base := t.TempDir()
	sourcePath := filepath.Join(base, "source")
	file, err := os.OpenFile(sourcePath, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("HEAD"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("TAIL"), (4<<20)+1); err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate((4 << 20) + 5); err != nil {
		t.Fatal(err)
	}
	extents, sparse, err := fileDataExtents(file, (4<<20)+5)
	if err != nil {
		t.Fatal(err)
	}
	if !sparse {
		t.Skip("filesystem does not expose sparse holes")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(base, "sparse.tar")
	output, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	writer := newStreamTarWriter(output)
	records := map[string]string{
		"path":                "sparse",
		"uid":                 fmt.Sprint(os.Geteuid()),
		"gid":                 fmt.Sprint(os.Getegid()),
		"mtime":               paxTime(time.Unix(1700000000, 0)),
		"GNU.sparse.major":    "1",
		"GNU.sparse.minor":    "0",
		"GNU.sparse.name":     "sparse",
		"GNU.sparse.realsize": fmt.Sprint((4 << 20) + 5),
	}
	header := &tar.Header{Name: sparseHeaderName("sparse"), Typeflag: tar.TypeReg, Mode: 0o640}
	header.Size = sparsePhysicalSize(extents)
	if err := writer.writeSparseEntry(header, records, extents, file); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := output.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(base, "gnu-extracted")
	mustMkdir(t, destination, 0o700)
	command := exec.Command(tarPath, "-xf", archivePath, "-C", destination)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("GNU tar: %v: %s", err, output)
	}
	restored := filepath.Join(destination, "sparse")
	probe, err := probeFileExtents(restored)
	if err != nil {
		t.Fatal(err)
	}
	if len(probe.holes) == 0 {
		t.Fatal("GNU tar densified the created sparse PAX entry")
	}
	data, err := os.ReadFile(restored)
	if err != nil {
		t.Fatal(err)
	}
	if string(data[:4]) != "HEAD" || string(data[len(data)-4:]) != "TAIL" {
		t.Fatalf("GNU tar sparse content = %d bytes", len(data))
	}
}

func TestEncodedSparseTarEntryIsReadable(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	writer := newStreamTarWriter(&output)
	records := map[string]string{
		"path":                "sparse",
		"uid":                 fmt.Sprint(os.Geteuid()),
		"gid":                 fmt.Sprint(os.Getegid()),
		"mtime":               paxTime(time.Unix(1700000000, 0)),
		"GNU.sparse.major":    "1",
		"GNU.sparse.minor":    "0",
		"GNU.sparse.name":     "sparse",
		"GNU.sparse.realsize": "1000",
	}
	extents := []sparseExtent{{offset: 0, length: 5}, {offset: 995, length: 5}}
	header := &tar.Header{Name: sparseHeaderName("sparse"), Typeflag: tar.TypeReg, Mode: 0o640}
	header.Size = sparsePhysicalSize(extents)
	body := make([]byte, 1000)
	copy(body, "abcde")
	copy(body[995:], "FGHIJ")
	if err := writer.writeSparseEntry(header, records, extents, bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(bytes.NewReader(output.Bytes()))
	got, err := reader.Next()
	if err != nil {
		t.Fatalf("Next() error = %v, output = %x", err, output.Bytes()[:min(output.Len(), 2048)])
	}
	if got.Name != "sparse" || got.Size != 1000 {
		t.Fatalf("header = %+v", got)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 1000 || string(data[:5]) != "abcde" || string(data[995:]) != "FGHIJ" {
		t.Fatalf("sparse data = %d bytes", len(data))
	}
}

func TestEncodedPAXSparseMapIsReadable(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	writer := newStreamTarWriter(&output)
	body := make([]byte, 1000)
	copy(body, "abcde")
	copy(body[995:], "FGHIJ")
	records := map[string]string{
		"path":                 "sparse",
		"uid":                  fmt.Sprint(os.Geteuid()),
		"gid":                  fmt.Sprint(os.Getegid()),
		"mtime":                paxTime(time.Unix(1700000000, 0)),
		"GNU.sparse.size":      "1000",
		"GNU.sparse.numblocks": "2",
		"GNU.sparse.map":       "0,5,995,5",
	}
	extents := []sparseExtent{{offset: 0, length: 5}, {offset: 995, length: 5}}
	header := &tar.Header{Name: "sparse", Typeflag: tar.TypeReg, Mode: 0o640, Size: 10}
	if err := writer.writeSparseEntryWithMap(header, records, extents, bytes.NewReader(body), nil); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(bytes.NewReader(output.Bytes()))
	got, err := reader.Next()
	if err != nil {
		t.Fatalf("Next() error = %v", err)
	}
	if got.Name != "sparse" || got.Size != 1000 {
		t.Fatalf("header = %+v", got)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if len(data) != 1000 || string(data[:5]) != "abcde" || string(data[995:]) != "FGHIJ" {
		t.Fatalf("sparse data = %d bytes", len(data))
	}
}

func TestPAXOneSparseMapIgnoresPrecedingPadding(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	writer := newStreamTarWriter(&output)
	extents := []sparseExtent{{offset: 0, length: 5}, {offset: 995, length: 5}}
	records := map[string]string{
		"path":                "sparse",
		"uid":                 fmt.Sprint(os.Geteuid()),
		"gid":                 fmt.Sprint(os.Getegid()),
		"mtime":               paxTime(time.Unix(1700000000, 0)),
		"GNU.sparse.major":    "1",
		"GNU.sparse.minor":    "0",
		"GNU.sparse.name":     "sparse",
		"GNU.sparse.realsize": "1000",
	}
	header := &tar.Header{Name: sparseHeaderName("sparse"), Typeflag: tar.TypeReg, Mode: 0o640}
	header.Size = sparsePhysicalSize(extents)
	body := make([]byte, 1000)
	copy(body, "abcde")
	copy(body[995:], "FGHIJ")
	if err := writer.writeSparseEntry(header, records, extents, bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	captured := append(bytes.Repeat([]byte{0}, 507), output.Bytes()...)
	got, err := paxSparseExtents10(captured)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(extents) {
		t.Fatalf("extents = %+v, want %+v", got, extents)
	}
	for index := range extents {
		if got[index] != extents[index] {
			t.Fatalf("extents = %+v, want %+v", got, extents)
		}
	}
}

func assertLinkTargets(t *testing.T, root string, links map[string]string) {
	t.Helper()
	for name, want := range links {
		got, err := os.Readlink(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s target = %q, want %q", name, got, want)
		}
	}
}

func requireGNUTar(t *testing.T) string {
	t.Helper()
	tarPath, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("GNU tar is unavailable")
	}
	version, err := exec.Command(tarPath, "--version").CombinedOutput()
	if err != nil || !bytes.Contains(version, []byte("GNU tar")) {
		t.Skip("GNU tar is unavailable")
	}
	return tarPath
}

func setFileTimes(t *testing.T, path string, atime, mtime time.Time) {
	t.Helper()
	times := []unix.Timespec{
		unix.NsecToTimespec(atime.UnixNano()),
		unix.NsecToTimespec(mtime.UnixNano()),
	}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, times, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
}

func statFile(t *testing.T, path string) *unix.Stat_t {
	t.Helper()
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		t.Fatal(err)
	}
	return &stat
}

func statDirectory(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func posixACL(mode os.FileMode) []byte {
	permissions := uint16(mode.Perm())
	entries := []struct {
		tag  uint16
		perm uint16
		id   uint32
	}{
		{tag: 0x01, perm: (permissions >> 6) & 7},
		{tag: 0x04, perm: (permissions >> 3) & 7},
		{tag: 0x10, perm: (permissions >> 3) & 7},
		{tag: 0x20, perm: permissions & 7},
	}
	data := make([]byte, 4+len(entries)*8)
	data[0] = 2
	for index, entry := range entries {
		offset := 4 + index*8
		data[offset] = byte(entry.tag)
		data[offset+2] = byte(entry.perm)
		data[offset+4] = byte(entry.id)
	}
	return data
}

func fileCapability(capability uint32) []byte {
	data := make([]byte, 20)
	data[0] = 0x01
	data[1] = 0x00
	data[2] = 0x00
	data[3] = 0x02
	data[4+capability/8] |= 1 << (capability % 8)
	return data
}

type fileExtentProbe struct {
	data  []sparseExtent
	holes []sparseExtent
}

func probeFileExtents(path string) (fileExtentProbe, error) {
	file, err := os.Open(path)
	if err != nil {
		return fileExtentProbe{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fileExtentProbe{}, err
	}
	extents, sparse, err := fileDataExtents(file, info.Size())
	if err != nil {
		return fileExtentProbe{}, err
	}
	if !sparse {
		return fileExtentProbe{data: []sparseExtent{{offset: 0, length: info.Size()}}}, nil
	}
	probe := fileExtentProbe{data: extents}
	position := int64(0)
	for _, data := range extents {
		if data.offset > position {
			probe.holes = append(probe.holes, sparseExtent{offset: position, length: data.offset - position})
		}
		position = data.offset + data.length
	}
	if position < info.Size() {
		probe.holes = append(probe.holes, sparseExtent{offset: position, length: info.Size() - position})
	}
	return probe, nil
}

func (probe fileExtentProbe) dataStart(offset int64) int64 {
	for _, extent := range probe.data {
		if extent.offset+extent.length > offset {
			return extent.offset
		}
	}
	return -1
}

func assertSparseContent(path string, size int64) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Size() != size {
		return fmt.Errorf("size = %d, want %d", info.Size(), size)
	}
	head := make([]byte, 4)
	if _, err := file.ReadAt(head, 0); err != nil {
		return err
	}
	if string(head) != "HEAD" {
		return fmt.Errorf("head = %q", head)
	}
	middle := make([]byte, 6)
	if _, err := file.ReadAt(middle, 2<<20); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if len(middle) > 0 && !bytes.Equal(middle, []byte("MIDDLE")) && size == 8<<20 {
		return fmt.Errorf("middle = %q", middle)
	}
	tail := make([]byte, 4)
	if _, err := file.ReadAt(tail, size-4); err != nil {
		return err
	}
	if string(tail) != "TAIL" && size == 8<<20 {
		return fmt.Errorf("tail = %q", tail)
	}
	return nil
}
