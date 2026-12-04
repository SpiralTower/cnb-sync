package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"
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
	Target string
	Path   string
	Action RestoreAction
}

type RestoreOptions struct {
	Mode   RestoreMode
	OnItem func(RestoreEvent)

	ops    directoryOps
	mounts map[string]struct{}
}

type archiveBundle struct {
	root        string
	manifest    archiveManifest
	sourceTrees []string
}

type preparedTargetRestore struct {
	target       string
	mode         RestoreMode
	inspection   RestoreTargetInspection
	ops          directoryOps
	root         string
	stage        string
	backup       string
	originalRoot directoryMetadata
	replacement  directoryMetadata
	originalDirs []directoryMetadata
	plan         mergePlan
	appliedMerge []appliedMergeOperation
	movedOld     []string
	installed    []string
	oldReplaced  bool
	newInstalled bool
	events       []RestoreEvent
}

// Restore decrypts and restores the ordered target directories according to
// options. The archive manifest must exactly match targetDirs.
func Restore(encryptedPath string, targetDirs []string, password string, options RestoreOptions) error {
	if password == "" {
		return errors.New("archive password is required")
	}
	if options.Mode != RestoreReplace && options.Mode != RestoreMerge {
		return fmt.Errorf("unsupported restore mode %q", options.Mode)
	}
	targetDirs, err := normalizeRestoreTargets(targetDirs)
	if err != nil {
		return err
	}
	bundle, err := extractArchiveBundle(encryptedPath, password)
	if err != nil {
		return err
	}
	defer os.RemoveAll(bundle.root)
	if !slices.Equal(bundle.manifest.SourceDirs, targetDirs) {
		return fmt.Errorf("archive source directories do not match profile: archive %v, profile %v", bundle.manifest.SourceDirs, targetDirs)
	}

	inspections := make([]RestoreTargetInspection, len(targetDirs))
	for i, target := range targetDirs {
		var inspection RestoreTargetInspection
		if options.mounts == nil {
			inspection, err = InspectRestoreTarget(target)
		} else {
			inspection, err = inspectRestoreTarget(target, options.mounts)
		}
		if err != nil {
			return fmt.Errorf("inspect restore target %s: %w", target, err)
		}
		if err := inspection.Validate(options.Mode); err != nil {
			return fmt.Errorf("restore target %s: %w", target, err)
		}
		inspections[i] = inspection
	}
	for i, target := range targetDirs {
		if !inspections[i].IsMountPoint {
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return fmt.Errorf("create restore parent for %s: %w", target, err)
			}
		}
	}

	ops := options.ops
	if ops == nil {
		ops = osDirectoryOps{}
	}
	prepared := make([]*preparedTargetRestore, len(targetDirs))
	for i, target := range targetDirs {
		item, err := prepareTargetRestore(target, bundle.sourceTrees[i], options.Mode, inspections[i], ops)
		if err != nil {
			prepareErr := fmt.Errorf("prepare restore target %s: %w", target, err)
			var cleanupErrors []error
			for _, pending := range prepared {
				if pending != nil {
					if cleanupErr := pending.discard(); cleanupErr != nil {
						cleanupErrors = append(cleanupErrors, cleanupErr)
					}
				}
			}
			if len(cleanupErrors) > 0 {
				return errors.Join(append([]error{prepareErr}, cleanupErrors...)...)
			}
			return prepareErr
		}
		prepared[i] = item
	}

	for i, item := range prepared {
		if err := item.apply(); err != nil {
			mainErr := fmt.Errorf("restore target %s: %w", item.target, err)
			rollbackErrors := make([]error, 0)
			for rollbackIndex := i; rollbackIndex >= 0; rollbackIndex-- {
				if rollbackErr := prepared[rollbackIndex].rollback(); rollbackErr != nil {
					rollbackErrors = append(rollbackErrors, rollbackErr)
				}
			}
			for cleanupIndex := i + 1; cleanupIndex < len(prepared); cleanupIndex++ {
				if cleanupErr := prepared[cleanupIndex].discard(); cleanupErr != nil {
					rollbackErrors = append(rollbackErrors, cleanupErr)
				}
			}
			if len(rollbackErrors) > 0 {
				return errors.Join(append([]error{mainErr}, rollbackErrors...)...)
			}
			return mainErr
		}
	}

	var cleanupErrors []error
	for _, item := range prepared {
		if err := item.commit(); err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
	}
	if len(cleanupErrors) > 0 {
		return errors.Join(cleanupErrors...)
	}
	for _, item := range prepared {
		for _, event := range item.events {
			if options.OnItem != nil {
				options.OnItem(event)
			}
		}
	}
	return nil
}

func normalizeRestoreTargets(targetDirs []string) ([]string, error) {
	if len(targetDirs) == 0 {
		return nil, errors.New("at least one restore target is required")
	}
	result := make([]string, len(targetDirs))
	for i, target := range targetDirs {
		if target == "" {
			return nil, fmt.Errorf("restore target[%d] must not be empty", i)
		}
		target = filepath.Clean(target)
		if !filepath.IsAbs(target) || target == "/" {
			return nil, fmt.Errorf("restore target[%d] must be an absolute path other than /", i)
		}
		for previous := 0; previous < i; previous++ {
			if archivePathWithin(result[previous], target) || archivePathWithin(target, result[previous]) {
				return nil, fmt.Errorf("restore targets must not be equal or nested: %s and %s", result[previous], target)
			}
		}
		result[i] = target
	}
	return result, nil
}

func extractArchiveBundle(encryptedPath, password string) (*archiveBundle, error) {
	root, err := os.MkdirTemp(filepath.Dir(encryptedPath), ".restore-bundle-*")
	if err != nil {
		return nil, fmt.Errorf("create archive bundle: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(root)
		}
	}()
	if err := ExtractTo(encryptedPath, root, password); err != nil {
		return nil, err
	}
	manifest, err := readArchiveManifest(filepath.Join(root, archiveManifestName))
	if err != nil {
		return nil, err
	}
	sourceTrees, err := validateExtractedArchive(root, manifest)
	if err != nil {
		return nil, err
	}
	cleanup = false
	return &archiveBundle{root: root, manifest: manifest, sourceTrees: sourceTrees}, nil
}

func readArchiveManifest(name string) (archiveManifest, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return archiveManifest{}, fmt.Errorf("inspect archive manifest: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return archiveManifest{}, errors.New("archive manifest must be a regular file")
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return archiveManifest{}, fmt.Errorf("read archive manifest: %w", err)
	}
	var manifest archiveManifest
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&manifest); err != nil {
		return archiveManifest{}, fmt.Errorf("parse archive manifest: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple YAML documents are not supported")
		}
		return archiveManifest{}, fmt.Errorf("parse archive manifest: %w", err)
	}
	if manifest.Version != archiveManifestVersion {
		return archiveManifest{}, fmt.Errorf("unsupported archive version %d", manifest.Version)
	}
	if manifest.Profile == "" {
		return archiveManifest{}, errors.New("archive manifest profile is required")
	}
	if err := validateManifestSourceDirs(manifest.SourceDirs); err != nil {
		return archiveManifest{}, fmt.Errorf("archive manifest source_dirs: %w", err)
	}
	return manifest, nil
}

func validateManifestSourceDirs(sourceDirs []string) error {
	if len(sourceDirs) == 0 {
		return errors.New("must contain at least one directory")
	}
	for i, sourceDir := range sourceDirs {
		if sourceDir == "" || filepath.Clean(sourceDir) != sourceDir {
			return fmt.Errorf("[%d] must be a normalized path", i)
		}
		if !filepath.IsAbs(sourceDir) || sourceDir == "/" {
			return fmt.Errorf("[%d] must be an absolute path other than /", i)
		}
		for previous := 0; previous < i; previous++ {
			if archivePathWithin(sourceDirs[previous], sourceDir) || archivePathWithin(sourceDir, sourceDirs[previous]) {
				return fmt.Errorf("directories must not be equal or nested: %s and %s", sourceDirs[previous], sourceDir)
			}
		}
	}
	return nil
}

func validateExtractedArchive(root string, manifest archiveManifest) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("list extracted archive: %w", err)
	}
	if len(entries) != 2 {
		return nil, fmt.Errorf("archive must contain exactly %s and sources/", archiveManifestName)
	}
	for _, entry := range entries {
		if entry.Name() != archiveManifestName && entry.Name() != "sources" {
			return nil, fmt.Errorf("archive contains unexpected top-level path %s", entry.Name())
		}
	}
	sourcesDir := filepath.Join(root, "sources")
	info, err := os.Lstat(sourcesDir)
	if err != nil {
		return nil, fmt.Errorf("inspect extracted sources directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("archive sources path must be a directory")
	}
	sourceEntries, err := os.ReadDir(sourcesDir)
	if err != nil {
		return nil, fmt.Errorf("list extracted source trees: %w", err)
	}
	if len(sourceEntries) != len(manifest.SourceDirs) {
		return nil, fmt.Errorf("archive has %d source trees for %d source directories", len(sourceEntries), len(manifest.SourceDirs))
	}
	result := make([]string, len(manifest.SourceDirs))
	for i := range manifest.SourceDirs {
		name := fmt.Sprintf("%04d", i)
		if sourceEntries[i].Name() != name {
			return nil, fmt.Errorf("archive source tree %d is %q, want %q", i, sourceEntries[i].Name(), name)
		}
		sourceTree := filepath.Join(sourcesDir, name)
		info, err := os.Lstat(sourceTree)
		if err != nil {
			return nil, fmt.Errorf("inspect archive source tree %s: %w", name, err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("archive source tree %s must be a directory", name)
		}
		result[i] = sourceTree
	}
	return result, nil
}

func prepareTargetRestore(target, sourceTree string, mode RestoreMode, inspection RestoreTargetInspection, ops directoryOps) (prepared *preparedTargetRestore, retErr error) {
	item := &preparedTargetRestore{
		target:     target,
		mode:       mode,
		inspection: inspection,
		ops:        ops,
	}
	if (mode == RestoreMerge && inspection.Exists) || (mode == RestoreReplace && inspection.IsMountPoint) {
		originalRoot, err := snapshotDirectory(target, ".")
		if err != nil {
			return nil, err
		}
		item.originalRoot = originalRoot
	}

	rootParent := filepath.Dir(target)
	rootPattern := "." + filepath.Base(target) + ".restore-*"
	if (mode == RestoreReplace && inspection.IsMountPoint) || (mode == RestoreMerge && inspection.Exists) {
		rootParent = target
		rootPattern = transactionPrefix
	}
	root, err := os.MkdirTemp(rootParent, rootPattern)
	if err != nil {
		return nil, fmt.Errorf("create restore transaction: %w", err)
	}
	item.root = root
	item.stage = filepath.Join(root, "stage")
	item.backup = filepath.Join(root, "backup")
	cleanup := true
	defer func() {
		if cleanup {
			var cleanupErrors []error
			if err := ops.RemoveAll(root); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("discard restore transaction: %w", err))
			}
			if item.originalRoot.path != "" {
				if err := applyDirectoryMetadata(target, item.originalRoot); err != nil {
					cleanupErrors = append(cleanupErrors, err)
				}
			}
			if len(cleanupErrors) > 0 {
				retErr = errors.Join(append([]error{retErr}, cleanupErrors...)...)
			}
		}
	}()
	if err := os.Mkdir(item.backup, 0o700); err != nil {
		return nil, fmt.Errorf("create restore backup: %w", err)
	}
	if err := copyTree(sourceTree, item.stage); err != nil {
		return nil, fmt.Errorf("prepare restore data: %w", err)
	}
	if mode == RestoreReplace && !inspection.IsMountPoint {
		cleanup = false
		return item, nil
	}
	if mode == RestoreMerge && !inspection.Exists {
		events, err := collectNewEvents(item.stage)
		if err != nil {
			return nil, err
		}
		setEventTargets(events, target)
		item.events = events
		cleanup = false
		return item, nil
	}
	if mode == RestoreMerge {
		plan, err := planMerge(item.stage, target)
		if err != nil {
			return nil, err
		}
		if err := validateMergeMountConflictsWithMounts(target, plan.events, inspection.NestedMountPoints); err != nil {
			return nil, err
		}
		item.plan = plan
		item.originalDirs, err = snapshotMergeDirectories(target, item.plan.mergedDirectories, item.originalRoot)
		if err != nil {
			return nil, err
		}
		if len(item.originalDirs) == 0 || item.originalDirs[0].name != "." {
			item.originalDirs = append([]directoryMetadata{item.originalRoot}, item.originalDirs...)
		}
		item.plan.mergedDirectories, err = mergeDirectoryMetadata(item.stage, target, item.plan.mergedDirectories)
		if err != nil {
			return nil, err
		}
		if err := validateMergePlan(&contentTransaction{root: item.root, stage: item.stage, backup: item.backup, ops: ops}, target, item.plan); err != nil {
			return nil, err
		}
		setEventTargets(item.plan.events, target)
		item.events = append([]RestoreEvent(nil), item.plan.events...)
		cleanup = false
		return item, nil
	}
	item.replacement, err = snapshotDirectory(item.stage, ".")
	if err != nil {
		return nil, err
	}
	cleanup = false
	return item, nil
}

func setEventTargets(events []RestoreEvent, target string) {
	for i := range events {
		events[i].Target = target
	}
}

func (p *preparedTargetRestore) apply() error {
	switch {
	case p.mode == RestoreReplace && p.inspection.IsMountPoint:
		return p.applyMountPointReplace()
	case p.mode == RestoreReplace:
		return p.applyDirectoryReplace()
	case !p.inspection.Exists:
		return p.applyDirectoryReplace()
	default:
		return p.applyMerge()
	}
}

func (p *preparedTargetRestore) applyDirectoryReplace() error {
	backupPath := filepath.Join(p.backup, "target")
	if p.inspection.Exists {
		if err := p.ops.Rename(p.target, backupPath); err != nil {
			return fmt.Errorf("back up existing restore target: %w", err)
		}
		p.oldReplaced = true
	}
	if err := p.ops.Rename(p.stage, p.target); err != nil {
		return fmt.Errorf("install restored directory: %w", err)
	}
	p.newInstalled = true
	return nil
}

func (p *preparedTargetRestore) applyMountPointReplace() error {
	oldEntries, err := restoreTopLevelEntries(p.target, p.root)
	if err != nil {
		return err
	}
	newEntries, err := restoreTopLevelEntries(p.stage, "")
	if err != nil {
		return err
	}
	for _, name := range oldEntries {
		if err := p.ops.Rename(filepath.Join(p.target, name), filepath.Join(p.backup, name)); err != nil {
			return fmt.Errorf("back up top-level entry %s: %w", name, err)
		}
		p.movedOld = append(p.movedOld, name)
	}
	for _, name := range newEntries {
		if err := p.ops.Rename(filepath.Join(p.stage, name), filepath.Join(p.target, name)); err != nil {
			return fmt.Errorf("install top-level entry %s: %w", name, err)
		}
		p.installed = append(p.installed, name)
	}
	if err := applyDirectoryMetadata(p.target, p.replacement); err != nil {
		return err
	}
	return nil
}

func (p *preparedTargetRestore) applyMerge() error {
	for _, operation := range p.plan.operations {
		targetPath := filepath.Join(p.target, filepath.FromSlash(operation.relative))
		stagePath := filepath.Join(p.stage, filepath.FromSlash(operation.relative))
		backupPath := filepath.Join(p.backup, filepath.FromSlash(operation.relative))
		record := appliedMergeOperation{operation: operation}
		if operation.targetExists {
			if err := os.MkdirAll(filepath.Dir(backupPath), 0o700); err != nil {
				return fmt.Errorf("create backup parent for %s: %w", operation.relative, err)
			}
			if err := p.ops.Rename(targetPath, backupPath); err != nil {
				return fmt.Errorf("back up conflicting path %s: %w", operation.relative, err)
			}
			record.backedUp = true
		}
		p.appliedMerge = append(p.appliedMerge, record)
		if err := p.ops.Rename(stagePath, targetPath); err != nil {
			return fmt.Errorf("install merged path %s: %w", operation.relative, err)
		}
		p.appliedMerge[len(p.appliedMerge)-1].installed = true
	}
	if err := applyMergeDirectoryMetadata(p.plan.mergedDirectories); err != nil {
		return err
	}
	return nil
}

func (p *preparedTargetRestore) rollback() error {
	switch {
	case p.mode == RestoreReplace && p.inspection.IsMountPoint:
		return p.rollbackMountPointReplace()
	case p.mode == RestoreReplace || !p.inspection.Exists:
		return p.rollbackDirectoryReplace()
	default:
		transaction := &contentTransaction{root: p.root, stage: p.stage, backup: p.backup, ops: p.ops}
		return rollbackMergeTransaction(nil, transaction, p.appliedMerge, p.originalDirs)
	}
}

func (p *preparedTargetRestore) rollbackDirectoryReplace() error {
	var rollbackErrors []error
	if p.newInstalled {
		if err := p.ops.Rename(p.target, p.stage); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("move restored directory back to stage: %w", err))
		}
	}
	if p.oldReplaced {
		if err := os.MkdirAll(filepath.Dir(p.target), 0o700); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("create rollback parent: %w", err))
		} else if err := p.ops.Rename(filepath.Join(p.backup, "target"), p.target); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("restore previous directory: %w", err))
		}
	}
	if len(rollbackErrors) == 0 {
		if err := p.ops.RemoveAll(p.root); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("remove restore transaction: %w", err))
		}
	}
	if len(rollbackErrors) > 0 {
		return errors.Join(rollbackErrors...)
	}
	return nil
}

func (p *preparedTargetRestore) rollbackMountPointReplace() error {
	var rollbackErrors []error
	for i := len(p.installed) - 1; i >= 0; i-- {
		name := p.installed[i]
		if err := p.ops.Rename(filepath.Join(p.target, name), filepath.Join(p.stage, name)); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("move new top-level entry %s back to stage: %w", name, err))
		}
	}
	for i := len(p.movedOld) - 1; i >= 0; i-- {
		name := p.movedOld[i]
		if err := p.ops.Rename(filepath.Join(p.backup, name), filepath.Join(p.target, name)); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("restore top-level entry %s: %w", name, err))
		}
	}
	if len(rollbackErrors) == 0 {
		if err := p.ops.RemoveAll(p.root); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("remove restore transaction: %w", err))
		}
	}
	if err := applyDirectoryMetadata(p.target, p.originalRoot); err != nil {
		rollbackErrors = append(rollbackErrors, err)
	}
	if len(rollbackErrors) > 0 {
		return errors.Join(rollbackErrors...)
	}
	return nil
}

func (p *preparedTargetRestore) commit() error {
	if err := p.ops.RemoveAll(p.root); err != nil {
		return fmt.Errorf("clean restore transaction for %s: %w", p.target, err)
	}
	switch {
	case p.mode == RestoreReplace && p.inspection.IsMountPoint:
		if err := applyDirectoryMetadata(p.target, p.replacement); err != nil {
			return err
		}
	case p.mode == RestoreMerge && p.inspection.Exists && len(p.plan.mergedDirectories) > 0:
		if err := applyDirectoryMetadata(p.target, p.plan.mergedDirectories[0]); err != nil {
			return err
		}
	}
	return nil
}

func (p *preparedTargetRestore) discard() error {
	var cleanupErrors []error
	if err := p.ops.RemoveAll(p.root); err != nil {
		cleanupErrors = append(cleanupErrors, fmt.Errorf("discard restore transaction for %s: %w", p.target, err))
	}
	if p.originalRoot.path != "" {
		if err := applyDirectoryMetadata(p.target, p.originalRoot); err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
	}
	if len(cleanupErrors) > 0 {
		return errors.Join(cleanupErrors...)
	}
	return nil
}

func copyTree(source, destination string) error {
	type directory struct {
		path string
		info fs.FileInfo
	}
	var directories []directory
	err := filepath.WalkDir(source, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("walk restore source %s: %w", name, walkErr)
		}
		relative, err := filepath.Rel(source, name)
		if err != nil {
			return err
		}
		target := destination
		if relative != "." {
			target = filepath.Join(destination, relative)
		}
		info, err := os.Lstat(name)
		if err != nil {
			return fmt.Errorf("inspect restore source %s: %w", name, err)
		}
		switch {
		case info.IsDir():
			if err := os.Mkdir(target, 0o700); err != nil {
				return fmt.Errorf("create restore directory %s: %w", relative, err)
			}
			directories = append(directories, directory{path: target, info: info})
		case info.Mode().IsRegular():
			if err := copyRegularFile(name, target, info); err != nil {
				return err
			}
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(name)
			if err != nil {
				return fmt.Errorf("read restore symlink %s: %w", relative, err)
			}
			if err := validateArchiveSymlink(filepath.ToSlash(relative), link); err != nil {
				return fmt.Errorf("unsafe restore symlink %s: %w", relative, err)
			}
			if err := os.Symlink(link, target); err != nil {
				return fmt.Errorf("create restore symlink %s: %w", relative, err)
			}
			if !info.ModTime().IsZero() {
				timestamp := unix.NsecToTimespec(info.ModTime().UnixNano())
				if err := unix.UtimesNanoAt(unix.AT_FDCWD, target, []unix.Timespec{timestamp, timestamp}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
					return fmt.Errorf("restore symlink timestamp %s: %w", relative, err)
				}
			}
		default:
			return fmt.Errorf("unsupported extracted file type at %s", relative)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(directories) - 1; i >= 0; i-- {
		item := directories[i]
		if err := os.Chmod(item.path, item.info.Mode()); err != nil {
			return fmt.Errorf("restore directory permissions for %s: %w", item.path, err)
		}
		if !item.info.ModTime().IsZero() {
			if err := os.Chtimes(item.path, item.info.ModTime(), item.info.ModTime()); err != nil {
				return fmt.Errorf("restore directory timestamp for %s: %w", item.path, err)
			}
		}
	}
	return nil
}

func copyRegularFile(source, destination string, info fs.FileInfo) error {
	input, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("open restore source file %s: %w", source, err)
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create restore file %s: %w", destination, err)
	}
	_, copyErr := io.CopyN(output, input, info.Size())
	closeErr := output.Close()
	if copyErr != nil {
		return fmt.Errorf("copy restore file %s: %w", source, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close restore file %s: %w", destination, closeErr)
	}
	if err := os.Chmod(destination, info.Mode()); err != nil {
		return fmt.Errorf("restore file permissions for %s: %w", destination, err)
	}
	if !info.ModTime().IsZero() {
		if err := os.Chtimes(destination, info.ModTime(), info.ModTime()); err != nil {
			return fmt.Errorf("restore file timestamp for %s: %w", destination, err)
		}
	}
	return nil
}

// ExtractTo validates and extracts an archive into an existing empty directory.
func ExtractTo(encryptedPath, destination, password string) error {
	return extractTo(encryptedPath, destination, password)
}

func extractTo(encryptedPath, destination, password string) error {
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
	Rename(string, string) error
	RemoveAll(string) error
}

type osDirectoryOps struct{}

func (osDirectoryOps) Rename(oldpath, newpath string) error { return os.Rename(oldpath, newpath) }
func (osDirectoryOps) RemoveAll(name string) error          { return os.RemoveAll(name) }
