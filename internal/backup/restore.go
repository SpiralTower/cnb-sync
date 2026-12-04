package backup

import (
	"archive/tar"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"filippo.io/age"
	"golang.org/x/sys/unix"
)

type directoryEntryMetadata struct {
	name    string
	mode    os.FileMode
	modTime time.Time
}

type RestoreMode string

const (
	RestoreReplace RestoreMode = "replace"
	RestoreMerge   RestoreMode = "merge"
)

type RestoreAction string

const (
	RestoreActionNew       RestoreAction = "new"
	RestoreActionOverwrite RestoreAction = "overwrite"
	RestoreActionMerge     RestoreAction = "merge"
)

type RestoreEvent struct {
	Path   string
	Action RestoreAction
}

type RestoreOptions struct {
	Mode   RestoreMode
	OnItem func(RestoreEvent)
}

type archiveManifest struct {
	directories []directoryEntryMetadata
}

// Restore decrypts and restores targetDir according to options.
func Restore(encryptedPath, targetDir, password string, options RestoreOptions) error {
	if password == "" {
		return errors.New("archive password is required")
	}
	targetDir = filepath.Clean(targetDir)
	if !filepath.IsAbs(targetDir) || targetDir == "/" {
		return errors.New("restore target must be an absolute path other than /")
	}
	if options.Mode != RestoreReplace && options.Mode != RestoreMerge {
		return fmt.Errorf("unsupported restore mode %q", options.Mode)
	}

	inspection, err := InspectRestoreTarget(targetDir)
	if err != nil {
		return err
	}
	if err := inspection.Validate(options.Mode); err != nil {
		return err
	}

	parent := filepath.Dir(targetDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("create restore parent: %w", err)
	}

	if options.Mode == RestoreMerge && inspection.Exists {
		return restoreMerge(encryptedPath, targetDir, password, options.OnItem, osDirectoryOps{})
	}
	if options.Mode == RestoreReplace && inspection.IsMountPoint {
		return restoreMountPointReplace(encryptedPath, targetDir, password, osDirectoryOps{})
	}

	candidate, err := os.MkdirTemp(parent, "."+filepath.Base(targetDir)+".restore-*")
	if err != nil {
		return fmt.Errorf("create restore candidate: %w", err)
	}
	defer os.RemoveAll(candidate)

	if err := ExtractTo(encryptedPath, candidate, password); err != nil {
		return err
	}
	if options.Mode == RestoreMerge {
		events, err := collectNewEvents(candidate)
		if err != nil {
			return err
		}
		if err := swapDirectory(candidate, targetDir, osDirectoryOps{}); err != nil {
			return err
		}
		notifyEvents(events, options.OnItem)
		return nil
	}

	if err := swapDirectory(candidate, targetDir, osDirectoryOps{}); err != nil {
		if !errors.Is(err, unix.EBUSY) {
			return err
		}
		refreshed, inspectErr := InspectRestoreTarget(targetDir)
		if inspectErr != nil {
			return err
		}
		if !refreshed.IsMountPoint {
			return err
		}
		if err := os.RemoveAll(candidate); err != nil {
			return fmt.Errorf("discard parent-directory restore candidate after EBUSY: %w", err)
		}
		return restoreMountPointReplace(encryptedPath, targetDir, password, osDirectoryOps{})
	}
	return nil
}

// ExtractTo validates and extracts an archive into an existing empty directory.
func ExtractTo(encryptedPath, destination, password string) error {
	return extractTo(encryptedPath, destination, password, nil)
}

func extractTo(encryptedPath, destination, password string, manifest *archiveManifest) error {
	if password == "" {
		return errors.New("archive password is required")
	}
	encrypted, err := os.Open(encryptedPath)
	if err != nil {
		return fmt.Errorf("open encrypted archive: %w", err)
	}
	defer encrypted.Close()

	identity, err := age.NewScryptIdentity(password)
	if err != nil {
		return fmt.Errorf("create decryption identity: %w", err)
	}
	decrypted, err := age.Decrypt(encrypted, identity)
	if err != nil {
		return fmt.Errorf("decrypt archive: %w", err)
	}
	gzipReader, err := gzip.NewReader(decrypted)
	if err != nil {
		return fmt.Errorf("open gzip archive: %w", err)
	}

	root, err := os.OpenRoot(destination)
	if err != nil {
		return fmt.Errorf("open extraction directory: %w", err)
	}
	defer root.Close()

	tarReader := tar.NewReader(gzipReader)
	rootName := ""
	directories := make([]directoryEntryMetadata, 0)
	created := make(map[string]struct{})
	explicit := make(map[string]struct{})
	symlinks := make(map[string]struct{})

	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar archive: %w", err)
		}
		cleanName, nameRoot, relative, err := safeArchiveName(header.Name)
		if err != nil {
			return err
		}
		if rootName == "" {
			rootName = nameRoot
			if relative != "" || header.Typeflag != tar.TypeDir {
				return errors.New("archive must begin with its top-level directory")
			}
		}
		if nameRoot != rootName {
			return errors.New("archive contains multiple top-level directories")
		}
		if _, duplicate := explicit[cleanName]; duplicate {
			return fmt.Errorf("archive contains duplicate path %s", cleanName)
		}
		if containsTransactionPath(cleanName) {
			return fmt.Errorf("archive contains reserved transaction path %s", cleanName)
		}
		explicit[cleanName] = struct{}{}
		if cleanName == rootName && header.Typeflag != tar.TypeDir {
			return errors.New("archive top-level entry is not a directory")
		}
		if relative != "" && hasSymlinkAncestor(relative, symlinks) {
			return fmt.Errorf("archive path traverses a symbolic link: %s", cleanName)
		}

		mode := tarMode(header.Mode)
		switch header.Typeflag {
		case tar.TypeDir:
			if relative == "" {
				directories = append(directories, directoryEntryMetadata{name: ".", mode: mode, modTime: header.ModTime})
				continue
			}
			if _, ok := created[relative]; !ok {
				if err := root.MkdirAll(relative, 0o755); err != nil {
					return fmt.Errorf("create archive directory %s: %w", relative, err)
				}
				created[relative] = struct{}{}
			}
			directories = append(directories, directoryEntryMetadata{name: relative, mode: mode, modTime: header.ModTime})
		case tar.TypeReg, tar.TypeRegA:
			if header.Size < 0 {
				return fmt.Errorf("archive file %s has a negative size", relative)
			}
			if relative == "" {
				return errors.New("archive root cannot be a regular file")
			}
			if err := root.MkdirAll(path.Dir(relative), 0o755); err != nil {
				return fmt.Errorf("create parent for %s: %w", relative, err)
			}
			file, err := root.OpenFile(relative, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return fmt.Errorf("create restored file %s: %w", relative, err)
			}
			_, copyErr := io.CopyN(file, tarReader, header.Size)
			closeErr := file.Close()
			if copyErr != nil {
				return fmt.Errorf("extract restored file %s: %w", relative, copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("close restored file %s: %w", relative, closeErr)
			}
			if err := root.Chmod(relative, mode); err != nil {
				return fmt.Errorf("restore permissions for %s: %w", relative, err)
			}
			if !header.ModTime.IsZero() {
				if err := root.Chtimes(relative, header.ModTime, header.ModTime); err != nil {
					return fmt.Errorf("restore timestamps for %s: %w", relative, err)
				}
			}
		case tar.TypeSymlink:
			if relative == "" {
				return errors.New("archive root cannot be a symbolic link")
			}
			if err := validateArchiveSymlink(relative, header.Linkname); err != nil {
				return fmt.Errorf("unsafe archive symlink %s: %w", relative, err)
			}
			if err := root.MkdirAll(path.Dir(relative), 0o755); err != nil {
				return fmt.Errorf("create parent for symlink %s: %w", relative, err)
			}
			if err := root.Symlink(header.Linkname, relative); err != nil {
				return fmt.Errorf("create restored symlink %s: %w", relative, err)
			}
			symlinks[relative] = struct{}{}
			if !header.ModTime.IsZero() {
				timestamp := unix.NsecToTimespec(header.ModTime.UnixNano())
				fullPath := filepath.Join(destination, filepath.FromSlash(relative))
				if err := unix.UtimesNanoAt(unix.AT_FDCWD, fullPath, []unix.Timespec{timestamp, timestamp}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
					return fmt.Errorf("restore timestamps for symlink %s: %w", relative, err)
				}
			}
		default:
			return fmt.Errorf("unsupported tar entry type %d at %s", header.Typeflag, cleanName)
		}
	}
	if rootName == "" {
		return errors.New("archive is empty")
	}

	for i := len(directories) - 1; i >= 0; i-- {
		entry := directories[i]
		if err := root.Chmod(entry.name, entry.mode); err != nil {
			return fmt.Errorf("restore directory permissions for %s: %w", entry.name, err)
		}
		if !entry.modTime.IsZero() {
			if err := root.Chtimes(entry.name, entry.modTime, entry.modTime); err != nil {
				return fmt.Errorf("restore directory timestamps for %s: %w", entry.name, err)
			}
		}
	}

	if _, err := io.Copy(io.Discard, gzipReader); err != nil {
		return fmt.Errorf("verify gzip checksum: %w", err)
	}
	if err := gzipReader.Close(); err != nil {
		return fmt.Errorf("close gzip archive: %w", err)
	}
	if manifest != nil {
		manifest.directories = append([]directoryEntryMetadata(nil), directories...)
	}
	return nil
}

func hasSymlinkAncestor(relative string, symlinks map[string]struct{}) bool {
	for parent := path.Dir(relative); parent != "."; parent = path.Dir(parent) {
		if _, ok := symlinks[parent]; ok {
			return true
		}
	}
	return false
}

func safeArchiveName(name string) (clean, root, relative string, err error) {
	if name == "" || strings.ContainsRune(name, '\x00') {
		return "", "", "", errors.New("archive contains an empty or invalid path")
	}
	// Backslashes are literal filename characters on this Linux-only tool.
	if path.IsAbs(name) {
		return "", "", "", fmt.Errorf("archive path is absolute: %s", name)
	}
	clean = path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", "", "", fmt.Errorf("unsafe archive path: %s", name)
	}
	parts := strings.Split(clean, "/")
	root = parts[0]
	if len(parts) > 1 {
		relative = strings.Join(parts[1:], "/")
	}
	return clean, root, relative, nil
}

func validateArchiveSymlink(relative, target string) error {
	if target == "" || path.IsAbs(target) || strings.ContainsRune(target, '\x00') {
		return errors.New("empty, absolute, or invalid link target")
	}
	resolved := path.Clean(path.Join(path.Dir(relative), target))
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return errors.New("link target escapes restored directory")
	}
	return nil
}

func tarMode(mode int64) os.FileMode {
	value := os.FileMode(mode & 0o777)
	if mode&0o4000 != 0 {
		value |= os.ModeSetuid
	}
	if mode&0o2000 != 0 {
		value |= os.ModeSetgid
	}
	if mode&0o1000 != 0 {
		value |= os.ModeSticky
	}
	return value
}

type directoryOps interface {
	Lstat(string) (os.FileInfo, error)
	Rename(string, string) error
	RemoveAll(string) error
}

type osDirectoryOps struct{}

func (osDirectoryOps) Lstat(name string) (os.FileInfo, error) { return os.Lstat(name) }
func (osDirectoryOps) Rename(oldpath, newpath string) error   { return os.Rename(oldpath, newpath) }
func (osDirectoryOps) RemoveAll(name string) error            { return os.RemoveAll(name) }

func swapDirectory(candidate, target string, ops directoryOps) error {
	backup := filepath.Join(filepath.Dir(target), "."+filepath.Base(target)+".backup-"+randomSuffix())
	_, statErr := ops.Lstat(target)
	hadTarget := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("inspect existing restore target: %w", statErr)
	}

	if hadTarget {
		if err := ops.Rename(target, backup); err != nil {
			return fmt.Errorf("move existing restore target aside: %w", err)
		}
	}
	if err := ops.Rename(candidate, target); err != nil {
		if hadTarget {
			if rollbackErr := ops.Rename(backup, target); rollbackErr != nil {
				return fmt.Errorf("move restored candidate into place: %w; rollback failed: %v", err, rollbackErr)
			}
		}
		return fmt.Errorf("move restored candidate into place: %w", err)
	}
	if hadTarget {
		if err := ops.RemoveAll(backup); err != nil {
			return fmt.Errorf("restore completed but removing previous directory failed: %w", err)
		}
	}
	return nil
}

func randomSuffix() string {
	data := make([]byte, 8)
	if _, err := rand.Read(data); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(data)
}
