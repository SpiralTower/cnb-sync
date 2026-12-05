package backup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"golang.org/x/sys/unix"
)

const transactionPrefix = ".cnb-sync-txn-"

type contentTransaction struct {
	root   string
	stage  string
	backup string
	ops    directoryOps
}

type directoryMetadata struct {
	name     string
	path     string
	metadata fileMetadata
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
	metadata, err := readFileMetadata(path)
	if err != nil {
		return directoryMetadata{}, fmt.Errorf("inspect directory metadata for %s: %w", path, err)
	}
	if metadata.rawMode&unix.S_IFMT != unix.S_IFDIR {
		return directoryMetadata{}, fmt.Errorf("%s is not a directory", path)
	}
	return directoryMetadata{
		name:     name,
		path:     path,
		metadata: metadata,
	}, nil
}

func applyDirectoryMetadata(path string, metadata directoryMetadata) error {
	return applyFileMetadata(path, metadata.metadata, false)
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
