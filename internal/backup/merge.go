package backup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type mergeOperation struct {
	relative     string
	targetExists bool
	targetType   fs.FileMode
}

type mergePlan struct {
	operations        []mergeOperation
	mergedDirectories []directoryMetadata
	events            []RestoreEvent
}

type appliedMergeOperation struct {
	operation mergeOperation
	backedUp  bool
	installed bool
}

func restoreMerge(encryptedPath, targetDir, password string, onItem func(RestoreEvent), ops directoryOps) error {
	originalRoot, err := snapshotDirectory(targetDir, ".")
	if err != nil {
		return err
	}
	transaction, err := newContentTransaction(targetDir, ops)
	if err != nil {
		return finishPreTransactionFailure(err, originalRoot)
	}
	cleanupTransaction := true
	defer func() {
		if cleanupTransaction {
			_ = ops.RemoveAll(transaction.root)
		}
	}()

	var manifest archiveManifest
	if err := extractTo(encryptedPath, transaction.stage, password, &manifest); err != nil {
		cleanupTransaction = false
		return finishFailedTransaction(err, transaction, []directoryMetadata{originalRoot})
	}
	plan, err := planMerge(transaction.stage, targetDir)
	if err != nil {
		cleanupTransaction = false
		return finishFailedTransaction(err, transaction, []directoryMetadata{originalRoot})
	}
	if err := validateMergeMountConflicts(targetDir, plan.events); err != nil {
		cleanupTransaction = false
		return finishFailedTransaction(err, transaction, []directoryMetadata{originalRoot})
	}
	plan.mergedDirectories = mergeMetadata(manifest, plan.mergedDirectories, targetDir)

	originalDirectories, err := snapshotMergeDirectories(targetDir, plan.mergedDirectories, originalRoot)
	if err != nil {
		cleanupTransaction = false
		return finishFailedTransaction(err, transaction, []directoryMetadata{originalRoot})
	}
	if err := validateMergePlan(transaction, targetDir, plan); err != nil {
		cleanupTransaction = false
		return finishFailedTransaction(err, transaction, originalDirectories)
	}

	var applied []appliedMergeOperation
	for _, operation := range plan.operations {
		targetPath := filepath.Join(targetDir, filepath.FromSlash(operation.relative))
		stagePath := filepath.Join(transaction.stage, filepath.FromSlash(operation.relative))
		backupPath := filepath.Join(transaction.backup, filepath.FromSlash(operation.relative))
		record := appliedMergeOperation{operation: operation}
		if operation.targetExists {
			if err := os.MkdirAll(filepath.Dir(backupPath), 0o700); err != nil {
				mainErr := fmt.Errorf("create backup parent for %s: %w", operation.relative, err)
				cleanupTransaction = false
				return rollbackMergeTransaction(mainErr, transaction, applied, originalDirectories)
			}
			if err := ops.Rename(targetPath, backupPath); err != nil {
				mainErr := fmt.Errorf("back up conflicting path %s: %w", operation.relative, err)
				cleanupTransaction = false
				return rollbackMergeTransaction(mainErr, transaction, applied, originalDirectories)
			}
			record.backedUp = true
		}
		applied = append(applied, record)
		if err := ops.Rename(stagePath, targetPath); err != nil {
			mainErr := fmt.Errorf("install merged path %s: %w", operation.relative, err)
			cleanupTransaction = false
			return rollbackMergeTransaction(mainErr, transaction, applied, originalDirectories)
		}
		applied[len(applied)-1].installed = true
	}

	if err := applyMergeDirectoryMetadata(plan.mergedDirectories); err != nil {
		cleanupTransaction = false
		return rollbackMergeTransaction(err, transaction, applied, originalDirectories)
	}
	if err := ops.RemoveAll(transaction.root); err != nil {
		cleanupTransaction = false
		return fmt.Errorf("restore completed but transaction cleanup failed: %w", err)
	}
	cleanupTransaction = false
	if err := applyMergeDirectoryMetadata(plan.mergedDirectories[:min(1, len(plan.mergedDirectories))]); err != nil {
		return fmt.Errorf("restore completed but final root metadata failed: %w", err)
	}
	for _, event := range plan.events {
		if onItem != nil {
			onItem(event)
		}
	}
	return nil
}

func planMerge(stage, target string) (mergePlan, error) {
	var plan mergePlan
	if err := planMergeDirectory(stage, target, "", &plan); err != nil {
		return mergePlan{}, err
	}
	return plan, nil
}

func planMergeDirectory(stageDirectory, targetDirectory, relative string, plan *mergePlan) error {
	entries, err := os.ReadDir(stageDirectory)
	if err != nil {
		return fmt.Errorf("read archive stage directory %s: %w", relative, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if isTransactionName(name) {
			return fmt.Errorf("archive contains reserved transaction path %s", path.Join(relative, name))
		}
		itemRelative := path.Join(relative, name)
		stagePath := filepath.Join(stageDirectory, name)
		targetPath := filepath.Join(targetDirectory, name)
		stageInfo, err := os.Lstat(stagePath)
		if err != nil {
			return fmt.Errorf("inspect archive stage path %s: %w", itemRelative, err)
		}
		targetInfo, targetErr := os.Lstat(targetPath)
		switch {
		case errors.Is(targetErr, os.ErrNotExist):
			plan.operations = append(plan.operations, mergeOperation{relative: itemRelative})
			if err := appendStageEvents(stagePath, itemRelative, RestoreActionNew, plan); err != nil {
				return err
			}
		case targetErr != nil:
			return fmt.Errorf("inspect merge target path %s: %w", itemRelative, targetErr)
		case stageInfo.IsDir() && targetInfo.IsDir():
			plan.events = append(plan.events, RestoreEvent{Path: itemRelative, Action: RestoreActionMerge})
			plan.mergedDirectories = append(plan.mergedDirectories, directoryMetadata{name: itemRelative})
			if err := planMergeDirectory(stagePath, targetPath, itemRelative, plan); err != nil {
				return err
			}
		default:
			plan.operations = append(plan.operations, mergeOperation{
				relative:     itemRelative,
				targetExists: true,
				targetType:   entryType(targetInfo),
			})
			if err := appendStageEvents(stagePath, itemRelative, RestoreActionOverwrite, plan); err != nil {
				return err
			}
		}
	}
	return nil
}

func appendStageEvents(stagePath, relative string, action RestoreAction, plan *mergePlan) error {
	return filepath.WalkDir(stagePath, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("walk archive stage path %s: %w", name, walkErr)
		}
		itemRelative, err := filepath.Rel(stagePath, name)
		if err != nil {
			return fmt.Errorf("resolve archive stage path %s: %w", name, err)
		}
		itemPath := relative
		if itemRelative != "." {
			itemPath = path.Join(relative, filepath.ToSlash(itemRelative))
		}
		plan.events = append(plan.events, RestoreEvent{Path: itemPath, Action: action})
		return nil
	})
}

func mergeMetadata(manifest archiveManifest, merged []directoryMetadata, targetDir string) []directoryMetadata {
	explicit := make(map[string]directoryEntryMetadata, len(manifest.directories))
	for _, item := range manifest.directories {
		explicit[item.name] = item
	}
	result := make([]directoryMetadata, 0, len(merged))
	for _, item := range merged {
		entry, ok := explicit[item.name]
		if !ok {
			continue
		}
		result = append(result, directoryMetadata{
			name:    item.name,
			path:    filepath.Join(targetDir, filepath.FromSlash(item.name)),
			mode:    entry.mode,
			modTime: entry.modTime,
		})
	}
	if root, ok := explicit["."]; ok {
		result = append([]directoryMetadata{{
			name:    ".",
			path:    targetDir,
			mode:    root.mode,
			modTime: root.modTime,
		}}, result...)
	}
	return result
}

func snapshotMergeDirectories(targetDir string, metadata []directoryMetadata, originalRoot directoryMetadata) ([]directoryMetadata, error) {
	result := make([]directoryMetadata, 0, len(metadata))
	for _, item := range metadata {
		if item.name == "." {
			result = append(result, originalRoot)
			continue
		}
		snapshot, err := snapshotDirectory(filepath.Join(targetDir, filepath.FromSlash(item.name)), item.name)
		if err != nil {
			return nil, err
		}
		result = append(result, snapshot)
	}
	return result, nil
}

func validateMergePlan(transaction *contentTransaction, targetDir string, plan mergePlan) error {
	// planMergeDirectory emits at most one operation per subtree and never
	// descends after emitting one, so planned operations are disjoint.
	for _, operation := range plan.operations {
		if !safeRelativePath(operation.relative) {
			return fmt.Errorf("invalid merge path %s", operation.relative)
		}
		if err := rejectSymlinkAncestors(targetDir, operation.relative); err != nil {
			return err
		}
		stagePath := filepath.Join(transaction.stage, filepath.FromSlash(operation.relative))
		if _, err := os.Lstat(stagePath); err != nil {
			return fmt.Errorf("archive stage changed at %s: %w", operation.relative, err)
		}
		targetPath := filepath.Join(targetDir, filepath.FromSlash(operation.relative))
		info, err := os.Lstat(targetPath)
		switch {
		case !operation.targetExists && errors.Is(err, os.ErrNotExist):
		case !operation.targetExists:
			if err != nil {
				return fmt.Errorf("inspect merge target path %s: %w", operation.relative, err)
			}
			return fmt.Errorf("merge target changed at %s", operation.relative)
		case err != nil:
			return fmt.Errorf("inspect merge target path %s: %w", operation.relative, err)
		case entryType(info) != operation.targetType:
			return fmt.Errorf("merge target type changed at %s", operation.relative)
		}
	}
	for _, item := range plan.mergedDirectories {
		info, err := os.Lstat(filepath.Join(targetDir, filepath.FromSlash(item.name)))
		if err != nil {
			return fmt.Errorf("inspect merged directory %s: %w", item.name, err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("merged path %s is no longer a directory", item.name)
		}
	}
	return nil
}

func safeRelativePath(value string) bool {
	return value != "" &&
		value != "." &&
		!path.IsAbs(value) &&
		value != ".." &&
		!strings.HasPrefix(value, "../")
}

func rejectSymlinkAncestors(targetDir, relative string) error {
	parts := strings.Split(filepath.FromSlash(relative), string(filepath.Separator))
	current := targetDir
	for _, part := range parts[:len(parts)-1] {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return fmt.Errorf("inspect merge target ancestor %s: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("merge path %s traverses target symbolic link %s", relative, current)
		}
		if !info.IsDir() {
			return fmt.Errorf("merge path %s traverses non-directory %s", relative, current)
		}
	}
	return nil
}

func applyMergeDirectoryMetadata(metadata []directoryMetadata) error {
	for index := len(metadata) - 1; index >= 0; index-- {
		item := metadata[index]
		if err := applyDirectoryMetadata(item.path, item); err != nil {
			return err
		}
	}
	return nil
}

func rollbackMergeTransaction(mainErr error, transaction *contentTransaction, applied []appliedMergeOperation, original []directoryMetadata) error {
	targetDir := filepath.Dir(transaction.root)
	var rollbackErrors []error
	for index := len(applied) - 1; index >= 0; index-- {
		item := applied[index]
		targetPath := filepath.Join(targetDir, filepath.FromSlash(item.operation.relative))
		stagePath := filepath.Join(transaction.stage, filepath.FromSlash(item.operation.relative))
		backupPath := filepath.Join(transaction.backup, filepath.FromSlash(item.operation.relative))
		if item.installed {
			if err := transaction.ops.Rename(targetPath, stagePath); err != nil {
				rollbackErrors = append(rollbackErrors, fmt.Errorf("move new path %s back to stage: %w", item.operation.relative, err))
			}
		}
		if item.backedUp {
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
				rollbackErrors = append(rollbackErrors, fmt.Errorf("create rollback parent for %s: %w", item.operation.relative, err))
			} else if err := transaction.ops.Rename(backupPath, targetPath); err != nil {
				rollbackErrors = append(rollbackErrors, fmt.Errorf("restore path %s from backup: %w", item.operation.relative, err))
			}
		}
	}
	if len(rollbackErrors) == 0 {
		if err := transaction.ops.RemoveAll(transaction.root); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("clean rollback transaction: %w", err))
		}
	}
	if err := restoreDirectoryMetadata(original); err != nil {
		rollbackErrors = append(rollbackErrors, err)
	}
	if len(rollbackErrors) > 0 {
		return errors.Join(append([]error{mainErr}, rollbackErrors...)...)
	}
	return mainErr
}

func validateMergeMountConflicts(targetDir string, events []RestoreEvent) error {
	inspection, err := InspectRestoreTarget(targetDir)
	if err != nil {
		return err
	}
	return validateMergeMountConflictsWithMounts(targetDir, events, inspection.NestedMountPoints)
}

func validateMergeMountConflictsWithMounts(targetDir string, events []RestoreEvent, nestedMountPoints []string) error {
	canonicalTarget, err := canonicalRestorePath(targetDir)
	if err != nil {
		return err
	}
	for _, event := range events {
		for _, mountPoint := range nestedMountPoints {
			relative, err := filepath.Rel(canonicalTarget, mountPoint)
			if err != nil {
				return fmt.Errorf("resolve nested mount point %s: %w", mountPoint, err)
			}
			mountRelative := filepath.ToSlash(relative)
			if pathWithin(mountRelative, event.Path) || pathWithin(event.Path, mountRelative) {
				return fmt.Errorf("archive path %s conflicts with nested mount point %s", event.Path, mountPoint)
			}
		}
	}
	return nil
}

func notifyEvents(events []RestoreEvent, onItem func(RestoreEvent)) {
	if onItem == nil {
		return
	}
	for _, event := range events {
		onItem(event)
	}
}

func collectNewEvents(stage string) ([]RestoreEvent, error) {
	var events []RestoreEvent
	entries, err := os.ReadDir(stage)
	if err != nil {
		return nil, fmt.Errorf("read restore candidate: %w", err)
	}
	for _, entry := range entries {
		if isTransactionName(entry.Name()) {
			continue
		}
		plan := mergePlan{}
		if err := appendStageEvents(filepath.Join(stage, entry.Name()), entry.Name(), RestoreActionNew, &plan); err != nil {
			return nil, err
		}
		events = append(events, plan.events...)
	}
	return events, nil
}
