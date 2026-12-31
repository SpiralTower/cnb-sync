package backup

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const mountInfoPath = "/proc/self/mountinfo"

type RestoreTargetInspection struct {
	Exists            bool
	IsDirectory       bool
	IsSymlink         bool
	IsMountPoint      bool
	NestedMountPoints []string
	Strategies        []RestoreMode
}

func (i RestoreTargetInspection) Validate(mode RestoreMode) error {
	return i.validate(mode, false)
}

// ValidateWithRules permits a nested mount point during replace because path
// rules can preserve it. The restore planner still rejects every operation
// that would write through that mount.
func (i RestoreTargetInspection) ValidateWithRules(mode RestoreMode) error {
	return i.validate(mode, true)
}

func (i RestoreTargetInspection) validate(mode RestoreMode, allowNestedMounts bool) error {
	switch mode {
	case RestoreReplace:
		if len(i.NestedMountPoints) > 0 && !allowNestedMounts {
			return fmt.Errorf("restore target contains nested mount points: %s",
				strings.Join(i.NestedMountPoints, ", "))
		}
		if i.IsMountPoint && i.IsSymlink {
			return errors.New("mount-point restore target must not be a symbolic link")
		}
		if i.IsMountPoint && !i.IsDirectory {
			return errors.New("mount-point restore target must be a directory")
		}
	case RestoreMerge, RestoreKeep:
		if i.IsSymlink {
			return fmt.Errorf("%s restore target must not be a symbolic link", mode)
		}
		if i.Exists && !i.IsDirectory {
			return fmt.Errorf("%s restore target must be a directory", mode)
		}
	default:
		return fmt.Errorf("unsupported restore mode %q", mode)
	}
	return nil
}

// InspectRestoreTarget reports the safety-relevant state of a restore target.
func InspectRestoreTarget(targetDir string) (RestoreTargetInspection, error) {
	targetDir = filepath.Clean(targetDir)
	if !filepath.IsAbs(targetDir) || targetDir == "/" {
		return RestoreTargetInspection{}, errors.New("restore target must be an absolute path other than /")
	}
	file, err := os.Open(mountInfoPath)
	if err != nil {
		return RestoreTargetInspection{}, fmt.Errorf("open mount information: %w", err)
	}
	defer file.Close()
	mounts, err := parseMountInfo(file)
	if err != nil {
		return RestoreTargetInspection{}, err
	}
	return inspectRestoreTarget(targetDir, mounts)
}

func inspectRestoreTarget(targetDir string, mounts map[string]struct{}) (RestoreTargetInspection, error) {
	targetDir, err := canonicalRestorePath(targetDir)
	if err != nil {
		return RestoreTargetInspection{}, err
	}
	inspection := RestoreTargetInspection{}
	info, err := os.Lstat(targetDir)
	switch {
	case err == nil:
		inspection.Exists = true
		inspection.IsDirectory = info.IsDir()
		inspection.IsSymlink = info.Mode()&os.ModeSymlink != 0
	case errors.Is(err, os.ErrNotExist):
	default:
		return RestoreTargetInspection{}, fmt.Errorf("inspect restore target: %w", err)
	}

	_, inspection.IsMountPoint = mounts[targetDir]
	for mountPoint := range mounts {
		if mountPoint != targetDir && pathWithin(targetDir, mountPoint) {
			inspection.NestedMountPoints = append(inspection.NestedMountPoints, mountPoint)
		}
	}
	sort.Strings(inspection.NestedMountPoints)

	inspection.Strategies = append(inspection.Strategies, RestoreReplace)
	if !inspection.IsSymlink && (!inspection.Exists || inspection.IsDirectory) {
		inspection.Strategies = append(inspection.Strategies, RestoreMerge)
		inspection.Strategies = append(inspection.Strategies, RestoreKeep)
	}
	return inspection, nil
}

func parseMountInfo(reader io.Reader) (map[string]struct{}, error) {
	mounts := make(map[string]struct{})
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		fields := strings.Fields(line)
		if len(fields) < 6 {
			return nil, fmt.Errorf("invalid mountinfo line: %q", line)
		}
		separator := -1
		for index, field := range fields {
			if field == "-" {
				separator = index
				break
			}
		}
		if separator < 6 || separator+3 >= len(fields) {
			return nil, fmt.Errorf("invalid mountinfo separator: %q", line)
		}
		mountPoint, err := unescapeMountInfoPath(fields[4])
		if err != nil {
			return nil, fmt.Errorf("parse mount point %q: %w", fields[4], err)
		}
		if !filepath.IsAbs(mountPoint) {
			return nil, fmt.Errorf("mount point is not absolute: %q", mountPoint)
		}
		mounts[filepath.Clean(mountPoint)] = struct{}{}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read mount information: %w", err)
	}
	return mounts, nil
}

func unescapeMountInfoPath(value string) (string, error) {
	var builder strings.Builder
	for index := 0; index < len(value); index++ {
		if value[index] != '\\' {
			builder.WriteByte(value[index])
			continue
		}
		if index+3 >= len(value) {
			builder.WriteByte(value[index])
			continue
		}
		octal := value[index+1 : index+4]
		number, err := strconv.ParseUint(octal, 8, 8)
		if err != nil {
			builder.WriteByte(value[index])
			continue
		}
		builder.WriteByte(byte(number))
		index += 3
	}
	return builder.String(), nil
}

func canonicalRestorePath(value string) (string, error) {
	value = filepath.Clean(value)
	if !filepath.IsAbs(value) || value == "/" {
		return "", errors.New("restore target must be an absolute path other than /")
	}
	resolvedParent, err := resolveExistingPath(filepath.Dir(value))
	if err != nil {
		return "", fmt.Errorf("resolve restore target parent: %w", err)
	}
	return filepath.Join(resolvedParent, filepath.Base(value)), nil
}

func resolveExistingPath(value string) (string, error) {
	current := filepath.Clean(value)
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for index := len(missing) - 1; index >= 0; index-- {
				resolved = filepath.Join(resolved, missing[index])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}

func pathWithin(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

func containsTransactionPath(name string) bool {
	for _, component := range strings.Split(name, "/") {
		if isTransactionName(component) {
			return true
		}
	}
	return false
}

func isTransactionName(name string) bool {
	return strings.HasPrefix(name, transactionPrefix)
}
