package backup

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestKeepRestoresOnlyMissingEntriesAndPreservesMetadata(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	target := filepath.Join(base, "source", "app")
	mustMkdir(t, filepath.Join(target, "existing"), 0o755)
	writeFile(t, filepath.Join(target, "conflict.txt"), []byte("archived"), 0o640)
	writeFile(t, filepath.Join(target, "existing", "restore.txt"), []byte("restore"), 0o600)
	writeFile(t, filepath.Join(target, "missing.txt"), []byte("missing"), 0o600)
	if err := os.Symlink("conflict.txt", filepath.Join(target, "link")); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{target}, archivePath)); err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(target, "conflict.txt"), []byte("local"), 0o604)
	writeFile(t, filepath.Join(target, "local.txt"), []byte("keep"), 0o600)
	writeFile(t, filepath.Join(target, "existing", "local.txt"), []byte("nested local"), 0o600)
	if err := os.Remove(filepath.Join(target, "existing", "restore.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(target, "missing.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(target, "link")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(target, "link"), []byte("local link conflict"), 0o600)

	rootTime := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
	directoryTime := rootTime.Add(time.Hour)
	chmodTime(t, target, rootTime)
	chmodTime(t, filepath.Join(target, "existing"), directoryTime)

	var events []RestoreEvent
	if err := Restore(archivePath, []string{target}, "secret", RestoreOptions{
		Mode: RestoreKeep,
		OnItem: func(event RestoreEvent) {
			events = append(events, event)
		},
	}); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	readFileEqual(t, filepath.Join(target, "conflict.txt"), []byte("local"))
	readFileEqual(t, filepath.Join(target, "local.txt"), []byte("keep"))
	readFileEqual(t, filepath.Join(target, "existing", "local.txt"), []byte("nested local"))
	readFileEqual(t, filepath.Join(target, "existing", "restore.txt"), []byte("restore"))
	readFileEqual(t, filepath.Join(target, "missing.txt"), []byte("missing"))
	readFileEqual(t, filepath.Join(target, "link"), []byte("local link conflict"))
	assertTreeMode(t, filepath.Join(target, "conflict.txt"), 0o604)
	assertTreeTime(t, target, rootTime)
	assertTreeTime(t, filepath.Join(target, "existing"), directoryTime)

	foundKeep := false
	for _, event := range events {
		if event.Path == "conflict.txt" && event.Action == RestoreActionKeep {
			foundKeep = true
		}
	}
	if !foundKeep {
		t.Fatalf("events = %+v, missing keep event for conflict.txt", events)
	}
}

func TestTreeRestoreAppliesMetadataToInstalledDirectories(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		mode        RestoreMode
		useOverride bool
	}{
		{name: "keep", mode: RestoreKeep},
		{name: "override", mode: RestoreReplace, useOverride: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			target := filepath.Join(base, "source", "app")
			archiveDir := filepath.Join(target, "archive")
			installedDir := filepath.Join(archiveDir, "installed")
			nestedDir := filepath.Join(installedDir, "nested")
			mustMkdir(t, archiveDir, 0o750)
			mustMkdir(t, installedDir, 0o750)
			mustMkdir(t, nestedDir, 0o710)
			writeFile(t, filepath.Join(nestedDir, "file.txt"), []byte("archived"), 0o600)

			installedTime := time.Date(2026, 7, 8, 9, 10, 11, 0, time.UTC)
			nestedTime := installedTime.Add(time.Hour)
			chmodTime(t, nestedDir, nestedTime)
			chmodTime(t, installedDir, installedTime)

			archivePath := filepath.Join(base, "archive.age")
			if err := CreateEncryptedArchive(testArchiveOptions([]string{target}, archivePath)); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(installedDir); err != nil {
				t.Fatal(err)
			}

			options := RestoreOptions{Mode: test.mode}
			if test.useOverride {
				options.Overrides = []RestoreOverride{{Path: archiveDir, Mode: RestoreKeep}}
			}
			if err := Restore(archivePath, []string{target}, "secret", options); err != nil {
				t.Fatalf("Restore() error = %v", err)
			}
			readFileEqual(t, filepath.Join(nestedDir, "file.txt"), []byte("archived"))
			assertTreeMode(t, installedDir, 0o750)
			assertTreeMode(t, nestedDir, 0o710)
			assertTreeTime(t, installedDir, installedTime)
			assertTreeTime(t, nestedDir, nestedTime)
		})
	}
}

func TestRestoreOverridesUseMostSpecificRuleInsideReplace(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	target := filepath.Join(base, "source", "app")
	mustMkdir(t, filepath.Join(target, "data"), 0o755)
	writeFile(t, filepath.Join(target, "data", "archive.txt"), []byte("archived"), 0o600)
	writeFile(t, filepath.Join(target, "data", "refresh.txt"), []byte("archived refresh"), 0o600)
	writeFile(t, filepath.Join(target, "data", "config"), []byte("archived config"), 0o600)
	writeFile(t, filepath.Join(target, "root.txt"), []byte("archived root"), 0o600)
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{target}, archivePath)); err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(target, "data", "archive.txt"), []byte("local archive"), 0o600)
	writeFile(t, filepath.Join(target, "data", "local.txt"), []byte("local extra"), 0o600)
	writeFile(t, filepath.Join(target, "data", "refresh.txt"), []byte("local refresh"), 0o600)
	writeFile(t, filepath.Join(target, "data", "config"), []byte("local config"), 0o600)
	writeFile(t, filepath.Join(target, "stale.txt"), []byte("delete"), 0o600)
	writeFile(t, filepath.Join(target, "root.txt"), []byte("local root"), 0o600)

	err := Restore(archivePath, []string{target}, "secret", RestoreOptions{
		Mode: RestoreReplace,
		Overrides: []RestoreOverride{
			{Path: filepath.Join(target, "data"), Mode: RestoreReplace},
			{Path: filepath.Join(target, "data", "config"), Mode: RestoreKeep},
		},
	})
	if err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	readFileEqual(t, filepath.Join(target, "root.txt"), []byte("archived root"))
	readFileEqual(t, filepath.Join(target, "data", "archive.txt"), []byte("archived"))
	readFileEqual(t, filepath.Join(target, "data", "refresh.txt"), []byte("archived refresh"))
	readFileEqual(t, filepath.Join(target, "data", "config"), []byte("local config"))
	if _, err := os.Lstat(filepath.Join(target, "data", "local.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nested extra path = %v, want not exist", err)
	}
	if _, err := os.Lstat(filepath.Join(target, "stale.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale path = %v, want not exist", err)
	}
}

func TestRestoreRulesRollBackAllTargetsAndProtectSymlinksAndMounts(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	first := filepath.Join(base, "source", "first")
	second := filepath.Join(base, "source", "second")
	mustMkdir(t, first, 0o755)
	mustMkdir(t, second, 0o755)
	writeFile(t, filepath.Join(first, "replace.txt"), []byte("archive first"), 0o600)
	writeFile(t, filepath.Join(second, "replace.txt"), []byte("archive second"), 0o600)
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{first, second}, archivePath)); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(first, "replace.txt"), []byte("local first"), 0o600)
	writeFile(t, filepath.Join(first, "local-only.txt"), []byte("keep first"), 0o600)
	writeFile(t, filepath.Join(second, "replace.txt"), []byte("local second"), 0o600)
	writeFile(t, filepath.Join(second, "local-only.txt"), []byte("keep second"), 0o600)
	beforeFirst := snapshotSmallTree(t, first)
	beforeSecond := snapshotSmallTree(t, second)
	ops := &failRenameOps{shouldFail: func(oldPath, newPath string) bool {
		return newPath == filepath.Join(second, "replace.txt") &&
			strings.Contains(oldPath, string(filepath.Separator)+"stage"+string(filepath.Separator))
	}}
	err := Restore(archivePath, []string{first, second}, "secret", RestoreOptions{
		Mode: RestoreReplace,
		Overrides: []RestoreOverride{
			{Path: filepath.Join(first, "local-only.txt"), Mode: RestoreKeep},
			{Path: filepath.Join(second, "local-only.txt"), Mode: RestoreKeep},
		},
		ops: ops,
	})
	if err == nil {
		t.Fatal("Restore() succeeded despite injected failure")
	}
	if after := snapshotSmallTree(t, first); !reflect.DeepEqual(after, beforeFirst) {
		t.Fatalf("first target changed after rollback\nbefore: %#v\nafter: %#v", beforeFirst, after)
	}
	if after := snapshotSmallTree(t, second); !reflect.DeepEqual(after, beforeSecond) {
		t.Fatalf("second target changed after rollback\nbefore: %#v\nafter: %#v", beforeSecond, after)
	}

	symlinkTarget := filepath.Join(base, "symlink-target")
	mustMkdir(t, symlinkTarget, 0o755)
	target := filepath.Join(base, "source", "protected")
	mustMkdir(t, target, 0o755)
	writeFile(t, filepath.Join(target, "inside"), []byte("archive"), 0o600)
	mustMkdir(t, filepath.Join(target, "mount"), 0o755)
	mustMkdir(t, filepath.Join(target, "mount", "sub"), 0o755)
	writeFile(t, filepath.Join(target, "mount", "sub", "restore.txt"), []byte("archive"), 0o600)
	protectedArchive := filepath.Join(base, "protected.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{target}, protectedArchive)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(target, "inside")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(target, "mount", "sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(symlinkTarget, filepath.Join(target, "inside")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(symlinkTarget, "sentinel"), []byte("untouched"), 0o600)
	if err := Restore(protectedArchive, []string{target}, "secret", RestoreOptions{
		Mode: RestoreKeep,
	}); err != nil {
		t.Fatalf("keep restore with target symlink error = %v", err)
	}
	if info, err := os.Lstat(filepath.Join(target, "inside")); err != nil ||
		info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("restore followed or replaced target symlink: info=%v err=%v", info, err)
	}
	readFileEqual(t, filepath.Join(symlinkTarget, "sentinel"), []byte("untouched"))

	if err := os.RemoveAll(filepath.Join(target, "mount", "sub")); err != nil {
		t.Fatal(err)
	}
	mountPoint := filepath.Join(target, "mount")
	err = Restore(protectedArchive, []string{target}, "secret", RestoreOptions{
		Mode:   RestoreKeep,
		mounts: map[string]struct{}{mountPoint: {}},
	})
	if err == nil || !strings.Contains(err.Error(), "nested mount point") {
		t.Fatalf("Restore() error = %v, want nested mount protection", err)
	}
}

func TestTreeRestoreRejectsNestedMountThroughSymlinkedTargetParent(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	realParent := filepath.Join(base, "real")
	targetDir := filepath.Join(realParent, "app")
	mountPoint := filepath.Join(targetDir, "mounted")
	mustMkdir(t, mountPoint, 0o755)
	archivedPath := filepath.Join(mountPoint, "archived.txt")
	writeFile(t, archivedPath, []byte("archive"), 0o600)

	aliasParent := filepath.Join(base, "alias")
	if err := os.Symlink(realParent, aliasParent); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(aliasParent, "app")
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{target}, archivePath)); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		options RestoreOptions
	}{
		{
			name:    "keep",
			options: RestoreOptions{Mode: RestoreKeep},
		},
		{
			name: "override",
			options: RestoreOptions{
				Mode:      RestoreReplace,
				Overrides: []RestoreOverride{{Path: filepath.Join(target, "mounted"), Mode: RestoreKeep}},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := os.Remove(archivedPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			test.options.mounts = map[string]struct{}{mountPoint: {}}
			err := Restore(archivePath, []string{target}, "secret", test.options)
			if err == nil || !strings.Contains(err.Error(), "nested mount point") {
				t.Fatalf("Restore() error = %v, want nested mount protection", err)
			}
			if _, err := os.Lstat(archivedPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("restored file inside nested mount: %v", err)
			}
		})
	}
}

func TestReplaceRuleCanPreserveNestedMountAndReplaceOtherPaths(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	target := filepath.Join(base, "source", "app")
	mustMkdir(t, filepath.Join(target, "mounted"), 0o755)
	writeFile(t, filepath.Join(target, "mounted", "from-archive.txt"), []byte("archive"), 0o600)
	writeFile(t, filepath.Join(target, "replace.txt"), []byte("archive"), 0o600)
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{target}, archivePath)); err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(target, "mounted", "from-archive.txt"), []byte("local"), 0o600)
	writeFile(t, filepath.Join(target, "mounted", "local.txt"), []byte("keep"), 0o600)
	writeFile(t, filepath.Join(target, "replace.txt"), []byte("old"), 0o600)
	mountPoint := filepath.Join(target, "mounted")
	err := Restore(archivePath, []string{target}, "secret", RestoreOptions{
		Mode: RestoreReplace,
		Overrides: []RestoreOverride{
			{Path: mountPoint, Mode: RestoreKeep},
		},
		mounts: map[string]struct{}{mountPoint: {}},
	})
	if err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	readFileEqual(t, filepath.Join(target, "replace.txt"), []byte("archive"))
	readFileEqual(t, filepath.Join(target, "mounted", "from-archive.txt"), []byte("local"))
	readFileEqual(t, filepath.Join(target, "mounted", "local.txt"), []byte("keep"))
}
