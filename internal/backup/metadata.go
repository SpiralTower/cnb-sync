package backup

import (
	"archive/tar"
	"errors"
	"fmt"
	"os"
	"os/user"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const xattrPAXPrefix = "SCHILY.xattr."

type fileMetadata struct {
	mode    os.FileMode
	uid     int
	gid     int
	atime   time.Time
	mtime   time.Time
	ctime   time.Time
	xattrs  map[string]string
	dev     uint64
	ino     uint64
	nlink   uint64
	rdev    uint64
	size    int64
	rawMode uint32
}

func readFileMetadata(path string) (fileMetadata, error) {
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		return fileMetadata{}, fmt.Errorf("inspect metadata for %s: %w", path, err)
	}
	xattrs, err := readXattrs(path)
	if err != nil {
		return fileMetadata{}, fmt.Errorf("read extended attributes for %s: %w", path, err)
	}
	return fileMetadata{
		mode:    tarMode(int64(stat.Mode & 0o7777)),
		uid:     int(stat.Uid),
		gid:     int(stat.Gid),
		atime:   timespecTime(stat.Atim),
		mtime:   timespecTime(stat.Mtim),
		ctime:   timespecTime(stat.Ctim),
		xattrs:  xattrs,
		dev:     uint64(stat.Dev),
		ino:     uint64(stat.Ino),
		nlink:   uint64(stat.Nlink),
		rdev:    uint64(stat.Rdev),
		size:    stat.Size,
		rawMode: stat.Mode,
	}, nil
}

func fileMetadataFromHeader(header *tar.Header) fileMetadata {
	xattrs := make(map[string]string)
	for key, value := range header.PAXRecords {
		if strings.HasPrefix(key, xattrPAXPrefix) {
			xattrs[strings.TrimPrefix(key, xattrPAXPrefix)] = value
		}
	}
	for key, value := range header.Xattrs {
		xattrs[key] = value
	}
	atime := header.AccessTime
	if atime.IsZero() {
		atime = header.ModTime
	}
	return fileMetadata{
		mode:   tarMode(header.Mode),
		uid:    header.Uid,
		gid:    header.Gid,
		atime:  atime,
		mtime:  header.ModTime,
		ctime:  header.ChangeTime,
		xattrs: xattrs,
	}
}

func applyFileMetadata(path string, metadata fileMetadata, symlink bool) error {
	if err := unix.Lchown(path, metadata.uid, metadata.gid); err != nil {
		return fmt.Errorf("restore owner for %s: %w", path, err)
	}
	if !symlink {
		if err := os.Chmod(path, metadata.mode); err != nil {
			return fmt.Errorf("restore permissions for %s: %w", path, err)
		}
	}
	if err := syncXattrs(path, metadata.xattrs); err != nil {
		return fmt.Errorf("restore extended attributes for %s: %w", path, err)
	}
	if !symlink {
		// Changing POSIX ACL xattrs can clear setuid/setgid bits. Reassert the
		// archived mode after xattrs so the final permission bits are exact.
		if err := os.Chmod(path, metadata.mode); err != nil {
			return fmt.Errorf("restore final permissions for %s: %w", path, err)
		}
	}
	if !metadata.atime.IsZero() || !metadata.mtime.IsZero() {
		atime := metadata.atime
		if atime.IsZero() {
			atime = metadata.mtime
		}
		mtime := metadata.mtime
		if mtime.IsZero() {
			mtime = metadata.atime
		}
		timestamps := []unix.Timespec{
			unix.NsecToTimespec(atime.UnixNano()),
			unix.NsecToTimespec(mtime.UnixNano()),
		}
		if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, timestamps, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("restore timestamps for %s: %w", path, err)
		}
	}
	return nil
}

func readXattrs(path string) (map[string]string, error) {
	size, err := unix.Llistxattr(path, nil)
	if xattrUnsupported(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	if size == 0 {
		return map[string]string{}, nil
	}
	for {
		buffer := make([]byte, size)
		size, err = unix.Llistxattr(path, buffer)
		if errors.Is(err, unix.ERANGE) {
			size, err = unix.Llistxattr(path, nil)
			if err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		names := strings.Split(string(buffer[:size]), "\x00")
		result := make(map[string]string)
		for _, name := range names {
			if name == "" {
				continue
			}
			value, err := readXattr(path, name)
			if errors.Is(err, unix.ENODATA) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			result[name] = string(value)
		}
		return result, nil
	}
}

func readXattr(path, name string) ([]byte, error) {
	size, err := unix.Lgetxattr(path, name, nil)
	if err != nil {
		return nil, err
	}
	for {
		buffer := make([]byte, size)
		size, err = unix.Lgetxattr(path, name, buffer)
		if errors.Is(err, unix.ERANGE) {
			size, err = unix.Lgetxattr(path, name, nil)
			if err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		return buffer[:size], nil
	}
}

func syncXattrs(path string, wanted map[string]string) error {
	size, err := unix.Llistxattr(path, nil)
	if xattrUnsupported(err) {
		if len(wanted) == 0 {
			return nil
		}
		return err
	}
	if err != nil {
		return err
	}
	if size > 0 {
		for {
			buffer := make([]byte, size)
			size, err = unix.Llistxattr(path, buffer)
			if errors.Is(err, unix.ERANGE) {
				size, err = unix.Llistxattr(path, nil)
				if err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			for _, name := range strings.Split(string(buffer[:size]), "\x00") {
				if name == "" {
					continue
				}
				if _, keep := wanted[name]; keep {
					continue
				}
				if err := unix.Lremovexattr(path, name); err != nil && !errors.Is(err, unix.ENODATA) {
					return fmt.Errorf("remove %s: %w", name, err)
				}
			}
			break
		}
	}
	for name, value := range wanted {
		if err := unix.Lsetxattr(path, name, []byte(value), 0); err != nil {
			return fmt.Errorf("set %s: %w", name, err)
		}
	}
	return nil
}

func xattrUnsupported(err error) bool {
	return errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP)
}

func xattrsToPAX(xattrs map[string]string) map[string]string {
	if len(xattrs) == 0 {
		return nil
	}
	records := make(map[string]string, len(xattrs))
	for name, value := range xattrs {
		records[xattrPAXPrefix+name] = value
	}
	return records
}

func userName(uid uint32) string {
	entry, err := user.LookupId(fmt.Sprint(uid))
	if err != nil {
		return ""
	}
	return entry.Username
}

func groupName(gid uint32) string {
	entry, err := user.LookupGroupId(fmt.Sprint(gid))
	if err != nil {
		return ""
	}
	return entry.Name
}

func timespecTime(value unix.Timespec) time.Time {
	return time.Unix(value.Sec, value.Nsec)
}
