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
	"time"

	"github.com/SpiralTower/cnb-sync/internal/backup"
	"github.com/SpiralTower/cnb-sync/internal/config"
	"github.com/SpiralTower/cnb-sync/internal/progress"
	"github.com/studio-b12/gowebdav"
)

type Client struct {
	client *gowebdav.Client
	root   string
}

type Archive struct {
	Name     string
	Category string
	Time     time.Time
	Size     int64
}

func NewClient(cfg config.WebDAVConfig) (*Client, error) {
	authorizer, err := newAuthorizer(cfg)
	if err != nil {
		return nil, err
	}
	client := gowebdav.NewAuthClient(cfg.BaseURL, authorizer)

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
	client.SetTransport(transport)
	return &Client{client: client, root: cfg.RemoteRoot}, nil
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
	if err := c.client.MkdirAll(c.categoryPath(profile), 0o755); err != nil {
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
	archives := make([]Archive, 0, len(files))
	for _, file := range files {
		if file.IsDir() {
			continue
		}
		at, valid := backup.ParseArchiveName(profile.Name, file.Name())
		if !valid {
			continue
		}
		archives = append(archives, Archive{
			Name:     file.Name(),
			Category: profile.Name,
			Time:     at,
			Size:     file.Size(),
		})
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
	_, err := c.client.Stat(c.filePath(profile, name))
	if err == nil {
		return true, nil
	}
	if gowebdav.IsErrNotFound(err) {
		return false, nil
	}
	return false, fmt.Errorf("inspect remote archive: %w", err)
}

func (c *Client) Upload(profile config.Profile, name, localPath string, overwrite bool, reporter *progress.Reporter) error {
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
	if err := c.client.WriteStreamWithLength(partPath, source, info.Size(), 0o600); err != nil {
		_ = c.client.Remove(partPath)
		return fmt.Errorf("upload encrypted archive: %w", err)
	}
	if err := c.client.Rename(partPath, finalPath, overwrite); err != nil {
		_ = c.client.Remove(partPath)
		return fmt.Errorf("publish remote archive: %w", err)
	}
	return nil
}

func (c *Client) Download(profile config.Profile, name, destination string, size int64, reporter *progress.Reporter) error {
	stream, err := c.client.ReadStream(c.filePath(profile, name))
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
