package remote

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/SpiralTower/cnb-sync/internal/backup"
	"github.com/SpiralTower/cnb-sync/internal/config"
	"github.com/SpiralTower/cnb-sync/internal/progress"
	"github.com/studio-b12/gowebdav"
)

type Client struct {
	client      *gowebdav.Client
	config      config.WebDAVConfig
	transport   *http.Transport
	root        string
	concurrency int
	retries     int
}

type Archive struct {
	Name      string
	Category  string
	Time      time.Time
	Size      int64
	Multipart bool
	manifest  *Manifest
}

func NewClient(cfg config.WebDAVConfig) (*Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.InsecureSkipVerify {
		// This option is explicit in configuration because it disables the
		// security guarantee provided by HTTPS.
		tlsConfig.InsecureSkipVerify = true //nolint:gosec
	}
	if cfg.CAFile != "" {
		pool, err := config.LoadCertPool(cfg.CAFile)
		if err != nil {
			return nil, err
		}
		tlsConfig.RootCAs = pool
	}
	transport.TLSClientConfig = tlsConfig
	client, err := newDAVClient(cfg, transport)
	if err != nil {
		return nil, err
	}
	return &Client{
		client:      client,
		config:      cfg,
		transport:   transport,
		root:        cfg.RemoteRoot,
		concurrency: 4,
		retries:     3,
	}, nil
}

func (c *Client) ConfigureUpload(cfg config.UploadConfig) {
	c.concurrency = cfg.Concurrency
	c.retries = cfg.Retries
}

func newDAVClient(cfg config.WebDAVConfig, transport http.RoundTripper) (*gowebdav.Client, error) {
	authorizer, err := newAuthorizer(cfg)
	if err != nil {
		return nil, err
	}
	client := gowebdav.NewAuthClient(cfg.BaseURL, authorizer)
	client.SetTransport(transport)
	return client, nil
}

func (c *Client) workerClient() (*gowebdav.Client, error) {
	return newDAVClient(c.config, c.transport)
}

func newAuthorizer(cfg config.WebDAVConfig) (gowebdav.Authorizer, error) {
	switch cfg.Auth {
	case config.AuthBasic:
		return gowebdav.NewPreemptiveAuth(&basicAuthenticator{
			username: cfg.Username,
			password: cfg.Password,
		}), nil
	case config.AuthDigest:
		authorizer := gowebdav.NewEmptyAuth()
		authorizer.AddAuthenticator("digest", func(_ *http.Client, response *http.Response, _ string) (gowebdav.Authenticator, error) {
			return gowebdav.NewDigestAuth(cfg.Username, cfg.Password, response)
		})
		return authorizer, nil
	default:
		return nil, fmt.Errorf("unsupported WebDAV authentication method %q", cfg.Auth)
	}
}

func (c *Client) EnsureCategory(profile config.Profile) error {
	if err := c.ensureDirectory(c.categoryPath(profile)); err != nil {
		return fmt.Errorf("create remote category: %w", err)
	}
	return nil
}

func (c *Client) List(profile config.Profile) ([]Archive, error) {
	files, err := c.client.ReadDir(c.categoryPath(profile))
	if err != nil {
		if gowebdav.IsErrNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list remote archives: %w", err)
	}
	archivesByName := make(map[string]Archive, len(files))
	for _, file := range files {
		if file.IsDir() {
			continue
		}
		name := file.Name()
		multipart := false
		if logical, ok := strings.CutSuffix(name, manifestSuffix); ok {
			name = logical
			multipart = true
		} else if strings.HasSuffix(name, stagingManifestSuffix) || strings.HasSuffix(name, ".part") {
			continue
		}
		at, valid := backup.ParseArchiveName(profile.Name, name)
		if !valid {
			continue
		}
		archive := Archive{
			Name:      name,
			Category:  profile.Name,
			Time:      at,
			Size:      file.Size(),
			Multipart: multipart,
		}
		if multipart {
			manifest, err := c.readManifest(profile, name)
			if err != nil {
				return nil, err
			}
			archive.Size = manifest.TotalSize
			archive.manifest = manifest
		}
		previous, exists := archivesByName[name]
		if exists && previous.Multipart && !multipart {
			continue
		}
		archivesByName[name] = archive
	}
	archives := make([]Archive, 0, len(archivesByName))
	for _, archive := range archivesByName {
		archives = append(archives, archive)
	}
	sort.Slice(archives, func(i, j int) bool {
		if archives[i].Time.Equal(archives[j].Time) {
			return archives[i].Name > archives[j].Name
		}
		return archives[i].Time.After(archives[j].Time)
	})
	return archives, nil
}

func (c *Client) Exists(profile config.Profile, name string) (bool, error) {
	legacy, err := c.pathExists(c.filePath(profile, name))
	if err != nil {
		return false, fmt.Errorf("inspect remote archive: %w", err)
	}
	manifest, err := c.pathExists(c.manifestPath(profile, name))
	if err != nil {
		return false, fmt.Errorf("inspect remote archive manifest: %w", err)
	}
	return legacy || manifest, nil
}

func (c *Client) Upload(profile config.Profile, name, localPath string, overwrite bool, reporter *progress.Reporter) error {
	oldManifest, _, err := c.previousArchive(profile, name)
	if err != nil {
		return err
	}
	if err := c.EnsureCategory(profile); err != nil {
		return err
	}
	file, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("open local archive: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspect local archive: %w", err)
	}

	finalPath := c.filePath(profile, name)
	partPath := finalPath + ".part"
	var source io.Reader = file
	if reporter != nil {
		source = reporter.Reader(source)
	}
	if err := c.put(partPath, source, info.Size()); err != nil {
		_ = c.client.Remove(partPath)
		return fmt.Errorf("upload encrypted archive: %w", err)
	}
	if err := c.client.Rename(partPath, finalPath, overwrite); err != nil {
		_ = c.client.Remove(partPath)
		return fmt.Errorf("publish remote archive: %w", err)
	}
	if oldManifest != nil {
		_ = c.client.Remove(c.manifestPath(profile, name))
		_ = c.client.RemoveAll(c.partsPath(profile, name, oldManifest.SetID))
	}
	return nil
}

func (c *Client) put(remotePath string, source io.Reader, size int64) error {
	worker, err := c.newUploadWorker()
	if err != nil {
		return err
	}
	if c.config.Auth == config.AuthDigest {
		if err := worker.Prepare(remotePath); err != nil {
			return err
		}
	}
	return worker.Put(remotePath, source, size)
}

func (c *Client) Download(profile config.Profile, archive Archive, destination string, reporter *progress.Reporter) error {
	if archive.Multipart {
		if archive.manifest == nil {
			manifest, err := c.readManifest(profile, archive.Name)
			if err != nil {
				return err
			}
			archive.manifest = manifest
			archive.Size = manifest.TotalSize
		}
		return c.downloadMultipart(profile, archive, destination, reporter)
	}
	stream, err := c.client.ReadStream(c.filePath(profile, archive.Name))
	if err != nil {
		return fmt.Errorf("download encrypted archive: %w", err)
	}
	defer stream.Close()

	file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create temporary download: %w", err)
	}
	var sink io.Writer = file
	if reporter != nil {
		sink = io.MultiWriter(file, reporter)
	}
	_, copyErr := io.Copy(sink, stream)
	closeErr := file.Close()
	if copyErr != nil {
		_ = os.Remove(destination)
		return fmt.Errorf("write downloaded archive: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(destination)
		return fmt.Errorf("close downloaded archive: %w", closeErr)
	}
	return nil
}

func (c *Client) categoryPath(profile config.Profile) string {
	return path.Join("/", c.root, profile.RemoteDir)
}

func (c *Client) filePath(profile config.Profile, name string) string {
	return path.Join(c.categoryPath(profile), name)
}

func (c *Client) manifestPath(profile config.Profile, name string) string {
	return c.filePath(profile, name+manifestSuffix)
}

func (c *Client) stagingManifestPath(profile config.Profile, name string) string {
	return c.filePath(profile, name+stagingManifestSuffix)
}

func (c *Client) partsPath(profile config.Profile, name, setID string) string {
	return c.filePath(profile, name+partsSuffix+"/"+setID)
}

func (c *Client) pathExists(name string) (bool, error) {
	_, err := c.client.Stat(name)
	if err == nil {
		return true, nil
	}
	if gowebdav.IsErrNotFound(err) {
		return false, nil
	}
	return false, err
}

func (c *Client) ensureDirectory(name string) error {
	info, err := c.client.Stat(name)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", name)
		}
		return nil
	}
	if !gowebdav.IsErrNotFound(err) {
		return err
	}
	if err := c.client.MkdirAll(name, 0o755); err != nil {
		if info, statErr := c.client.Stat(name); statErr == nil && info.IsDir() {
			return nil
		}
		return err
	}
	return nil
}

func (c *Client) readManifest(profile config.Profile, archive string) (*Manifest, error) {
	data, err := c.readSmallFile(c.manifestPath(profile, archive))
	if err != nil {
		return nil, fmt.Errorf("read manifest for %s: %w", archive, err)
	}
	manifest, err := parseManifest(data, profile.Name, archive)
	if err != nil {
		return nil, fmt.Errorf("validate manifest for %s: %w", archive, err)
	}
	return manifest, nil
}

func (c *Client) readStagingManifest(profile config.Profile, archive string) (*Manifest, error) {
	data, err := c.readSmallFile(c.stagingManifestPath(profile, archive))
	if err != nil {
		return nil, fmt.Errorf("read staging manifest for %s: %w", archive, err)
	}
	manifest, err := parseManifest(data, profile.Name, archive)
	if err != nil {
		return nil, fmt.Errorf("validate staging manifest for %s: %w", archive, err)
	}
	return manifest, nil
}

func (c *Client) readSmallFile(name string) ([]byte, error) {
	stream, err := c.client.ReadStream(name)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	data, err := io.ReadAll(io.LimitReader(stream, maxManifestSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxManifestSize {
		return nil, errors.New("manifest exceeds size limit")
	}
	return data, nil
}

type basicAuthenticator struct {
	username string
	password string
}

func (b *basicAuthenticator) Authorize(_ *http.Client, request *http.Request, _ string) error {
	request.SetBasicAuth(b.username, b.password)
	return nil
}

func (b *basicAuthenticator) Verify(_ *http.Client, response *http.Response, _ string) (bool, error) {
	if response.StatusCode == http.StatusUnauthorized {
		return false, errors.New("WebDAV basic authentication failed")
	}
	return false, nil
}

func (b *basicAuthenticator) Clone() gowebdav.Authenticator {
	copy := *b
	return &copy
}

func (b *basicAuthenticator) Close() error { return nil }
