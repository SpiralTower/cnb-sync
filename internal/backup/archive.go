package backup

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"filippo.io/age"
	"gopkg.in/yaml.v3"
)

const archiveTimeLayout = "20060102T150405Z"

const (
	archiveManifestVersion = 1
	archiveManifestName    = "manifest.yaml"
)

var archiveNamePattern = regexp.MustCompile(`^(.+)_([0-9]{8}T[0-9]{6}Z)\.tar\.gz\.age$`)

var archiveScryptWorkFactor = 18

type archiveManifest struct {
	Version    int      `yaml:"version"`
	Profile    string   `yaml:"profile"`
	SourceDirs []string `yaml:"source_dirs"`
}

func ArchiveName(profile string, at time.Time) string {
	return fmt.Sprintf("%s_%s.tar.gz.age", profile, at.UTC().Format(archiveTimeLayout))
}

func ParseArchiveName(profile, name string) (time.Time, bool) {
	match := archiveNamePattern.FindStringSubmatch(name)
	if match == nil || match[1] != profile {
		return time.Time{}, false
	}
	at, err := time.Parse(archiveTimeLayout, match[2])
	if err != nil {
		return time.Time{}, false
	}
	return at, true
}

// CreateEncryptedArchive writes a gzip-compressed tar archive directly through
// age encryption. No plaintext archive is written to disk.
func CreateEncryptedArchive(sourceDirs []string, profile, password, destination string) error {
	if len(sourceDirs) == 0 || profile == "" || password == "" || destination == "" {
		return errors.New("source directories, profile, password, and destination are required")
	}
	sourceDirs, err := validateArchiveSourceDirs(sourceDirs)
	if err != nil {
		return err
	}
	manifest := archiveManifest{
		Version:    archiveManifestVersion,
		Profile:    profile,
		SourceDirs: append([]string(nil), sourceDirs...),
	}
	manifestData, err := yaml.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("encode archive manifest: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return fmt.Errorf("create archive directory: %w", err)
	}
	temp, err := os.CreateTemp(filepath.Dir(destination), "."+filepath.Base(destination)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create archive: %w", err)
	}
	tempName := temp.Name()
	success := false
	defer func() {
		if !success {
			_ = temp.Close()
			_ = os.Remove(tempName)
		}
	}()

	recipient, err := age.NewScryptRecipient(password)
	if err != nil {
		return fmt.Errorf("create encryption recipient: %w", err)
	}
	recipient.SetWorkFactor(archiveScryptWorkFactor)
	ageWriter, err := age.Encrypt(temp, recipient)
	if err != nil {
		return fmt.Errorf("start age encryption: %w", err)
	}
	gzipWriter := gzip.NewWriter(ageWriter)
	tarWriter := tar.NewWriter(gzipWriter)

	if err := writeArchiveContents(tarWriter, sourceDirs, manifestData); err != nil {
		_ = tarWriter.Close()
		_ = gzipWriter.Close()
		_ = ageWriter.Close()
		return err
	}
	if err := tarWriter.Close(); err != nil {
		_ = gzipWriter.Close()
		_ = ageWriter.Close()
		return fmt.Errorf("finish tar archive: %w", err)
	}
	if err := gzipWriter.Close(); err != nil {
		_ = ageWriter.Close()
		return fmt.Errorf("finish gzip archive: %w", err)
	}
	if err := ageWriter.Close(); err != nil {
		return fmt.Errorf("finish age encryption: %w", err)
	}
	if err := temp.Sync(); err != nil {
		return fmt.Errorf("sync archive: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close archive: %w", err)
	}
	if err := os.Chmod(tempName, 0o600); err != nil {
		return fmt.Errorf("secure archive permissions: %w", err)
	}
	if err := os.Rename(tempName, destination); err != nil {
		return fmt.Errorf("publish archive: %w", err)
	}
	success = true
	return nil
}

func writeArchiveContents(writer *tar.Writer, sourceDirs []string, manifestData []byte) error {
	rootHeader := &tar.Header{
		Name:     "archive/",
		Typeflag: tar.TypeDir,
		Mode:     0o700,
		ModTime:  time.Now(),
		Format:   tar.FormatPAX,
	}
	if err := writer.WriteHeader(rootHeader); err != nil {
		return fmt.Errorf("write archive root header: %w", err)
	}
	manifestHeader := &tar.Header{
		Name:     "archive/" + archiveManifestName,
		Typeflag: tar.TypeReg,
		Mode:     0o600,
		Size:     int64(len(manifestData)),
		ModTime:  time.Now(),
		Format:   tar.FormatPAX,
	}
	if err := writer.WriteHeader(manifestHeader); err != nil {
		return fmt.Errorf("write archive manifest header: %w", err)
	}
	if _, err := writer.Write(manifestData); err != nil {
		return fmt.Errorf("write archive manifest: %w", err)
	}
	sourcesHeader := &tar.Header{
		Name:     "archive/sources/",
		Typeflag: tar.TypeDir,
		Mode:     0o700,
		ModTime:  time.Now(),
		Format:   tar.FormatPAX,
	}
	if err := writer.WriteHeader(sourcesHeader); err != nil {
		return fmt.Errorf("write sources directory header: %w", err)
	}
	for index, sourceDir := range sourceDirs {
		archivePath := path.Join("archive", "sources", fmt.Sprintf("%04d", index))
		if err := writeTarTree(writer, sourceDir, archivePath); err != nil {
			return err
		}
	}
	return nil
}

func writeTarTree(writer *tar.Writer, sourceDir, rootName string) error {
	sourceDir = filepath.Clean(sourceDir)

	rootInfo, err := os.Lstat(sourceDir)
	if err != nil {
		return fmt.Errorf("inspect source root: %w", err)
	}
	if err := writeHeader(writer, rootInfo, rootName+"/", ""); err != nil {
		return err
	}

	err = filepath.WalkDir(sourceDir, func(filePath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("walk source %s: %w", filePath, walkErr)
		}
		if filePath == sourceDir {
			return nil
		}

		relative, err := filepath.Rel(sourceDir, filePath)
		if err != nil {
			return fmt.Errorf("resolve archive path: %w", err)
		}
		archivePath := path.Join(rootName, filepath.ToSlash(relative))
		if containsTransactionPath(filepath.ToSlash(relative)) {
			return fmt.Errorf("source contains reserved transaction path %s", archivePath)
		}
		info, err := os.Lstat(filePath)
		if err != nil {
			return fmt.Errorf("inspect source %s: %w", filePath, err)
		}

		switch {
		case info.IsDir():
			return writeHeader(writer, info, archivePath+"/", "")
		case info.Mode().IsRegular():
			if err := writeHeader(writer, info, archivePath, ""); err != nil {
				return err
			}
			file, err := os.Open(filePath)
			if err != nil {
				return fmt.Errorf("open source file %s: %w", filePath, err)
			}
			_, copyErr := io.CopyN(writer, file, info.Size())
			closeErr := file.Close()
			if copyErr != nil {
				return fmt.Errorf("archive source file %s: %w", filePath, copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("close source file %s: %w", filePath, closeErr)
			}
			return nil
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(filePath)
			if err != nil {
				return fmt.Errorf("read source symlink %s: %w", filePath, err)
			}
			if err := validateSymlink(relative, target); err != nil {
				return fmt.Errorf("unsafe symlink %s: %w", filePath, err)
			}
			return writeHeader(writer, info, archivePath, target)
		default:
			return fmt.Errorf("unsupported source file type at %s", filePath)
		}
	})
	if err != nil {
		return err
	}
	return nil
}

func validateArchiveSourceDirs(sourceDirs []string) ([]string, error) {
	if len(sourceDirs) == 0 {
		return nil, errors.New("at least one source directory is required")
	}
	result := make([]string, len(sourceDirs))
	resolvedDirs := make([]string, len(sourceDirs))
	for index, sourceDir := range sourceDirs {
		if sourceDir == "" {
			return nil, fmt.Errorf("source_dirs[%d] must not be empty", index)
		}
		sourceDir = filepath.Clean(sourceDir)
		if !filepath.IsAbs(sourceDir) || sourceDir == "/" {
			return nil, fmt.Errorf("source_dirs[%d] must be an absolute path other than /", index)
		}
		info, err := os.Lstat(sourceDir)
		if err != nil {
			return nil, fmt.Errorf("inspect source_dirs[%d]: %w", index, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("source_dirs[%d] must not be a symbolic link", index)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("source_dirs[%d] is not a directory", index)
		}
		resolvedDirs[index], err = filepath.EvalSymlinks(sourceDir)
		if err != nil {
			return nil, fmt.Errorf("resolve source_dirs[%d]: %w", index, err)
		}
		result[index] = sourceDir
	}
	for i := 0; i < len(result); i++ {
		for j := 0; j < i; j++ {
			if archivePathWithin(result[j], result[i]) || archivePathWithin(result[i], result[j]) ||
				archivePathWithin(resolvedDirs[j], resolvedDirs[i]) || archivePathWithin(resolvedDirs[i], resolvedDirs[j]) {
				return nil, fmt.Errorf("source directories must not be equal, nested, or symlink aliases: %s and %s", result[j], result[i])
			}
		}
	}
	return result, nil
}

func archivePathWithin(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

func writeHeader(writer *tar.Writer, info fs.FileInfo, name, link string) error {
	header, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return fmt.Errorf("create tar header for %s: %w", name, err)
	}
	header.Name = name
	header.Mode = archiveMode(info.Mode())
	header.Format = tar.FormatPAX
	header.Uid = 0
	header.Gid = 0
	header.Uname = ""
	header.Gname = ""
	if err := writer.WriteHeader(header); err != nil {
		return fmt.Errorf("write tar header for %s: %w", name, err)
	}
	return nil
}

func archiveMode(mode os.FileMode) int64 {
	value := int64(mode.Perm())
	if mode&os.ModeSetuid != 0 {
		value |= 0o4000
	}
	if mode&os.ModeSetgid != 0 {
		value |= 0o2000
	}
	if mode&os.ModeSticky != 0 {
		value |= 0o1000
	}
	return value
}

func validateSymlink(relative, target string) error {
	if target == "" {
		return errors.New("empty link target")
	}
	if path.IsAbs(target) {
		return errors.New("absolute link target")
	}
	resolved := path.Clean(path.Join(path.Dir(filepath.ToSlash(relative)), target))
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return errors.New("link target escapes source directory")
	}
	return nil
}
