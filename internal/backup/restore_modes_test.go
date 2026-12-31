package backup

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseMountInfoDecodesEscapesAndIncludesRoot(t *testing.T) {
	t.Parallel()
	input := strings.Join([]string{
		"36 25 0:32 / / rw,relatime - ext4 /dev/root rw",
		"37 36 0:40 / /tmp/with\\040space rw shared:1 - tmpfs tmpfs rw",
		"38 37 0:41 / /tmp/with\\011tab rw - tmpfs tmpfs rw",
	}, "\n")
	mounts, err := parseMountInfo(strings.NewReader(input))
	if err != nil {
		t.Fatalf("parseMountInfo() error = %v", err)
	}
	for _, want := range []string{"/", "/tmp/with space", "/tmp/with\ttab"} {
		if _, ok := mounts[want]; !ok {
			t.Fatalf("mounts = %v, missing %q", mounts, want)
		}
	}
}

func TestInspectRestoreTargetFindsMountPointAndNestedMounts(t *testing.T) {
	t.Parallel()
	target := filepath.Join(t.TempDir(), "app")
	nested := filepath.Join(target, "data", "db")
	mustMkdir(t, nested, 0o755)
	mounts := map[string]struct{}{
		target: {},
		nested: {},
	}
	inspection, err := inspectRestoreTarget(target, mounts)
	if err != nil {
		t.Fatalf("inspectRestoreTarget() error = %v", err)
	}
	if !inspection.Exists || !inspection.IsDirectory || !inspection.IsMountPoint {
		t.Fatalf("inspection = %+v", inspection)
	}
	if !reflect.DeepEqual(inspection.NestedMountPoints, []string{nested}) {
		t.Fatalf("nested mounts = %v, want [%s]", inspection.NestedMountPoints, nested)
	}
	if !reflect.DeepEqual(inspection.Strategies, []RestoreMode{RestoreReplace, RestoreMerge, RestoreKeep}) {
		t.Fatalf("strategies = %v", inspection.Strategies)
	}
}

func TestInspectRestoreTargetDoesNotOfferMergeForSymlink(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	targetDirectory := filepath.Join(base, "target")
	mustMkdir(t, targetDirectory, 0o755)
	target := filepath.Join(base, "app")
	if err := os.Symlink(targetDirectory, target); err != nil {
		t.Fatal(err)
	}
	inspection, err := inspectRestoreTarget(target, map[string]struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if !inspection.Exists || !inspection.IsSymlink {
		t.Fatalf("inspection = %+v", inspection)
	}
	if !reflect.DeepEqual(inspection.Strategies, []RestoreMode{RestoreReplace}) {
		t.Fatalf("strategies = %v", inspection.Strategies)
	}
}

func TestMountPointReplaceKeepsRootInodeAndAppliesArchiveMetadata(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	target := filepath.Join(base, "target")
	mustMkdir(t, target, 0o755)
	mustMkdir(t, filepath.Join(target, "nested"), 0o750)
	writeFile(t, filepath.Join(target, "new.txt"), []byte("new"), 0o640)
	writeFile(t, filepath.Join(target, "nested", "child"), []byte("child"), 0o600)
	rootTime := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	chmodTime(t, target, rootTime)
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{target}, archivePath)); err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(target, "stale.txt"), []byte("stale"), 0o600)
	mustMkdir(t, filepath.Join(target, ".cnb-sync-txn-old"), 0o700)
	before, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := Restore(archivePath, []string{target}, "secret", RestoreOptions{
		Mode:   RestoreReplace,
		mounts: map[string]struct{}{target: {}},
	}); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	after, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("mount-point restore replaced the target root inode")
	}
	readFileEqual(t, filepath.Join(target, "new.txt"), []byte("new"))
	readFileEqual(t, filepath.Join(target, "nested", "child"), []byte("child"))
	if _, err := os.Stat(filepath.Join(target, "stale.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale file still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, ".cnb-sync-txn-old")); err != nil {
		t.Fatalf("existing transaction directory was not ignored: %v", err)
	}
	assertTreeMode(t, target, 0o755)
	assertTreeTime(t, target, rootTime)
}

func TestMergeOverridesConflictsAndKeepsUnrelatedContent(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, 0o755)
	mustMkdir(t, filepath.Join(source, "merged"), 0o750)
	writeFile(t, filepath.Join(source, "current.txt"), []byte("new"), 0o640)
	writeFile(t, filepath.Join(source, "merged", "added.txt"), []byte("added"), 0o600)
	writeFile(t, filepath.Join(source, "file-over-dir"), []byte("file"), 0o600)
	mustMkdir(t, filepath.Join(source, "dir-over-file"), 0o751)
	writeFile(t, filepath.Join(source, "dir-over-file", "inside"), []byte("inside"), 0o600)
	if err := os.Symlink("current.txt", filepath.Join(source, "link")); err != nil {
		t.Fatal(err)
	}
	rootTime := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	chmodTime(t, source, rootTime)
	chmodTime(t, filepath.Join(source, "merged"), rootTime.Add(time.Hour))
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{source}, archivePath)); err != nil {
		t.Fatal(err)
	}

	target := source
	for _, name := range []string{"file-over-dir", "dir-over-file", "link"} {
		if err := os.RemoveAll(filepath.Join(target, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(target, "merged", "added.txt")); err != nil {
		t.Fatal(err)
	}
	mustMkdir(t, filepath.Join(target, "merged"), 0o700)
	mustMkdir(t, filepath.Join(target, "nested"), 0o700)
	writeFile(t, filepath.Join(target, "current.txt"), []byte("old"), 0o600)
	writeFile(t, filepath.Join(target, "extra.txt"), []byte("keep"), 0o600)
	writeFile(t, filepath.Join(target, "merged", "extra.txt"), []byte("keep nested"), 0o600)
	writeFile(t, filepath.Join(target, "nested", "extra.txt"), []byte("keep deeper"), 0o600)
	mustMkdir(t, filepath.Join(target, "file-over-dir"), 0o755)
	writeFile(t, filepath.Join(target, "file-over-dir", "old"), []byte("old dir"), 0o600)
	writeFile(t, filepath.Join(target, "dir-over-file"), []byte("old file"), 0o600)
	writeFile(t, filepath.Join(target, "link"), []byte("old link path"), 0o600)

	var events []RestoreEvent
	err := Restore(archivePath, []string{target}, "secret", RestoreOptions{
		Mode: RestoreMerge,
		OnItem: func(event RestoreEvent) {
			events = append(events, event)
		},
	})
	if err != nil {
		t.Fatalf("Restore(merge) error = %v", err)
	}
	readFileEqual(t, filepath.Join(target, "current.txt"), []byte("new"))
	readFileEqual(t, filepath.Join(target, "extra.txt"), []byte("keep"))
	readFileEqual(t, filepath.Join(target, "merged", "added.txt"), []byte("added"))
	readFileEqual(t, filepath.Join(target, "merged", "extra.txt"), []byte("keep nested"))
	readFileEqual(t, filepath.Join(target, "nested", "extra.txt"), []byte("keep deeper"))
	readFileEqual(t, filepath.Join(target, "file-over-dir"), []byte("file"))
	readFileEqual(t, filepath.Join(target, "dir-over-file", "inside"), []byte("inside"))
	targetLink, err := os.Readlink(filepath.Join(target, "link"))
	if err != nil {
		t.Fatal(err)
	}
	if targetLink != "current.txt" {
		t.Fatalf("link target = %q", targetLink)
	}
	assertTreeMode(t, target, 0o755)
	assertTreeTime(t, target, rootTime)
	assertTreeMode(t, filepath.Join(target, "merged"), 0o750)
	assertTreeTime(t, filepath.Join(target, "merged"), rootTime.Add(time.Hour))
	assertNoTransactionDirectories(t, target)

	actions := make(map[string]RestoreAction)
	for _, event := range events {
		actions[event.Path] = event.Action
	}
	for path, want := range map[string]RestoreAction{
		"current.txt":          RestoreActionOverwrite,
		"merged":               RestoreActionMerge,
		"merged/added.txt":     RestoreActionNew,
		"file-over-dir":        RestoreActionOverwrite,
		"dir-over-file":        RestoreActionOverwrite,
		"dir-over-file/inside": RestoreActionOverwrite,
		"link":                 RestoreActionOverwrite,
	} {
		if actions[path] != want {
			t.Fatalf("event for %s = %q, want %q; all events = %+v", path, actions[path], want, events)
		}
	}
}

func TestMergeAppliesProfileModeAcrossMultipleDirectoriesAndLabelsEvents(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	first := filepath.Join(base, "source", "first")
	second := filepath.Join(base, "source", "second")
	mustMkdir(t, first, 0o755)
	mustMkdir(t, second, 0o755)
	mustMkdir(t, filepath.Join(second, "nested"), 0o755)
	writeFile(t, filepath.Join(first, "current.txt"), []byte("archived"), 0o640)
	writeFile(t, filepath.Join(second, "nested", "archived.txt"), []byte("archived nested"), 0o600)
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{first, second}, archivePath)); err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(first, "current.txt"), []byte("changed"), 0o600)
	writeFile(t, filepath.Join(first, "keep-first.txt"), []byte("keep first"), 0o600)
	writeFile(t, filepath.Join(second, "keep-second.txt"), []byte("keep second"), 0o600)
	var events []RestoreEvent
	err := Restore(archivePath, []string{first, second}, "secret", RestoreOptions{
		Mode: RestoreMerge,
		OnItem: func(event RestoreEvent) {
			events = append(events, event)
		},
	})
	if err != nil {
		t.Fatalf("Restore(merge) error = %v", err)
	}
	readFileEqual(t, filepath.Join(first, "current.txt"), []byte("archived"))
	readFileEqual(t, filepath.Join(first, "keep-first.txt"), []byte("keep first"))
	readFileEqual(t, filepath.Join(second, "nested", "archived.txt"), []byte("archived nested"))
	readFileEqual(t, filepath.Join(second, "keep-second.txt"), []byte("keep second"))
	if len(events) == 0 {
		t.Fatal("merge emitted no events")
	}
	foundFirst := false
	foundSecond := false
	for _, event := range events {
		switch event.Target {
		case first:
			foundFirst = true
			if event.Path == "current.txt" && event.Action != RestoreActionOverwrite {
				t.Fatalf("first event = %+v", event)
			}
		case second:
			foundSecond = true
			if event.Path == "nested" && event.Action != RestoreActionMerge {
				t.Fatalf("second event = %+v", event)
			}
		default:
			t.Fatalf("event target = %q", event.Target)
		}
	}
	if !foundFirst || !foundSecond {
		t.Fatalf("events do not cover both targets: %+v", events)
	}
}

func TestRestoreRollsBackAllTargetsWhenLaterTargetFails(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	first := filepath.Join(base, "source", "first")
	second := filepath.Join(base, "source", "second")
	mustMkdir(t, first, 0o755)
	mustMkdir(t, second, 0o755)
	writeFile(t, filepath.Join(first, "archived-first.txt"), []byte("first"), 0o600)
	writeFile(t, filepath.Join(second, "archived-second.txt"), []byte("second"), 0o600)
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{first, second}, archivePath)); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(first, "current-first.txt"), []byte("current first"), 0o640)
	writeFile(t, filepath.Join(second, "current-second.txt"), []byte("current second"), 0o600)
	beforeFirst := snapshotSmallTree(t, first)
	beforeSecond := snapshotSmallTree(t, second)

	ops := &failRenameOps{shouldFail: func(oldPath, newPath string) bool {
		return newPath == second && strings.HasSuffix(oldPath, string(filepath.Separator)+"stage")
	}}
	notified := false
	err := Restore(archivePath, []string{first, second}, "secret", RestoreOptions{
		Mode: RestoreReplace,
		OnItem: func(RestoreEvent) {
			notified = true
		},
		ops: ops,
	})
	if err == nil {
		t.Fatal("Restore() succeeded despite second-target failure")
	}
	if notified {
		t.Fatal("Restore() emitted success events after rollback")
	}
	if after := snapshotSmallTree(t, first); !reflect.DeepEqual(after, beforeFirst) {
		t.Fatalf("first target changed after rollback\nbefore: %#v\nafter:  %#v", beforeFirst, after)
	}
	if after := snapshotSmallTree(t, second); !reflect.DeepEqual(after, beforeSecond) {
		t.Fatalf("second target changed after rollback\nbefore: %#v\nafter:  %#v", beforeSecond, after)
	}
	assertNoRestoreTransactions(t, filepath.Dir(first))
}

func TestMergeRollsBackAllTargetsWhenLaterTargetFails(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	first := filepath.Join(base, "source", "first")
	second := filepath.Join(base, "source", "second")
	mustMkdir(t, first, 0o755)
	mustMkdir(t, second, 0o755)
	writeFile(t, filepath.Join(first, "current.txt"), []byte("archived first"), 0o600)
	writeFile(t, filepath.Join(second, "current.txt"), []byte("archived second"), 0o600)
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{first, second}, archivePath)); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(first, "current.txt"), []byte("changed first"), 0o640)
	writeFile(t, filepath.Join(first, "keep-first.txt"), []byte("keep first"), 0o600)
	writeFile(t, filepath.Join(second, "current.txt"), []byte("changed second"), 0o600)
	writeFile(t, filepath.Join(second, "keep-second.txt"), []byte("keep second"), 0o600)
	beforeFirst := snapshotSmallTree(t, first)
	beforeSecond := snapshotSmallTree(t, second)

	ops := &failRenameOps{shouldFail: func(oldPath, newPath string) bool {
		return newPath == filepath.Join(second, "current.txt") &&
			strings.Contains(oldPath, string(filepath.Separator)+"stage"+string(filepath.Separator))
	}}
	notified := false
	err := Restore(archivePath, []string{first, second}, "secret", RestoreOptions{
		Mode: RestoreMerge,
		OnItem: func(RestoreEvent) {
			notified = true
		},
		ops: ops,
	})
	if err == nil {
		t.Fatal("Restore() succeeded despite second-target merge failure")
	}
	if notified {
		t.Fatal("Restore() emitted success events after merge rollback")
	}
	if after := snapshotSmallTree(t, first); !reflect.DeepEqual(after, beforeFirst) {
		t.Fatalf("first target changed after merge rollback\nbefore: %#v\nafter:  %#v", beforeFirst, after)
	}
	if after := snapshotSmallTree(t, second); !reflect.DeepEqual(after, beforeSecond) {
		t.Fatalf("second target changed after merge rollback\nbefore: %#v\nafter:  %#v", beforeSecond, after)
	}
	assertNoTransactionDirectories(t, first)
	assertNoTransactionDirectories(t, second)
}

func TestRestorePreflightsAllTargetsBeforeChangingEarlierTargets(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	first := filepath.Join(base, "source", "first")
	second := filepath.Join(base, "source", "second")
	mustMkdir(t, first, 0o755)
	mustMkdir(t, second, 0o755)
	writeFile(t, filepath.Join(first, "file"), []byte("archived"), 0o600)
	writeFile(t, filepath.Join(second, "file"), []byte("archived"), 0o600)
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{first, second}, archivePath)); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(first, "sentinel"), []byte("keep"), 0o640)
	before := snapshotSmallTree(t, first)
	if err := os.RemoveAll(second); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside")
	mustMkdir(t, outside, 0o755)
	if err := os.Symlink(outside, second); err != nil {
		t.Fatal(err)
	}

	err := Restore(archivePath, []string{first, second}, "secret", RestoreOptions{Mode: RestoreMerge})
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("Restore() error = %v, want symlink preflight error", err)
	}
	if after := snapshotSmallTree(t, first); !reflect.DeepEqual(after, before) {
		t.Fatalf("first target changed before all targets passed preflight\nbefore: %#v\nafter:  %#v", before, after)
	}
	assertNoTransactionDirectories(t, first)
}

func TestMergeDoesNotFollowTargetSymlinkDuringReplacement(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, filepath.Join(source, "link"), 0o755)
	writeFile(t, filepath.Join(source, "link", "inside"), []byte("safe"), 0o600)
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{source}, archivePath)); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside")
	mustMkdir(t, outside, 0o755)
	writeFile(t, filepath.Join(outside, "sentinel"), []byte("keep"), 0o600)
	target := source
	if err := os.RemoveAll(filepath.Join(target, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(target, "link")); err != nil {
		t.Fatal(err)
	}

	if err := Restore(archivePath, []string{target}, "secret", RestoreOptions{Mode: RestoreMerge}); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	readFileEqual(t, filepath.Join(target, "link", "inside"), []byte("safe"))
	readFileEqual(t, filepath.Join(outside, "sentinel"), []byte("keep"))
	if _, err := os.Stat(filepath.Join(outside, "inside")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("merge wrote through target symlink: %v", err)
	}
}

func TestMergeRejectsSymlinkTargetRoot(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, 0o755)
	writeFile(t, filepath.Join(source, "file"), []byte("new"), 0o600)
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{source}, archivePath)); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside")
	mustMkdir(t, outside, 0o755)
	writeFile(t, filepath.Join(outside, "sentinel"), []byte("keep"), 0o600)
	target := source
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, target); err != nil {
		t.Fatal(err)
	}

	err := Restore(archivePath, []string{target}, "secret", RestoreOptions{Mode: RestoreMerge})
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("Restore(merge) error = %v, want symbolic link error", err)
	}
	readFileEqual(t, filepath.Join(outside, "sentinel"), []byte("keep"))
	if _, err := os.Stat(filepath.Join(outside, "file")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("merge followed target root symlink: %v", err)
	}
}

func TestReplaceReplacesSymlinkTargetWithoutWritingThroughIt(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, 0o755)
	writeFile(t, filepath.Join(source, "file"), []byte("new"), 0o600)
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{source}, archivePath)); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside")
	mustMkdir(t, outside, 0o755)
	writeFile(t, filepath.Join(outside, "sentinel"), []byte("keep"), 0o600)
	target := source
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, target); err != nil {
		t.Fatal(err)
	}

	if err := Restore(archivePath, []string{target}, "secret", RestoreOptions{Mode: RestoreReplace}); err != nil {
		t.Fatalf("Restore(replace) error = %v", err)
	}
	readFileEqual(t, filepath.Join(target, "file"), []byte("new"))
	readFileEqual(t, filepath.Join(outside, "sentinel"), []byte("keep"))
	if _, err := os.Stat(filepath.Join(outside, "file")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("replace wrote through target root symlink: %v", err)
	}
}

func TestMountPointReplaceRollsBackOldEntryMoveFailure(t *testing.T) {
	t.Parallel()
	_, archivePath, target := mountReplaceFixture(t)
	infoBefore, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	ops := &failRenameOps{shouldFail: func(oldPath, _ string) bool {
		return oldPath == filepath.Join(target, "old.txt")
	}}
	if err := restoreMountPoint(archivePath, target, "secret", ops); err == nil {
		t.Fatal("Restore() succeeded despite injected failure")
	}
	readFileEqual(t, filepath.Join(target, "old.txt"), []byte("old"))
	if _, err := os.Stat(filepath.Join(target, "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("new file exists after rollback: %v", err)
	}
	assertRootUnchanged(t, infoBefore, target)
	assertNoTransactionDirectories(t, target)
}

func TestMountPointReplaceRollsBackStageInstallFailure(t *testing.T) {
	t.Parallel()
	_, archivePath, target := mountReplaceFixture(t)
	infoBefore, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	ops := &failRenameOps{shouldFail: func(oldPath, _ string) bool {
		return strings.Contains(oldPath, string(filepath.Separator)+"stage"+string(filepath.Separator)) &&
			strings.HasSuffix(oldPath, string(filepath.Separator)+"new.txt")
	}}
	if err := restoreMountPoint(archivePath, target, "secret", ops); err == nil {
		t.Fatal("Restore() succeeded despite injected failure")
	}
	readFileEqual(t, filepath.Join(target, "old.txt"), []byte("old"))
	if _, err := os.Stat(filepath.Join(target, "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("new file exists after rollback: %v", err)
	}
	assertRootUnchanged(t, infoBefore, target)
	assertNoTransactionDirectories(t, target)
}

func TestMergeRollsBackAndDoesNotNotifyItemsOnFailure(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, 0o755)
	writeFile(t, filepath.Join(source, "current.txt"), []byte("new"), 0o600)
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{source}, archivePath)); err != nil {
		t.Fatal(err)
	}
	target := source
	if err := os.Chmod(target, 0o750); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(target, "current.txt"), []byte("old"), 0o600)
	writeFile(t, filepath.Join(target, "extra.txt"), []byte("keep"), 0o600)
	originalTime := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	chmodTime(t, target, originalTime)
	infoBefore, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	ops := &failRenameOps{shouldFail: func(oldPath, _ string) bool {
		return strings.Contains(oldPath, string(filepath.Separator)+"stage"+string(filepath.Separator)) &&
			strings.HasSuffix(oldPath, string(filepath.Separator)+"current.txt")
	}}
	notified := false
	err = Restore(archivePath, []string{target}, "secret", RestoreOptions{
		Mode: RestoreMerge,
		OnItem: func(RestoreEvent) {
			notified = true
		},
		ops: ops,
	})
	if err == nil {
		t.Fatal("Restore() succeeded despite injected failure")
	}
	if notified {
		t.Fatal("Restore() emitted an item before transaction commit")
	}
	readFileEqual(t, filepath.Join(target, "current.txt"), []byte("old"))
	readFileEqual(t, filepath.Join(target, "extra.txt"), []byte("keep"))
	assertRootUnchanged(t, infoBefore, target)
	assertTreeMode(t, target, 0o750)
	assertTreeTime(t, target, originalTime)
	assertNoTransactionDirectories(t, target)
}

func TestMergeReportsBothRestoreAndRollbackErrors(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustMkdir(t, source, 0o755)
	writeFile(t, filepath.Join(source, "current.txt"), []byte("new"), 0o600)
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{source}, archivePath)); err != nil {
		t.Fatal(err)
	}
	target := source
	writeFile(t, filepath.Join(target, "current.txt"), []byte("old"), 0o600)

	renameOps := &failRenameOps{shouldFail: func(oldPath, _ string) bool {
		return strings.Contains(oldPath, string(filepath.Separator)+"stage"+string(filepath.Separator)) &&
			strings.HasSuffix(oldPath, string(filepath.Separator)+"current.txt")
	}}
	ops := &failCleanupOps{failRenameOps: renameOps}
	err := Restore(archivePath, []string{target}, "secret", RestoreOptions{Mode: RestoreMerge, ops: ops})
	if err == nil {
		t.Fatal("Restore() succeeded despite injected failures")
	}
	for _, message := range []string{"injected rename failure", "injected cleanup failure"} {
		if !strings.Contains(err.Error(), message) {
			t.Fatalf("Restore() error = %q, missing %q", err, message)
		}
	}
	readFileEqual(t, filepath.Join(target, "current.txt"), []byte("old"))
	entries, readErr := os.ReadDir(target)
	if readErr != nil {
		t.Fatal(readErr)
	}
	foundTransaction := false
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), transactionPrefix) {
			foundTransaction = true
			if err := os.RemoveAll(filepath.Join(target, entry.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !foundTransaction {
		t.Fatal("rollback cleanup failure did not preserve transaction directory")
	}
}

func TestMergeRejectsArchivePathsTouchingNestedMount(t *testing.T) {
	t.Parallel()
	target := filepath.Join(t.TempDir(), "app")
	mountPoint := filepath.Join(target, "data", "db")
	tests := []struct {
		event string
		want  bool
	}{
		{event: "other/file"},
		{event: "data/db", want: true},
		{event: "data/db/file", want: true},
		{event: "data", want: true},
	}
	for _, test := range tests {
		err := validateMergeMountConflictsWithMounts(target, []RestoreEvent{{Path: test.event}}, []string{mountPoint})
		if (err != nil) != test.want {
			t.Fatalf("event %q error = %v, want error %v", test.event, err, test.want)
		}
	}
}

func TestExtractRejectsReservedTransactionPaths(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	archivePath := filepath.Join(base, "reserved.age")
	writeTestArchive(t, archivePath, "secret", []tar.Header{
		{Name: "app/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "app/.cnb-sync-txn-old/", Typeflag: tar.TypeDir, Mode: 0o700},
	}, nil)
	destination := filepath.Join(base, "destination")
	mustMkdir(t, destination, 0o700)
	err := ExtractTo(archivePath, destination, "secret")
	if err == nil || !strings.Contains(err.Error(), "reserved transaction path") {
		t.Fatalf("ExtractTo() error = %v, want reserved path error", err)
	}
}

func TestRestorePreservesEscapingSymlinkWithoutFollowingIt(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	target := filepath.Join(base, "target")
	mustMkdir(t, target, 0o755)
	writeFile(t, filepath.Join(target, "sentinel.txt"), []byte("keep"), 0o600)
	manifest := []byte("version: 1\nprofile: app\nsource_dirs:\n  - " + target + "\n")
	archivePath := filepath.Join(base, "crafted.age")
	uid, gid := os.Geteuid(), os.Getegid()
	writeTestArchive(t, archivePath, "secret", []tar.Header{
		{Name: "archive/", Typeflag: tar.TypeDir, Mode: 0o700, Uid: uid, Gid: gid},
		{Name: "archive/manifest.yaml", Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(manifest)), Uid: uid, Gid: gid},
		{Name: "archive/sources/", Typeflag: tar.TypeDir, Mode: 0o700, Uid: uid, Gid: gid},
		{Name: "archive/sources/0000/", Typeflag: tar.TypeDir, Mode: 0o700, Uid: uid, Gid: gid},
		{Name: "archive/sources/0000/link", Typeflag: tar.TypeSymlink, Linkname: "../..", Mode: 0o777, Uid: uid, Gid: gid},
	}, manifest)

	err := Restore(archivePath, []string{target}, "secret", RestoreOptions{Mode: RestoreReplace})
	if err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	link, err := os.Readlink(filepath.Join(target, "link"))
	if err != nil {
		t.Fatal(err)
	}
	if link != "../.." {
		t.Fatalf("symlink target = %q, want ../..", link)
	}
	if _, err := os.Lstat(filepath.Join(target, "sentinel.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("replace kept an archive-external sentinel: %v", err)
	}
}

func mountReplaceFixture(t *testing.T) (string, string, string) {
	t.Helper()
	base := t.TempDir()
	target := filepath.Join(base, "target")
	mustMkdir(t, target, 0o755)
	writeFile(t, filepath.Join(target, "new.txt"), []byte("new"), 0o600)
	archivePath := filepath.Join(base, "archive.age")
	if err := CreateEncryptedArchive(testArchiveOptions([]string{target}, archivePath)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(target, "new.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(target, "old.txt"), []byte("old"), 0o600)
	return base, archivePath, target
}

func restoreMountPoint(archivePath, target, password string, ops directoryOps) error {
	return Restore(archivePath, []string{target}, password, RestoreOptions{
		Mode:   RestoreReplace,
		mounts: map[string]struct{}{target: {}},
		ops:    ops,
	})
}

type failRenameOps struct {
	shouldFail func(string, string) bool
	failed     bool
}

type failCleanupOps struct {
	*failRenameOps
}

func (f *failCleanupOps) RemoveAll(string) error {
	return errors.New("injected cleanup failure")
}

func (f *failRenameOps) Lstat(name string) (os.FileInfo, error) {
	return os.Lstat(name)
}

func (f *failRenameOps) Rename(oldPath, newPath string) error {
	if !f.failed && f.shouldFail(oldPath, newPath) {
		f.failed = true
		return errors.New("injected rename failure")
	}
	return os.Rename(oldPath, newPath)
}

func (f *failRenameOps) RemoveAll(name string) error {
	return os.RemoveAll(name)
}

func assertRootUnchanged(t *testing.T, before os.FileInfo, target string) {
	t.Helper()
	after, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("target root inode changed")
	}
	if before.Mode() != after.Mode() {
		t.Fatalf("target mode changed from %v to %v", before.Mode(), after.Mode())
	}
	if !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("target mtime changed from %v to %v", before.ModTime(), after.ModTime())
	}
}

func assertNoTransactionDirectories(t *testing.T, target string) {
	t.Helper()
	entries, err := os.ReadDir(target)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), transactionPrefix) {
			t.Fatalf("restore left transaction directory %s", entry.Name())
		}
	}
}

func assertNoRestoreTransactions(t *testing.T, parent string) {
	t.Helper()
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".restore-") || strings.HasPrefix(entry.Name(), transactionPrefix) {
			t.Fatalf("restore left transaction directory %s", filepath.Join(parent, entry.Name()))
		}
	}
}

func TestMountPointReplaceWrongPasswordLeavesExistingContent(t *testing.T) {
	t.Parallel()
	_, archivePath, target := mountReplaceFixture(t)
	before := snapshotSmallTree(t, target)
	if err := restoreMountPoint(archivePath, target, "wrong", osDirectoryOps{}); err == nil {
		t.Fatal("Restore() accepted wrong password")
	}
	after := snapshotSmallTree(t, target)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("target changed after failed extraction\nbefore: %#v\nafter:  %#v", before, after)
	}
	assertNoTransactionDirectories(t, target)
}

func snapshotSmallTree(t *testing.T, root string) map[string]string {
	t.Helper()
	result := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		value := info.Mode().String()
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			value += ":" + string(bytes.Clone(data))
		}
		result[relative] = value
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}
