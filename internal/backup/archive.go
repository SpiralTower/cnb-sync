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
	"golang.org/x/sys/unix"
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

// ArchiveOptions configures archive creation. OnWarning receives paths for
// non-fatal skipped entries, currently Unix sockets.
type ArchiveOptions struct {
	SourceDirs  []string
	Profile     string
	Password    string
	Destination string
	OnWarning   func(path string)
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
func CreateEncryptedArchive(options ArchiveOptions) error {
	if len(options.SourceDirs) == 0 || options.Profile == "" || options.Password == "" || options.Destination == "" {
		return errors.New("source directories, profile, password, and destination are required")
	}
	sourceDirs, err := validateArchiveSourceDirs(options.SourceDirs)
	if err != nil {
		return err
	}
	manifest := archiveManifest{
		Version:    archiveManifestVersion,
		Profile:    options.Profile,
		SourceDirs: append([]string(nil), sourceDirs...),
	}
	manifestData, err := yaml.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("encode archive manifest: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(options.Destination), 0o700); err != nil {
		return fmt.Errorf("create archive directory: %w", err)
	}
	temp, err := os.CreateTemp(filepath.Dir(options.Destination), "."+filepath.Base(options.Destination)+".tmp-*")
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

	recipient, err := age.NewScryptRecipient(options.Password)
	if err != nil {
		return fmt.Errorf("create encryption recipient: %w", err)
	}
	recipient.SetWorkFactor(archiveScryptWorkFactor)
	ageWriter, err := age.Encrypt(temp, recipient)
	if err != nil {
		return fmt.Errorf("start age encryption: %w", err)
	}
	gzipWriter := gzip.NewWriter(ageWriter)
	tarWriter := newStreamTarWriter(gzipWriter)

	if err := writeArchiveContents(tarWriter, sourceDirs, manifestData, options.OnWarning); err != nil {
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
	if err := os.Rename(tempName, options.Destination); err != nil {
		return fmt.Errorf("publish archive: %w", err)
	}
	success = true
	return nil
}

func writeArchiveContents(writer *streamTarWriter, sourceDirs []string, manifestData []byte, onWarning func(string)) error {
	now := time.Now()
	uid := os.Geteuid()
	gid := os.Getegid()
	rootHeader := &tar.Header{
		Name:       "archive/",
		Typeflag:   tar.TypeDir,
		Mode:       0o700,
		Uid:        uid,
		Gid:        gid,
		ModTime:    now,
		AccessTime: now,
		ChangeTime: now,
		Format:     tar.FormatPAX,
	}
	if err := writer.WriteHeader(rootHeader); err != nil {
		return fmt.Errorf("write archive root header: %w", err)
	}
	manifestHeader := &tar.Header{
		Name:       "archive/" + archiveManifestName,
		Typeflag:   tar.TypeReg,
		Mode:       0o600,
		Uid:        uid,
		Gid:        gid,
		Size:       int64(len(manifestData)),
		ModTime:    now,
		AccessTime: now,
		ChangeTime: now,
		Format:     tar.FormatPAX,
	}
	if err := writer.WriteHeader(manifestHeader); err != nil {
		return fmt.Errorf("write archive manifest header: %w", err)
	}
	if _, err := writer.Write(manifestData); err != nil {
		return fmt.Errorf("write archive manifest: %w", err)
	}
	sourcesHeader := &tar.Header{
		Name:       "archive/sources/",
		Typeflag:   tar.TypeDir,
		Mode:       0o700,
		Uid:        uid,
		Gid:        gid,
		ModTime:    now,
		AccessTime: now,
		ChangeTime: now,
		Format:     tar.FormatPAX,
	}
	if err := writer.WriteHeader(sourcesHeader); err != nil {
		return fmt.Errorf("write sources directory header: %w", err)
	}
	state := archiveWriter{
		writer:    writer,
		hardlinks: make(map[fileIdentity]archivedHardlink),
		onWarning: onWarning,
	}
	for index, sourceDir := range sourceDirs {
		archivePath := path.Join("archive", "sources", fmt.Sprintf("%04d", index))
		if err := state.writeTree(sourceDir, archivePath); err != nil {
			return err
		}
	}
	return nil
}

type fileIdentity struct {
	dev uint64
	ino uint64
}

type archivedHardlink struct {
	archivePath string
	stat        unix.Stat_t
	metadata    fileMetadata
}

type archiveWriter struct {
	writer    *streamTarWriter
	hardlinks map[fileIdentity]archivedHardlink
	onWarning func(string)
	users     map[uint32]string
	groups    map[uint32]string
}

func (state *archiveWriter) writeTree(sourceDir, rootName string) error {
	sourceDir = filepath.Clean(sourceDir)

	var rootStat unix.Stat_t
	err := unix.Lstat(sourceDir, &rootStat)
	if err != nil {
		return fmt.Errorf("inspect source root: %w", err)
	}
	rootMetadata, err := readFileMetadata(sourceDir)
	if err != nil {
		return err
	}
	if err := state.writeMetadataEntry(sourceDir, rootName+"/", &rootStat, rootMetadata, tar.TypeDir, ""); err != nil {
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
		var stat unix.Stat_t
		err = unix.Lstat(filePath, &stat)
		if err != nil {
			return fmt.Errorf("inspect source %s: %w", filePath, err)
		}

		return state.writePath(filePath, archivePath, &stat)
	})
	if err != nil {
		return err
	}
	return nil
}

func (state *archiveWriter) writePath(filePath, archivePath string, stat *unix.Stat_t) error {
	if stat.Mode&unix.S_IFMT == unix.S_IFSOCK {
		if state.onWarning != nil {
			state.onWarning(filePath)
		}
		return nil
	}
	identity := fileIdentity{dev: uint64(stat.Dev), ino: uint64(stat.Ino)}
	hardlinkCandidate := stat.Nlink > 1 && stat.Mode&unix.S_IFMT != unix.S_IFDIR
	if hardlinkCandidate {
		if target, ok := state.hardlinks[identity]; ok {
			return state.writeMetadataEntry(filePath, archivePath, &target.stat, target.metadata, tar.TypeLink, target.archivePath)
		}
	}
	metadata, err := readFileMetadata(filePath)
	if err != nil {
		return err
	}

	switch stat.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		err = state.writeMetadataEntry(filePath, archivePath+"/", stat, metadata, tar.TypeDir, "")
	case unix.S_IFREG:
		err = state.writeRegularFile(filePath, archivePath, stat, metadata)
	case unix.S_IFLNK:
		var target string
		target, err = os.Readlink(filePath)
		if err == nil {
			if target == "" || strings.ContainsRune(target, '\x00') {
				err = errors.New("symbolic link target is empty or contains NUL")
			} else {
				err = state.writeMetadataEntry(filePath, archivePath, stat, metadata, tar.TypeSymlink, target)
			}
		}
	case unix.S_IFIFO:
		err = state.writeMetadataEntry(filePath, archivePath, stat, metadata, tar.TypeFifo, "")
	case unix.S_IFCHR:
		err = state.writeMetadataEntry(filePath, archivePath, stat, metadata, tar.TypeChar, "")
	case unix.S_IFBLK:
		err = state.writeMetadataEntry(filePath, archivePath, stat, metadata, tar.TypeBlock, "")
	default:
		err = fmt.Errorf("unsupported source file type at %s", filePath)
	}
	if err != nil {
		return fmt.Errorf("archive source path %s: %w", filePath, err)
	}
	if hardlinkCandidate {
		state.hardlinks[identity] = archivedHardlink{
			archivePath: archivePath,
			stat:        *stat,
			metadata:    metadata,
		}
	}
	return nil
}

func (state *archiveWriter) writeRegularFile(filePath, archivePath string, stat *unix.Stat_t, metadata fileMetadata) error {
	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open source file: %w", err)
	}
	defer file.Close()

	var opened unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &opened); err != nil {
		return fmt.Errorf("inspect opened source file: %w", err)
	}
	if opened.Dev != stat.Dev || opened.Ino != stat.Ino || opened.Size != stat.Size {
		return errors.New("source file changed while it was being archived")
	}
	extents, sparse, err := fileDataExtents(file, stat.Size)
	if err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind source file: %w", err)
	}
	if !sparse {
		if err := state.writeMetadataEntry(filePath, archivePath, stat, metadata, tar.TypeReg, ""); err != nil {
			return err
		}
		if _, err := io.CopyN(state.writer, file, stat.Size); err != nil {
			return fmt.Errorf("copy source data: %w", err)
		}
		return nil
	}

	records := xattrsToPAX(metadata.xattrs)
	if records == nil {
		records = make(map[string]string)
	}
	records["GNU.sparse.major"] = "1"
	records["GNU.sparse.minor"] = "0"
	records["GNU.sparse.name"] = archivePath
	records["GNU.sparse.realsize"] = fmt.Sprint(stat.Size)
	records["path"] = archivePath
	records["uid"] = fmt.Sprint(stat.Uid)
	records["gid"] = fmt.Sprint(stat.Gid)
	records["mtime"] = paxTime(metadata.mtime)
	records["atime"] = paxTime(metadata.atime)
	if !metadata.ctime.IsZero() {
		records["ctime"] = paxTime(metadata.ctime)
	}
	uname := state.userName(stat.Uid)
	gname := state.groupName(stat.Gid)
	if uname != "" {
		records["uname"] = uname
	}
	if gname != "" {
		records["gname"] = gname
	}
	header, err := archiveHeader(filePath, sparseHeaderName(archivePath), stat, tar.TypeReg, "", uname, gname, records)
	if err != nil {
		return err
	}
	header.Size = sparsePhysicalSize(extents)
	if err := state.writer.writeSparseEntry(header, records, extents, file); err != nil {
		return fmt.Errorf("copy sparse source data: %w", err)
	}
	return nil
}

func (state *archiveWriter) writeMetadataEntry(filePath, archivePath string, stat *unix.Stat_t, metadata fileMetadata, typeflag byte, link string) error {
	header, err := archiveHeader(
		filePath,
		archivePath,
		stat,
		typeflag,
		link,
		state.userName(stat.Uid),
		state.groupName(stat.Gid),
		xattrsToPAX(metadata.xattrs),
	)
	if err != nil {
		return err
	}
	if err := state.writer.WriteHeader(header); err != nil {
		return fmt.Errorf("write tar header for %s: %w", archivePath, err)
	}
	return nil
}

func archiveHeader(filePath, archivePath string, stat *unix.Stat_t, typeflag byte, link, uname, gname string, records map[string]string) (*tar.Header, error) {
	header := &tar.Header{
		Name:       archivePath,
		Linkname:   link,
		Typeflag:   typeflag,
		Mode:       int64(stat.Mode & 0o7777),
		Uid:        int(stat.Uid),
		Gid:        int(stat.Gid),
		Uname:      uname,
		Gname:      gname,
		ModTime:    timespecTime(stat.Mtim),
		AccessTime: timespecTime(stat.Atim),
		ChangeTime: timespecTime(stat.Ctim),
		PAXRecords: records,
		Format:     tar.FormatPAX,
	}
	switch typeflag {
	case tar.TypeReg:
		header.Size = stat.Size
	case tar.TypeChar, tar.TypeBlock:
		header.Devmajor = int64(unix.Major(uint64(stat.Rdev)))
		header.Devminor = int64(unix.Minor(uint64(stat.Rdev)))
	case tar.TypeLink:
		header.Size = 0
	}
	if typeflag == tar.TypeDir && !strings.HasSuffix(header.Name, "/") {
		return nil, fmt.Errorf("directory archive path %s must end in a slash", filePath)
	}
	return header, nil
}

func (state *archiveWriter) userName(uid uint32) string {
	if name, ok := state.users[uid]; ok {
		return name
	}
	if state.users == nil {
		state.users = make(map[uint32]string)
	}
	name := userName(uid)
	state.users[uid] = name
	return name
}

func (state *archiveWriter) groupName(gid uint32) string {
	if name, ok := state.groups[gid]; ok {
		return name
	}
	if state.groups == nil {
		state.groups = make(map[uint32]string)
	}
	name := groupName(gid)
	state.groups[gid] = name
	return name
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
