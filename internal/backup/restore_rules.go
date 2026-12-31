package backup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

type restoreTreePlan struct {
	operations    []restoreTreeOperation
	metadata      map[string]fileMetadata
	existingDirs  []string
	installedDirs []string
	events        []RestoreEvent
}

type restoreTreeOperation struct {
	relative     string
	install      bool
	targetExists bool
	targetType   fs.FileMode
}

type appliedRestoreOperation struct {
	operation restoreTreeOperation
	backedUp  bool
	installed bool
}

type restoreTreePlanner struct {
	overrides   []RestoreOverride
	directories map[string]fileMetadata
	plan        restoreTreePlan
}

func normalizeRestoreOverrides(targetDirs []string, overrides []RestoreOverride) ([]RestoreOverride, error) {
	result := make([]RestoreOverride, len(overrides))
	seen := make(map[string]struct{}, len(overrides))
	for index, override := range overrides {
		if override.Path == "" || !filepath.IsAbs(override.Path) || filepath.Clean(override.Path) == "/" {
			return nil, fmt.Errorf("restore override[%d] path must be an absolute path other than /", index)
		}
		if override.Mode != RestoreReplace && override.Mode != RestoreMerge && override.Mode != RestoreKeep {
			return nil, fmt.Errorf("restore override[%d] has unsupported mode %q", index, override.Mode)
		}
		cleanPath := filepath.Clean(override.Path)
		within := false
		for _, target := range targetDirs {
			if cleanPath != target && pathWithin(target, cleanPath) {
				within = true
				break
			}
		}
		if !within {
			return nil, fmt.Errorf("restore override path %s must be inside a restore target", cleanPath)
		}
		if _, ok := seen[cleanPath]; ok {
			return nil, fmt.Errorf("duplicate restore override path %s", cleanPath)
		}
		seen[cleanPath] = struct{}{}
		override.Path = cleanPath
		result[index] = override
	}
	return result, nil
}

func planRestoreTree(
	stage, target string,
	mode RestoreMode,
	overrides []RestoreOverride,
	directories []directoryMetadata,
) (restoreTreePlan, error) {
	planner := restoreTreePlanner{
		overrides:   overrides,
		directories: make(map[string]fileMetadata, len(directories)),
		plan: restoreTreePlan{
			metadata: make(map[string]fileMetadata),
		},
	}
	for _, item := range directories {
		planner.directories[item.name] = item.metadata
	}
	metadata, ok := planner.directories["."]
	if !ok {
		return restoreTreePlan{}, errors.New("archive stage has no root directory metadata")
	}
	planner.addExistingDirectory(target)
	if mode != RestoreKeep {
		planner.plan.metadata[target] = metadata
	}
	if err := planner.planDirectory(stage, target, "", mode); err != nil {
		return restoreTreePlan{}, err
	}
	installRoots := make(map[string]struct{})
	for _, operation := range planner.plan.operations {
		if operation.install {
			installRoots[operation.relative] = struct{}{}
		}
	}
	for _, item := range directories {
		if item.name == "." || !withinInstalledRoot(installRoots, item.name) {
			continue
		}
		targetPath := filepath.Join(target, filepath.FromSlash(item.name))
		planner.plan.installedDirs = append(planner.plan.installedDirs, targetPath)
		planner.plan.metadata[targetPath] = item.metadata
	}
	return planner.plan, nil
}

func withinInstalledRoot(installRoots map[string]struct{}, relative string) bool {
	for relative != "." {
		if _, ok := installRoots[relative]; ok {
			return true
		}
		relative = path.Dir(relative)
	}
	return false
}

func (p *restoreTreePlanner) planDirectory(stageDir, targetDir, relative string, inherited RestoreMode) error {
	stageEntries, err := os.ReadDir(stageDir)
	if err != nil {
		return fmt.Errorf("read archive stage directory %s: %w", relative, err)
	}
	targetEntries, err := os.ReadDir(targetDir)
	if err != nil {
		return fmt.Errorf("read restore target directory %s: %w", relative, err)
	}
	entries := make(map[string]fs.DirEntry, len(stageEntries)+len(targetEntries))
	for _, entry := range stageEntries {
		if isTransactionName(entry.Name()) {
			return fmt.Errorf("archive contains reserved transaction path %s", path.Join(relative, entry.Name()))
		}
		entries[entry.Name()] = entry
	}
	for _, entry := range targetEntries {
		if isTransactionName(entry.Name()) {
			continue
		}
		if _, ok := entries[entry.Name()]; !ok {
			entries[entry.Name()] = entry
		}
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		itemRelative := name
		if relative != "" {
			itemRelative = path.Join(relative, name)
		}
		stagePath := filepath.Join(stageDir, name)
		targetPath := filepath.Join(targetDir, name)
		stageInfo, stageErr := os.Lstat(stagePath)
		if stageErr != nil && !errors.Is(stageErr, os.ErrNotExist) {
			return fmt.Errorf("inspect archive stage path %s: %w", itemRelative, stageErr)
		}
		targetInfo, targetErr := os.Lstat(targetPath)
		if targetErr != nil && !errors.Is(targetErr, os.ErrNotExist) {
			return fmt.Errorf("inspect restore target path %s: %w", itemRelative, targetErr)
		}
		stageExists := stageErr == nil
		targetExists := targetErr == nil
		mode := p.effectiveMode(targetPath, inherited)

		switch {
		case stageExists && !targetExists:
			p.plan.operations = append(p.plan.operations, restoreTreeOperation{
				relative: itemRelative,
				install:  true,
			})
			if err := p.appendStageEvents(stagePath, itemRelative, RestoreActionNew); err != nil {
				return err
			}
		case !stageExists && targetExists:
			if _, err := p.planExistingOnly(targetPath, itemRelative, mode); err != nil {
				return err
			}
		case stageInfo.IsDir() && targetInfo.IsDir():
			p.addExistingDirectory(targetPath)
			if metadata, ok := p.directories[itemRelative]; ok && mode != RestoreKeep {
				p.plan.metadata[targetPath] = metadata
			}
			switch mode {
			case RestoreMerge:
				p.plan.events = append(p.plan.events, RestoreEvent{Path: itemRelative, Action: RestoreActionMerge})
			case RestoreKeep:
				p.plan.events = append(p.plan.events, RestoreEvent{Path: itemRelative, Action: RestoreActionKeep})
			}
			if err := p.planDirectory(stagePath, targetPath, itemRelative, mode); err != nil {
				return err
			}
		case mode == RestoreKeep:
			p.plan.events = append(p.plan.events, RestoreEvent{Path: itemRelative, Action: RestoreActionKeep})
		default:
			p.plan.operations = append(p.plan.operations, restoreTreeOperation{
				relative:     itemRelative,
				install:      true,
				targetExists: true,
				targetType:   entryType(targetInfo),
			})
			if err := p.appendStageEvents(stagePath, itemRelative, RestoreActionOverwrite); err != nil {
				return err
			}
		}
	}
	return nil
}

// planExistingOnly applies the effective mode to a path that exists only in
// the target. Descendant overrides still win, so a replace rule can delete a
// subtree while a more specific keep rule retains part of it.
func (p *restoreTreePlanner) planExistingOnly(targetPath, relative string, mode RestoreMode) (bool, error) {
	info, err := os.Lstat(targetPath)
	if err != nil {
		return false, fmt.Errorf("inspect target-only path %s: %w", relative, err)
	}
	if !p.hasDescendantOverride(targetPath) {
		if mode == RestoreReplace {
			p.plan.operations = append(p.plan.operations, restoreTreeOperation{
				relative:     relative,
				targetExists: true,
				targetType:   entryType(info),
			})
			if err := p.appendTargetEvents(targetPath, relative, RestoreActionDelete); err != nil {
				return false, err
			}
			return false, nil
		}
		return true, nil
	}

	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		if mode == RestoreReplace {
			p.plan.operations = append(p.plan.operations, restoreTreeOperation{
				relative:     relative,
				targetExists: true,
				targetType:   entryType(info),
			})
			if err := p.appendTargetEvents(targetPath, relative, RestoreActionDelete); err != nil {
				return false, err
			}
			return false, nil
		}
		return true, nil
	}

	p.addExistingDirectory(targetPath)
	entries, err := os.ReadDir(targetPath)
	if err != nil {
		return false, fmt.Errorf("read target-only directory %s: %w", relative, err)
	}
	operationStart := len(p.plan.operations)
	eventStart := len(p.plan.events)
	retained := mode != RestoreReplace
	for _, entry := range entries {
		if isTransactionName(entry.Name()) {
			continue
		}
		childPath := filepath.Join(targetPath, entry.Name())
		childRelative := path.Join(relative, entry.Name())
		childMode := p.effectiveMode(childPath, mode)
		keep, err := p.planExistingOnly(childPath, childRelative, childMode)
		if err != nil {
			return false, err
		}
		retained = retained || keep
	}
	if mode == RestoreReplace && !retained {
		p.plan.operations = append(p.plan.operations[:operationStart], restoreTreeOperation{
			relative:     relative,
			targetExists: true,
			targetType:   entryType(info),
		})
		p.plan.events = p.plan.events[:eventStart]
		if err := p.appendTargetEvents(targetPath, relative, RestoreActionDelete); err != nil {
			return false, err
		}
		return false, nil
	}
	return retained || mode != RestoreReplace, nil
}

func (p *restoreTreePlanner) effectiveMode(targetPath string, inherited RestoreMode) RestoreMode {
	mode := inherited
	bestDepth := -1
	cleanTarget := filepath.Clean(targetPath)
	for _, override := range p.overrides {
		if !pathWithin(override.Path, cleanTarget) {
			continue
		}
		depth := len(strings.Split(override.Path, string(filepath.Separator)))
		if depth > bestDepth {
			bestDepth = depth
			mode = override.Mode
		}
	}
	return mode
}

func (p *restoreTreePlanner) hasDescendantOverride(targetPath string) bool {
	cleanTarget := filepath.Clean(targetPath)
	for _, override := range p.overrides {
		if override.Path != cleanTarget && pathWithin(cleanTarget, override.Path) {
			return true
		}
	}
	return false
}

func (p *restoreTreePlanner) addExistingDirectory(targetPath string) {
	cleanPath := filepath.Clean(targetPath)
	for _, existing := range p.plan.existingDirs {
		if existing == cleanPath {
			return
		}
	}
	p.plan.existingDirs = append(p.plan.existingDirs, cleanPath)
}

func (p *restoreTreePlanner) appendStageEvents(stagePath, relative string, action RestoreAction) error {
	return filepath.WalkDir(stagePath, func(name string, _ fs.DirEntry, walkErr error) error {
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
		p.plan.events = append(p.plan.events, RestoreEvent{Path: itemPath, Action: action})
		return nil
	})
}

func (p *restoreTreePlanner) appendTargetEvents(targetPath, relative string, action RestoreAction) error {
	return filepath.WalkDir(targetPath, func(name string, _ fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("walk restore target path %s: %w", name, walkErr)
		}
		itemRelative, err := filepath.Rel(targetPath, name)
		if err != nil {
			return fmt.Errorf("resolve restore target path %s: %w", name, err)
		}
		itemPath := relative
		if itemRelative != "." {
			itemPath = path.Join(relative, filepath.ToSlash(itemRelative))
		}
		p.plan.events = append(p.plan.events, RestoreEvent{Path: itemPath, Action: action})
		return nil
	})
}

func validateRestoreTreePlan(plan restoreTreePlan, target string) error {
	for _, operation := range plan.operations {
		if !safeRelativePath(operation.relative) {
			return fmt.Errorf("invalid restore operation path %s", operation.relative)
		}
		if err := rejectSymlinkAncestors(target, operation.relative); err != nil {
			return err
		}
		targetPath := filepath.Join(target, filepath.FromSlash(operation.relative))
		info, err := os.Lstat(targetPath)
		switch {
		case operation.targetExists && errors.Is(err, os.ErrNotExist):
			return fmt.Errorf("restore target changed at %s", operation.relative)
		case !operation.targetExists && err == nil:
			return fmt.Errorf("restore target changed at %s", operation.relative)
		case err != nil && !errors.Is(err, os.ErrNotExist):
			return fmt.Errorf("inspect restore target path %s: %w", operation.relative, err)
		case operation.targetExists && entryType(info) != operation.targetType:
			return fmt.Errorf("restore target type changed at %s", operation.relative)
		}
	}
	return nil
}

func validateRestoreTreeMounts(plan restoreTreePlan, target string, mounts []string) error {
	canonicalTarget, err := canonicalRestorePath(target)
	if err != nil {
		return fmt.Errorf("resolve restore target: %w", err)
	}
	for _, operation := range plan.operations {
		for _, mountPoint := range mounts {
			relative, err := filepath.Rel(canonicalTarget, mountPoint)
			if err != nil {
				return fmt.Errorf("resolve nested mount point %s: %w", mountPoint, err)
			}
			mountRelative := filepath.ToSlash(relative)
			if pathWithin(mountRelative, operation.relative) || pathWithin(operation.relative, mountRelative) {
				return fmt.Errorf("restore path %s conflicts with nested mount point %s", operation.relative, mountPoint)
			}
		}
	}
	for metadataPath := range plan.metadata {
		for _, mountPoint := range mounts {
			relative, err := filepath.Rel(target, mountPoint)
			if err != nil {
				return fmt.Errorf("resolve nested mount point %s: %w", mountPoint, err)
			}
			mountRelative := filepath.ToSlash(relative)
			metadataRelative, err := filepath.Rel(target, metadataPath)
			if err != nil {
				return fmt.Errorf("resolve metadata path %s: %w", metadataPath, err)
			}
			if pathWithin(mountRelative, filepath.ToSlash(metadataRelative)) {
				return fmt.Errorf("restore metadata path %s conflicts with nested mount point %s", metadataRelative, mountPoint)
			}
		}
	}
	return nil
}

func (p *preparedTargetRestore) applyRestoreTree() error {
	for _, operation := range p.treePlan.operations {
		targetPath := filepath.Join(p.target, filepath.FromSlash(operation.relative))
		stagePath := filepath.Join(p.stage, filepath.FromSlash(operation.relative))
		backupPath := filepath.Join(p.backup, filepath.FromSlash(operation.relative))
		record := appliedRestoreOperation{operation: operation}
		p.appliedTree = append(p.appliedTree, record)
		if operation.targetExists {
			if err := os.MkdirAll(filepath.Dir(backupPath), 0o700); err != nil {
				return fmt.Errorf("create backup parent for %s: %w", operation.relative, err)
			}
			if err := p.ops.Rename(targetPath, backupPath); err != nil {
				return fmt.Errorf("back up restore path %s: %w", operation.relative, err)
			}
			p.appliedTree[len(p.appliedTree)-1].backedUp = true
		}
		if operation.install {
			if err := p.ops.Rename(stagePath, targetPath); err != nil {
				return fmt.Errorf("install restore path %s: %w", operation.relative, err)
			}
			p.appliedTree[len(p.appliedTree)-1].installed = true
		}
	}
	if err := restoreDirectoryMetadata(p.treeFinal); err != nil {
		return err
	}
	return nil
}

func (p *preparedTargetRestore) rollbackRestoreTree() error {
	var rollbackErrors []error
	for index := len(p.appliedTree) - 1; index >= 0; index-- {
		item := p.appliedTree[index]
		targetPath := filepath.Join(p.target, filepath.FromSlash(item.operation.relative))
		stagePath := filepath.Join(p.stage, filepath.FromSlash(item.operation.relative))
		backupPath := filepath.Join(p.backup, filepath.FromSlash(item.operation.relative))
		if item.installed {
			if err := p.ops.Rename(targetPath, stagePath); err != nil {
				rollbackErrors = append(rollbackErrors,
					fmt.Errorf("move restored path %s back to stage: %w", item.operation.relative, err))
			}
		}
		if item.backedUp {
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
				rollbackErrors = append(rollbackErrors,
					fmt.Errorf("create rollback parent for %s: %w", item.operation.relative, err))
			} else if err := p.ops.Rename(backupPath, targetPath); err != nil {
				rollbackErrors = append(rollbackErrors,
					fmt.Errorf("restore path %s from backup: %w", item.operation.relative, err))
			}
		}
	}
	if len(rollbackErrors) == 0 {
		if err := p.ops.RemoveAll(p.root); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("remove restore transaction: %w", err))
		}
	}
	if err := restoreDirectoryMetadata(p.treeOriginal); err != nil {
		rollbackErrors = append(rollbackErrors, err)
	}
	if len(rollbackErrors) > 0 {
		return errors.Join(rollbackErrors...)
	}
	return nil
}
