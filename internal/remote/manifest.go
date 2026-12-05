package remote

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/SpiralTower/cnb-sync/internal/backup"
)

const (
	manifestVersion       = 1
	maxManifestSize       = 8 << 20
	manifestSuffix        = ".manifest.json"
	stagingManifestSuffix = ".upload.json"
	partsSuffix           = ".parts"
	partNamePrefix        = "part-"
)

var (
	setIDPattern    = regexp.MustCompile(`^[0-9a-f]{16}$`)
	sha256Pattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	partNamePattern = regexp.MustCompile(`^part-[0-9]{6}$`)
)

type Manifest struct {
	Version   int    `json:"version"`
	Archive   string `json:"archive"`
	Profile   string `json:"profile"`
	SetID     string `json:"set_id"`
	CreatedAt string `json:"created_at"`
	TotalSize int64  `json:"total_size"`
	PartSize  int64  `json:"part_size"`
	SHA256    string `json:"sha256"`
	Parts     []Part `json:"parts"`
}

type Part struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func buildManifest(localPath, profile, archive, setID string, partSize int64, createdAt time.Time) (*Manifest, error) {
	if partSize <= 0 {
		return nil, errors.New("part size must be greater than zero")
	}
	file, err := os.Open(localPath)
	if err != nil {
		return nil, fmt.Errorf("open local archive: %w", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect local archive: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("local archive is not a regular file")
	}
	if info.Size() <= 0 {
		return nil, errors.New("local archive must not be empty")
	}

	manifest := &Manifest{
		Version:   manifestVersion,
		Archive:   archive,
		Profile:   profile,
		SetID:     setID,
		CreatedAt: createdAt.UTC().Truncate(time.Second).Format(time.RFC3339),
		TotalSize: info.Size(),
		PartSize:  partSize,
	}
	fileHash := sha256.New()
	for index, size := range splitParts(info.Size(), partSize) {
		partHash := sha256.New()
		written, err := io.Copy(io.MultiWriter(fileHash, partHash), io.LimitReader(file, size))
		if err != nil {
			return nil, fmt.Errorf("hash local archive part %d: %w", index, err)
		}
		if written != size {
			return nil, fmt.Errorf("local archive changed while reading part %d: read %d of %d bytes", index, written, size)
		}
		manifest.Parts = append(manifest.Parts, Part{
			Name:   fmt.Sprintf("%s%06d", partNamePrefix, index),
			Size:   size,
			SHA256: hex.EncodeToString(partHash.Sum(nil)),
		})
	}
	manifest.SHA256 = hex.EncodeToString(fileHash.Sum(nil))
	if err := validateManifest(manifest, profile, archive); err != nil {
		return nil, fmt.Errorf("validate generated manifest: %w", err)
	}
	return manifest, nil
}

func splitParts(totalSize, partSize int64) []int64 {
	if totalSize <= 0 || partSize <= 0 {
		return nil
	}
	sizes := make([]int64, 0, (totalSize-1)/partSize+1)
	for remaining := totalSize; remaining > 0; {
		size := min(remaining, partSize)
		sizes = append(sizes, size)
		remaining -= size
	}
	return sizes
}

func parseManifest(data []byte, profile, archive string) (*Manifest, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var manifest Manifest
	if err := decoder.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple JSON values are not supported")
		}
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	if err := validateManifest(&manifest, profile, archive); err != nil {
		return nil, err
	}
	return &manifest, nil
}

func validateManifest(manifest *Manifest, profile, archive string) error {
	if manifest == nil {
		return errors.New("manifest is missing")
	}
	if manifest.Version != manifestVersion {
		return fmt.Errorf("manifest version is %d, want %d", manifest.Version, manifestVersion)
	}
	if manifest.Archive != archive || path.Base(manifest.Archive) != manifest.Archive || strings.Contains(manifest.Archive, "/") {
		return fmt.Errorf("manifest archive %q does not match %q", manifest.Archive, archive)
	}
	if _, valid := backup.ParseArchiveName(profile, manifest.Archive); !valid {
		return fmt.Errorf("manifest archive %q is not valid for profile %q", manifest.Archive, profile)
	}
	if manifest.Profile != profile {
		return fmt.Errorf("manifest profile %q does not match %q", manifest.Profile, profile)
	}
	if !setIDPattern.MatchString(manifest.SetID) {
		return errors.New("manifest set_id must be 16 lowercase hexadecimal characters")
	}
	if _, err := time.Parse(time.RFC3339, manifest.CreatedAt); err != nil {
		return fmt.Errorf("manifest created_at is invalid: %w", err)
	}
	if manifest.TotalSize <= 0 {
		return errors.New("manifest total_size must be greater than zero")
	}
	if manifest.PartSize <= 0 {
		return errors.New("manifest part_size must be greater than zero")
	}
	if !sha256Pattern.MatchString(manifest.SHA256) {
		return errors.New("manifest sha256 must be 64 lowercase hexadecimal characters")
	}
	if len(manifest.Parts) == 0 {
		return errors.New("manifest parts must not be empty")
	}

	seen := make(map[string]struct{}, len(manifest.Parts))
	var total int64
	for index, part := range manifest.Parts {
		wantName := fmt.Sprintf("%s%06d", partNamePrefix, index)
		if !partNamePattern.MatchString(part.Name) || part.Name != wantName {
			return fmt.Errorf("manifest parts[%d].name is %q, want %q", index, part.Name, wantName)
		}
		if _, exists := seen[part.Name]; exists {
			return fmt.Errorf("manifest contains duplicate part %q", part.Name)
		}
		seen[part.Name] = struct{}{}
		if part.Size <= 0 || part.Size > manifest.PartSize {
			return fmt.Errorf("manifest parts[%d].size is invalid", index)
		}
		if index < len(manifest.Parts)-1 && part.Size != manifest.PartSize {
			return fmt.Errorf("manifest parts[%d].size must equal part_size", index)
		}
		if !sha256Pattern.MatchString(part.SHA256) {
			return fmt.Errorf("manifest parts[%d].sha256 is invalid", index)
		}
		if total > manifest.TotalSize-part.Size {
			return errors.New("manifest part sizes exceed total_size")
		}
		total += part.Size
	}
	if total != manifest.TotalSize {
		return fmt.Errorf("manifest part sizes total %d, want %d", total, manifest.TotalSize)
	}
	return nil
}

func manifestBytes(manifest *Manifest) ([]byte, error) {
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode manifest: %w", err)
	}
	data = append(data, '\n')
	if len(data) > maxManifestSize {
		return nil, fmt.Errorf("manifest exceeds size limit of %d bytes", maxManifestSize)
	}
	return data, nil
}

func manifestsEqual(left, right *Manifest) bool {
	return reflect.DeepEqual(left, right)
}
