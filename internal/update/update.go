package update

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultLatestURL   = "https://github.com/SpiralTower/cnb-sync/releases/latest"
	defaultReleaseBase = "https://github.com/SpiralTower/cnb-sync/releases/download"
	requestTimeout     = 10 * time.Second
	downloadTimeout    = 2 * time.Minute
	maxRedirects       = 5
)

// Version is a normalized vMAJOR.MINOR.PATCH release version.
type Version struct {
	Major uint64
	Minor uint64
	Patch uint64
}

// ParseVersion parses vMAJOR.MINOR.PATCH or MAJOR.MINOR.PATCH.
func ParseVersion(value string) (Version, error) {
	value = strings.TrimPrefix(strings.TrimSpace(value), "v")
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return Version{}, fmt.Errorf("invalid release version %q", value)
	}
	numbers := make([]uint64, len(parts))
	for index, part := range parts {
		if part == "" {
			return Version{}, fmt.Errorf("invalid release version %q", value)
		}
		for _, character := range part {
			if character < '0' || character > '9' {
				return Version{}, fmt.Errorf("invalid release version %q", value)
			}
		}
		number, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return Version{}, fmt.Errorf("invalid release version %q: %w", value, err)
		}
		numbers[index] = number
	}
	return Version{Major: numbers[0], Minor: numbers[1], Patch: numbers[2]}, nil
}

func (v Version) String() string {
	return fmt.Sprintf("v%d.%d.%d", v.Major, v.Minor, v.Patch)
}

// Compare returns -1 when v is older than other, 0 when they are equal, and
// 1 when v is newer than other.
func (v Version) Compare(other Version) int {
	for _, pair := range [][2]uint64{
		{v.Major, other.Major},
		{v.Minor, other.Minor},
		{v.Patch, other.Patch},
	} {
		switch {
		case pair[0] < pair[1]:
			return -1
		case pair[0] > pair[1]:
			return 1
		}
	}
	return 0
}

// Service checks releases and installs the selected version.
type Service interface {
	Latest(context.Context) (Version, error)
	Install(context.Context, Version) error
}

// Client checks GitHub Releases and replaces the running executable.
type Client struct {
	LatestURL      string
	ReleaseBaseURL string

	httpClient     *http.Client
	downloadClient *http.Client
	executable     func() (string, error)
	goos           string
	goarch         string
	rename         func(string, string) error
}

// NewClient returns a client configured for the current cnb-sync release
// assets and executable.
func NewClient() *Client {
	return &Client{
		LatestURL:      DefaultLatestURL,
		ReleaseBaseURL: defaultReleaseBase,
		httpClient: &http.Client{
			Timeout: requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		downloadClient: &http.Client{Timeout: downloadTimeout},
		executable:     os.Executable,
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		rename:         os.Rename,
	}
}

// Latest resolves the latest release tag from the latest-release redirect.
func (c *Client) Latest(ctx context.Context) (Version, error) {
	location, err := url.Parse(c.LatestURL)
	if err != nil {
		return Version{}, fmt.Errorf("parse latest release URL: %w", err)
	}
	for redirects := 0; redirects <= maxRedirects; redirects++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, location.String(), nil)
		if err != nil {
			return Version{}, fmt.Errorf("create latest release request: %w", err)
		}
		request.Header.Set("User-Agent", "cnb-sync")
		response, err := c.httpClient.Do(request)
		if err != nil {
			return Version{}, fmt.Errorf("check latest release: %w", err)
		}
		_ = response.Body.Close()

		if response.StatusCode >= http.StatusMultipleChoices && response.StatusCode < http.StatusBadRequest {
			redirect := response.Header.Get("Location")
			if redirect == "" {
				return Version{}, fmt.Errorf("latest release redirected without a location")
			}
			next, err := location.Parse(redirect)
			if err != nil {
				return Version{}, fmt.Errorf("parse latest release redirect: %w", err)
			}
			if version, ok := versionFromReleasePath(next.Path); ok {
				return version, nil
			}
			location = next
			continue
		}
		if response.StatusCode == http.StatusOK {
			if version, ok := versionFromReleasePath(response.Request.URL.Path); ok {
				return version, nil
			}
		}
		return Version{}, fmt.Errorf("latest release returned HTTP %s", response.Status)
	}
	return Version{}, fmt.Errorf("latest release exceeded %d redirects", maxRedirects)
}

func versionFromReleasePath(path string) (Version, bool) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 2 || parts[len(parts)-2] != "tag" {
		return Version{}, false
	}
	version, err := ParseVersion(parts[len(parts)-1])
	if err != nil {
		return Version{}, false
	}
	return version, true
}

// Install downloads and verifies the release asset, then atomically replaces
// the executable's resolved target.
func (c *Client) Install(ctx context.Context, version Version) error {
	asset, err := c.assetName()
	if err != nil {
		return err
	}
	target, err := c.targetExecutable()
	if err != nil {
		return err
	}
	checksumURL := c.releaseURL(version, "checksums.txt")
	checksum, err := c.fetchChecksum(ctx, checksumURL, asset)
	if err != nil {
		return err
	}

	file, err := os.CreateTemp(filepath.Dir(target), ".cnb-sync-update-*")
	if err != nil {
		return fmt.Errorf("create update file: %w", err)
	}
	tempPath := file.Name()
	defer func() {
		if tempPath != "" {
			_ = os.Remove(tempPath)
		}
	}()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.releaseURL(version, asset), nil)
	if err != nil {
		_ = file.Close()
		return fmt.Errorf("create release download request: %w", err)
	}
	request.Header.Set("User-Agent", "cnb-sync")
	response, err := c.downloadClient.Do(request)
	if err != nil {
		_ = file.Close()
		return fmt.Errorf("download release asset: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_ = file.Close()
		return fmt.Errorf("download release asset: HTTP %s", response.Status)
	}

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(file, hasher), response.Body)
	if err != nil {
		_ = file.Close()
		return fmt.Errorf("download release asset: %w", err)
	}
	if response.ContentLength >= 0 && written != response.ContentLength {
		_ = file.Close()
		return fmt.Errorf("download release asset: received %d of %d bytes", written, response.ContentLength)
	}
	if subtle.ConstantTimeCompare(hasher.Sum(nil), checksum[:]) != 1 {
		_ = file.Close()
		return fmt.Errorf("release asset %s failed SHA-256 verification", asset)
	}
	if err := file.Chmod(0o755); err != nil {
		_ = file.Close()
		return fmt.Errorf("set release asset permissions: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync release asset: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close release asset: %w", err)
	}
	if err := c.rename(tempPath, target); err != nil {
		return fmt.Errorf("replace executable %s: %w", target, err)
	}
	tempPath = ""
	if directory, err := os.Open(filepath.Dir(target)); err == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}
	return nil
}

func (c *Client) assetName() (string, error) {
	if c.goos != "linux" {
		return "", fmt.Errorf("automatic updates are only supported on Linux, not %s", c.goos)
	}
	switch c.goarch {
	case "amd64", "arm64":
		return "cnb-sync-linux-" + c.goarch, nil
	default:
		return "", fmt.Errorf("automatic updates are not supported on architecture %s", c.goarch)
	}
}

func (c *Client) targetExecutable() (string, error) {
	executable, err := c.executable()
	if err != nil {
		return "", fmt.Errorf("locate current executable: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return "", fmt.Errorf("resolve current executable: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("inspect current executable: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("current executable is not a regular file: %s", resolved)
	}
	return resolved, nil
}

func (c *Client) releaseURL(version Version, name string) string {
	return strings.TrimRight(c.ReleaseBaseURL, "/") + "/" + version.String() + "/" + name
}

func (c *Client) fetchChecksum(ctx context.Context, location, asset string) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return zero, fmt.Errorf("create checksum request: %w", err)
	}
	request.Header.Set("User-Agent", "cnb-sync")
	response, err := c.downloadClient.Do(request)
	if err != nil {
		return zero, fmt.Errorf("download checksums: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return zero, fmt.Errorf("download checksums: HTTP %s", response.Status)
	}
	sum, err := checksumForAsset(response.Body, asset)
	if err != nil {
		return zero, fmt.Errorf("read checksums: %w", err)
	}
	return sum, nil
}

func checksumForAsset(reader io.Reader, asset string) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	scanner := bufio.NewScanner(io.LimitReader(reader, 1<<20))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return zero, fmt.Errorf("invalid checksum line %q", scanner.Text())
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name != asset {
			continue
		}
		decoded, err := hex.DecodeString(fields[0])
		if err != nil || len(decoded) != sha256.Size {
			return zero, fmt.Errorf("invalid SHA-256 for %s", asset)
		}
		var sum [sha256.Size]byte
		copy(sum[:], decoded)
		return sum, nil
	}
	if err := scanner.Err(); err != nil {
		return zero, err
	}
	return zero, fmt.Errorf("checksums.txt does not contain %s", asset)
}

// IsDevelopment reports whether version identifies an unversioned development
// build.
func IsDevelopment(version string) bool {
	return strings.TrimSpace(version) == "dev"
}
