package backup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const transactionPrefix = ".cnb-sync-txn-"

type contentTransaction struct {
	root   string
	stage  string
	backup string
	ops    directoryOps
}

type directoryMetadata struct {
	name    string
	path    string
	mode    os.FileMode
	modTime time.Time
}

func newContentTransaction(target string, ops directoryOps) (*contentTransaction, error) {
	root, err := os.MkdirTemp(target, transactionPrefix)
	if err != nil {
		return nil, fmt.Errorf("create restore transaction: %w", err)
	}
	transaction := &contentTransaction{
		root:   root,
		stage:  filepath.Join(root, "stage"),
		backup: filepath.Join(root, "backup"),
		ops:    ops,
	}
	if err := os.Mkdir(transaction.stage, 0o700); err != nil {
		_ = ops.RemoveAll(root)
		return nil, fmt.Errorf("create restore transaction stage: %w", err)
	}
	if err := os.Mkdir(transaction.backup, 0o700); err != nil {
		_ = ops.RemoveAll(root)
		return nil, fmt.Errorf("create restore transaction backup: %w", err)
	}
	return transaction, nil
}

func restoreMountPointReplace(encryptedPath, targetDir, password string, ops directoryOps) error {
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

	if err := ExtractTo(encryptedPath, transaction.stage, password); err != nil {
		cleanupTransaction = false
		return finishFailedTransaction(err, transaction, []directoryMetadata{originalRoot})
	}
	stageRoot, err := snapshotDirectory(transaction.stage, ".")
	if err != nil {
		cleanupTransaction = false
		return finishFailedTransaction(err, transaction, []directoryMetadata{originalRoot})
	}

	oldEntries, err := restoreTopLevelEntries(targetDir, transaction.root)
	if err != nil {
		cleanupTransaction = false
		return finishFailedTransaction(err, transaction, []directoryMetadata{originalRoot})
	}
	newEntries, err := restoreTopLevelEntries(transaction.stage, "")
	if err != nil {
		cleanupTransaction = false
		return finishFailedTransaction(err, transaction, []directoryMetadata{originalRoot})
	}

	var movedOld []string
	var installed []string
	for _, name := range oldEntries {
		if err := ops.Rename(filepath.Join(targetDir, name), filepath.Join(transaction.backup, name)); err != nil {
			mainErr := fmt.Errorf("back up top-level entry %s: %w", name, err)
			cleanupTransaction = false
			return rollbackReplaceTransaction(mainErr, transaction, movedOld, installed, originalRoot)
		}
		movedOld = append(movedOld, name)
	}
	for _, name := range newEntries {
		if err := ops.Rename(filepath.Join(transaction.stage, name), filepath.Join(targetDir, name)); err != nil {
			mainErr := fmt.Errorf("install top-level entry %s: %w", name, err)
			cleanupTransaction = false
			return rollbackReplaceTransaction(mainErr, transaction, movedOld, installed, originalRoot)
		}
		installed = append(installed, name)
	}
	if err := applyDirectoryMetadata(targetDir, stageRoot); err != nil {
		cleanupTransaction = false
		return rollbackReplaceTransaction(err, transaction, movedOld, installed, originalRoot)
	}

	if err := ops.RemoveAll(transaction.root); err != nil {
		cleanupTransaction = false
		return fmt.Errorf("restore completed but transaction cleanup failed: %w", err)
	}
	cleanupTransaction = false
	if err := applyDirectoryMetadata(targetDir, stageRoot); err != nil {
		return fmt.Errorf("restore completed but final directory metadata failed: %w", err)
	}
	return nil
}

func finishPreTransactionFailure(mainErr error, original directoryMetadata) error {
	if rollbackErr := restoreDirectoryMetadata([]directoryMetadata{original}); rollbackErr != nil {
		return errors.Join(mainErr, fmt.Errorf("rollback failed: %w", rollbackErr))
	}
	return mainErr
}

func finishFailedTransaction(mainErr error, transaction *contentTransaction, originals []directoryMetadata) error {
	cleanupErr := transaction.ops.RemoveAll(transaction.root)
	metadataErr := restoreDirectoryMetadata(originals)
	var rollbackErrors []error
	if cleanupErr != nil {
		rollbackErrors = append(rollbackErrors, fmt.Errorf("remove failed transaction: %w", cleanupErr))
	}
	if metadataErr != nil {
		rollbackErrors = append(rollbackErrors, metadataErr)
	}
	if len(rollbackErrors) > 0 {
		return errors.Join(append([]error{mainErr}, rollbackErrors...)...)
	}
	return mainErr
}

func rollbackReplaceTransaction(mainErr error, transaction *contentTransaction, movedOld, installed []string, originalRoot directoryMetadata) error {
	var rollbackErrors []error
	target := filepath.Dir(transaction.root)
	for index := len(installed) - 1; index >= 0; index-- {
		name := installed[index]
		if err := transaction.ops.Rename(
			filepath.Join(target, name),
			filepath.Join(transaction.stage, name),
		); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("remove installed entry %s: %w", name, err))
		}
	}
	for index := len(movedOld) - 1; index >= 0; index-- {
		name := movedOld[index]
		if err := transaction.ops.Rename(filepath.Join(transaction.backup, name), filepath.Join(target, name)); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("restore entry %s: %w", name, err))
		}
	}

	if len(rollbackErrors) == 0 {
		if err := transaction.ops.RemoveAll(transaction.root); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("clean rollback transaction: %w", err))
		}
	}
	if err := restoreDirectoryMetadata([]directoryMetadata{originalRoot}); err != nil {
		rollbackErrors = append(rollbackErrors, err)
	}
	if len(rollbackErrors) > 0 {
		return errors.Join(append([]error{mainErr}, rollbackErrors...)...)
	}
	return mainErr
}

func restoreTopLevelEntries(directory, transactionDir string) ([]string, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, fmt.Errorf("list restore directory %s: %w", directory, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if isTransactionName(name) || name == filepath.Base(transactionDir) {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

func snapshotDirectory(path, name string) (directoryMetadata, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return directoryMetadata{}, fmt.Errorf("inspect directory metadata for %s: %w", path, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return directoryMetadata{}, fmt.Errorf("%s is not a directory", path)
	}
	return directoryMetadata{
		name:    name,
		path:    path,
		mode:    info.Mode(),
		modTime: info.ModTime(),
	}, nil
}

func applyDirectoryMetadata(path string, metadata directoryMetadata) error {
	if err := os.Chmod(path, metadata.mode); err != nil {
		return fmt.Errorf("restore directory permissions for %s: %w", path, err)
	}
	if !metadata.modTime.IsZero() {
		if err := os.Chtimes(path, metadata.modTime, metadata.modTime); err != nil {
			return fmt.Errorf("restore directory timestamps for %s: %w", path, err)
		}
	}
	return nil
}

func restoreDirectoryMetadata(metadata []directoryMetadata) error {
	var restoreErrors []error
	for index := len(metadata) - 1; index >= 0; index-- {
		item := metadata[index]
		if err := applyDirectoryMetadata(item.path, item); err != nil {
			restoreErrors = append(restoreErrors, err)
		}
	}
	if len(restoreErrors) > 0 {
		return errors.Join(restoreErrors...)
	}
	return nil
}

func entryType(info fs.FileInfo) fs.FileMode {
	return info.Mode().Type()
}
