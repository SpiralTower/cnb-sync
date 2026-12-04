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
