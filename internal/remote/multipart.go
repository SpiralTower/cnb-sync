package remote

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path"
	"sync"
	"time"

	"github.com/SpiralTower/cnb-sync/internal/config"
	"github.com/SpiralTower/cnb-sync/internal/progress"
	"github.com/studio-b12/gowebdav"
)

var ErrArchiveComplete = errors.New("archive upload is already complete")

const multipartRetryBase = 100 * time.Millisecond

func (c *Client) UploadMultipart(
	profile config.Profile,
	name, localPath string,
	overwrite bool,
	uploadConfig config.UploadConfig,
	now time.Time,
	reporter *progress.Reporter,
) error {
	exists, err := c.Exists(profile, name)
	if err != nil {
		return err
	}
	if exists && !overwrite {
		return fmt.Errorf("remote archive %s already exists", name)
	}

	oldManifest, oldLegacy, err := c.previousArchive(profile, name)
	if err != nil {
		return err
	}
	setID, err := newSetID()
	if err != nil {
		return err
	}
	partSize, err := partSizeBytes(uploadConfig)
	if err != nil {
		return err
	}
	manifest, err := buildManifest(localPath, profile.Name, name, setID, partSize, now)
	if err != nil {
		return err
	}
	if err := c.EnsureCategory(profile); err != nil {
		return err
	}
	if err := c.writeManifest(c.stagingManifestPath(profile, name), manifest); err != nil {
		return fmt.Errorf("upload staging manifest: %w", err)
	}
	return c.finishMultipart(profile, name, localPath, overwrite, oldManifest, oldLegacy, uploadConfig, manifest, nil, reporter)
}

func (c *Client) ResumeMultipart(
	profile config.Profile,
	name, localPath string,
	uploadConfig config.UploadConfig,
	reporter *progress.Reporter,
) error {
	exists, err := c.Exists(profile, name)
	if err != nil {
		return err
	}
	if exists {
		return ErrArchiveComplete
	}

	stagingExists, err := c.pathExists(c.stagingManifestPath(profile, name))
	if err != nil {
		return fmt.Errorf("inspect staging manifest: %w", err)
	}

	var manifest *Manifest
	var existing map[string]int64
	if stagingExists {
		staging, err := c.readStagingManifest(profile, name)
		if err != nil {
			return err
		}
		createdAt, _ := time.Parse(time.RFC3339, staging.CreatedAt)
		manifest, err = buildManifest(localPath, profile.Name, name, staging.SetID, staging.PartSize, createdAt)
		if err != nil {
			return err
		}
		if !manifestsEqual(staging, manifest) {
			return errors.New("local archive no longer matches the staging manifest")
		}
		existing, err = c.remotePartSizes(c.partsPath(profile, name, manifest.SetID))
		if err != nil {
			return err
		}
	} else {
		setID, err := newSetID()
		if err != nil {
			return err
		}
		partSize, err := partSizeBytes(uploadConfig)
		if err != nil {
			return err
		}
		manifest, err = buildManifest(localPath, profile.Name, name, setID, partSize, time.Now())
		if err != nil {
			return err
		}
		if err := c.EnsureCategory(profile); err != nil {
			return err
		}
		if err := c.writeManifest(c.stagingManifestPath(profile, name), manifest); err != nil {
			return fmt.Errorf("upload staging manifest: %w", err)
		}
		existing = make(map[string]int64)
	}

	oldManifest, oldLegacy, err := c.previousArchive(profile, name)
	if err != nil {
		return err
	}
	return c.finishMultipart(profile, name, localPath, true, oldManifest, oldLegacy, uploadConfig, manifest, existing, reporter)
}

func (c *Client) finishMultipart(
	profile config.Profile,
	name, localPath string,
	overwrite bool,
	oldManifest *Manifest,
	oldLegacy bool,
	uploadConfig config.UploadConfig,
	manifest *Manifest,
	existing map[string]int64,
	reporter *progress.Reporter,
) error {
	partsDir := c.partsPath(profile, name, manifest.SetID)
	if err := c.ensureDirectory(partsDir); err != nil {
		return fmt.Errorf("create remote part directory: %w", err)
	}

	file, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("open local archive: %w", err)
	}
	defer file.Close()

	pending := make([]partTransfer, 0, len(manifest.Parts))
	var offset int64
	for _, part := range manifest.Parts {
		transfer := partTransfer{Part: part, offset: offset}
		if size, ok := existing[part.Name]; ok && size == part.Size {
			if reporter != nil {
				reporter.SetPartProgress(part.Name, part.Size)
			}
		} else {
			transfer.remotePath = path.Join(partsDir, part.Name)
			pending = append(pending, transfer)
		}
		offset += part.Size
	}

	if err := c.runWorkers(partsDir, uploadConfig.Concurrency, uploadConfig.Retries, file, pending, reporter); err != nil {
		return fmt.Errorf("upload archive parts: %w", err)
	}
	if err := c.verifyRemoteParts(partsDir, manifest); err != nil {
		return err
	}

	data, err := manifestBytes(manifest)
	if err != nil {
		return err
	}
	finalPath := c.manifestPath(profile, name)
	tempPath := finalPath + ".part"
	if err := c.writeBytes(tempPath, data, uploadConfig.Retries); err != nil {
		return fmt.Errorf("upload final manifest: %w", err)
	}
	if err := c.client.Rename(tempPath, finalPath, overwrite); err != nil {
		return fmt.Errorf("publish final manifest: %w", err)
	}

	_ = c.client.Remove(c.stagingManifestPath(profile, name))
	if oldManifest != nil && oldManifest.SetID != manifest.SetID {
		_ = c.client.RemoveAll(c.partsPath(profile, name, oldManifest.SetID))
	}
	if oldLegacy {
		_ = c.client.Remove(c.filePath(profile, name))
	}
	return nil
}

type partTransfer struct {
	Part       Part
	offset     int64
	remotePath string
}

func (c *Client) runWorkers(
	partsDir string,
	concurrency, retries int,
	file *os.File,
	parts []partTransfer,
	reporter *progress.Reporter,
) error {
	if len(parts) == 0 {
		return nil
	}
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > len(parts) {
		concurrency = len(parts)
	}

	jobs := make(chan partTransfer, len(parts))
	errs := make(chan error, len(parts)+concurrency)
	var workers sync.WaitGroup
	for range concurrency {
		workers.Add(1)
		go func() {
			defer workers.Done()
			client, err := c.newUploadWorker()
			if err != nil {
				errs <- err
				return
			}
			if c.config.Auth == config.AuthDigest {
				if err := client.Prepare(partsDir); err != nil {
					errs <- err
					return
				}
			}
			for part := range jobs {
				if err := c.uploadPart(client, file, part, retries, reporter); err != nil {
					errs <- err
				}
			}
		}()
	}
	for _, part := range parts {
		jobs <- part
	}
	close(jobs)
	workers.Wait()
	close(errs)

	var uploadErrors []error
	for err := range errs {
		uploadErrors = append(uploadErrors, err)
	}
	return errors.Join(uploadErrors...)
}

func (c *Client) uploadPart(
	client *uploadWorker,
	file *os.File,
	part partTransfer,
	retries int,
	reporter *progress.Reporter,
) error {
	for attempt := 0; attempt <= retries; attempt++ {
		if reporter != nil {
			reporter.SetPartProgress(part.Part.Name, 0)
		}
		err := func() error {
			source := io.NewSectionReader(file, part.offset, part.Part.Size)
			var reader io.Reader = source
			if reporter != nil {
				reader = reporter.PartReader(part.Part.Name, source)
			}
			return client.Put(part.remotePath, reader, part.Part.Size)
		}()
		if err == nil {
			if reporter != nil {
				reporter.SetPartProgress(part.Part.Name, part.Part.Size)
			}
			return nil
		}
		if attempt == retries || !retryable(err) {
			return fmt.Errorf("upload %s: %w", part.Part.Name, err)
		}
		time.Sleep(retryDelay(attempt))
	}
	return nil
}

func (c *Client) writeManifest(remotePath string, manifest *Manifest) error {
	data, err := manifestBytes(manifest)
	if err != nil {
		return err
	}
	return c.writeBytes(remotePath, data, 3)
}

func (c *Client) writeBytes(remotePath string, data []byte, retries int) error {
	for attempt := 0; attempt <= retries; attempt++ {
		err := c.put(remotePath, bytes.NewReader(data), int64(len(data)))
		if err == nil {
			return nil
		}
		if attempt == retries || !retryable(err) {
			return err
		}
		time.Sleep(retryDelay(attempt))
	}
	return nil
}

func (c *Client) remotePartSizes(partsDir string) (map[string]int64, error) {
	files, err := c.client.ReadDir(partsDir)
	if err != nil {
		if gowebdav.IsErrNotFound(err) {
			return make(map[string]int64), nil
		}
		return nil, fmt.Errorf("list remote parts: %w", err)
	}
	sizes := make(map[string]int64, len(files))
	for _, file := range files {
		if !file.IsDir() {
			sizes[file.Name()] = file.Size()
		}
	}
	return sizes, nil
}

func (c *Client) verifyRemoteParts(partsDir string, manifest *Manifest) error {
	files, err := c.client.ReadDir(partsDir)
	if err != nil {
		return fmt.Errorf("list remote parts: %w", err)
	}
	if len(files) != len(manifest.Parts) {
		return fmt.Errorf("remote part count is %d, want %d", len(files), len(manifest.Parts))
	}
	byName := make(map[string]os.FileInfo, len(files))
	for _, file := range files {
		byName[file.Name()] = file
	}
	for _, part := range manifest.Parts {
		file, ok := byName[part.Name]
		if !ok {
			return fmt.Errorf("remote part %s is missing", part.Name)
		}
		if file.IsDir() || file.Size() != part.Size {
			return fmt.Errorf("remote part %s has size %d, want %d", part.Name, file.Size(), part.Size)
		}
	}
	return nil
}

func (c *Client) previousArchive(profile config.Profile, name string) (*Manifest, bool, error) {
	manifestExists, err := c.pathExists(c.manifestPath(profile, name))
	if err != nil {
		return nil, false, fmt.Errorf("inspect previous manifest: %w", err)
	}
	var manifest *Manifest
	if manifestExists {
		manifest, err = c.readManifest(profile, name)
		if err != nil {
			return nil, false, err
		}
	}
	legacyExists, err := c.pathExists(c.filePath(profile, name))
	if err != nil {
		return nil, false, fmt.Errorf("inspect previous archive: %w", err)
	}
	return manifest, legacyExists, nil
}

func newSetID() (string, error) {
	var value [8]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate upload set id: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}

func retryable(err error) bool {
	var status gowebdav.StatusError
	if !errors.As(err, &status) {
		return true
	}
	return status.Status == http.StatusRequestTimeout ||
		status.Status == http.StatusTooManyRequests ||
		status.Status >= http.StatusInternalServerError
}

func retryDelay(attempt int) time.Duration {
	delay := multipartRetryBase << min(attempt, 6)
	return min(delay, 4*time.Second)
}

func partSizeBytes(uploadConfig config.UploadConfig) (int64, error) {
	const bytesPerMiB = int64(1024 * 1024)
	if uploadConfig.PartSizeMiB <= 0 || uploadConfig.PartSizeMiB > math.MaxInt64/bytesPerMiB {
		return 0, errors.New("upload part size is out of range")
	}
	return uploadConfig.PartSizeMiB * bytesPerMiB, nil
}
