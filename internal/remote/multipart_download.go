package remote

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sync"
	"time"

	"github.com/SpiralTower/cnb-sync/internal/config"
	"github.com/SpiralTower/cnb-sync/internal/progress"
	"github.com/studio-b12/gowebdav"
)

var errPermanentDownload = errors.New("downloaded archive is corrupt")

func (c *Client) downloadMultipart(
	profile config.Profile,
	archive Archive,
	destination string,
	reporter *progress.Reporter,
) error {
	manifest := archive.manifest
	if err := validateManifest(manifest, profile.Name, archive.Name); err != nil {
		return fmt.Errorf("validate manifest for %s: %w", archive.Name, err)
	}
	partsDir := c.partsPath(profile, archive.Name, manifest.SetID)
	if err := c.verifyRemoteParts(partsDir, manifest); err != nil {
		return fmt.Errorf("verify remote parts: %w", err)
	}

	file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("create temporary download: %w", err)
	}
	success := false
	defer func() {
		if !success {
			_ = file.Close()
			_ = os.Remove(destination)
		}
	}()
	if err := file.Truncate(manifest.TotalSize); err != nil {
		return fmt.Errorf("allocate temporary download: %w", err)
	}

	retries := c.uploadRetries()
	concurrency := c.uploadConcurrency()
	if err := c.downloadParts(profile, partsDir, manifest, file, concurrency, retries, reporter); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync downloaded archive: %w", err)
	}
	if err := verifyLocalArchive(file, destination, manifest); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close downloaded archive: %w", err)
	}
	success = true
	return nil
}

func (c *Client) downloadParts(
	profile config.Profile,
	partsDir string,
	manifest *Manifest,
	file *os.File,
	concurrency, retries int,
	reporter *progress.Reporter,
) error {
	jobs := make([]partTransfer, len(manifest.Parts))
	var offset int64
	for index, part := range manifest.Parts {
		jobs[index] = partTransfer{
			Part:       part,
			offset:     offset,
			remotePath: path.Join(partsDir, part.Name),
		}
		offset += part.Size
	}
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > len(jobs) {
		concurrency = len(jobs)
	}

	work := make(chan partTransfer, len(jobs))
	errs := make(chan error, len(jobs)+concurrency)
	var workers sync.WaitGroup
	for range concurrency {
		workers.Add(1)
		go func() {
			defer workers.Done()
			client, err := c.workerClient()
			if err != nil {
				errs <- err
				return
			}
			for part := range work {
				if err := downloadPart(client, file, part, retries, reporter); err != nil {
					errs <- err
				}
			}
		}()
	}
	for _, part := range jobs {
		work <- part
	}
	close(work)
	workers.Wait()
	close(errs)

	var downloadErrors []error
	for err := range errs {
		downloadErrors = append(downloadErrors, err)
	}
	return errors.Join(downloadErrors...)
}

func downloadPart(
	client *gowebdav.Client,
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
			stream, err := client.ReadStream(part.remotePath)
			if err != nil {
				return err
			}
			defer stream.Close()

			hash := sha256.New()
			writer := io.NewOffsetWriter(file, part.offset)
			var source io.Reader = stream
			if reporter != nil {
				source = reporter.PartReader(part.Part.Name, source)
			}
			written, err := io.Copy(io.MultiWriter(writer, hash), source)
			if err != nil {
				return err
			}
			if written != part.Part.Size {
				return fmt.Errorf("%w: part %s has %d bytes, want %d", errPermanentDownload, part.Part.Name, written, part.Part.Size)
			}
			got := hex.EncodeToString(hash.Sum(nil))
			if got != part.Part.SHA256 {
				return fmt.Errorf("%w: part %s sha256 is %s, want %s", errPermanentDownload, part.Part.Name, got, part.Part.SHA256)
			}
			return nil
		}()
		if err == nil {
			if reporter != nil {
				reporter.SetPartProgress(part.Part.Name, part.Part.Size)
			}
			return nil
		}
		if attempt == retries || errors.Is(err, errPermanentDownload) || !retryable(err) {
			return fmt.Errorf("download %s: %w", part.Part.Name, err)
		}
		sleepRetry(attempt)
	}
	return nil
}

func verifyLocalArchive(file *os.File, destination string, manifest *Manifest) error {
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspect downloaded archive: %w", err)
	}
	if info.Size() != manifest.TotalSize {
		return fmt.Errorf("downloaded archive has %d bytes, want %d", info.Size(), manifest.TotalSize)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("seek downloaded archive: %w", err)
	}
	hash := sha256.New()
	written, err := io.Copy(hash, file)
	if err != nil {
		return fmt.Errorf("hash downloaded archive %s: %w", destination, err)
	}
	if written != manifest.TotalSize {
		return fmt.Errorf("hashed %d downloaded bytes, want %d", written, manifest.TotalSize)
	}
	got := hex.EncodeToString(hash.Sum(nil))
	if got != manifest.SHA256 {
		return fmt.Errorf("%w: archive sha256 is %s, want %s", errPermanentDownload, got, manifest.SHA256)
	}
	return nil
}

func (c *Client) uploadConcurrency() int {
	if c.concurrency < 1 {
		return 4
	}
	return c.concurrency
}

func (c *Client) uploadRetries() int {
	if c.retries < 0 {
		return 0
	}
	return c.retries
}

func sleepRetry(attempt int) {
	// Kept separate so both multipart paths share the same backoff.
	time.Sleep(retryDelay(attempt))
}
