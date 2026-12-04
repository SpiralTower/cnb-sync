package config

import (
	"bytes"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	ConfigDir  = "/root/.cnb-sync"
	ConfigPath = ConfigDir + "/cnb-sync-conf.conf"
)

const (
	LanguageChinese = "zh-CN"
	LanguageEnglish = "en-US"
	AuthBasic       = "basic"
	AuthDigest      = "digest"
	RestoreReplace  = "replace"
	RestoreMerge    = "merge"
	RestoreAsk      = "ask"
)

var profileNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

type Config struct {
	Language    string        `yaml:"language"`
	RestoreMode string        `yaml:"restore_mode"`
	WebDAV      WebDAVConfig  `yaml:"webdav"`
	Storage     StorageConfig `yaml:"storage"`
	Archive     ArchiveConfig `yaml:"archive"`
	Profiles    []Profile     `yaml:"profiles"`

	restoreModeSet bool
}

type WebDAVConfig struct {
	BaseURL            string `yaml:"base_url"`
	Username           string `yaml:"username"`
	Password           string `yaml:"password"`
	Auth               string `yaml:"auth"`
	RemoteRoot         string `yaml:"remote_root"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify"`
	CAFile             string `yaml:"ca_file"`
}

type StorageConfig struct {
	TempDir string `yaml:"temp_dir"`
}

type ArchiveConfig struct {
	Password string `yaml:"password"`
}

type Profile struct {
	Name      string `yaml:"name"`
	SourceDir string `yaml:"source_dir"`
	RemoteDir string `yaml:"remote_dir"`
	Password  string `yaml:"password"`
}

func Defaults() Config {
	return Config{
		Language:    LanguageChinese,
		RestoreMode: RestoreAsk,
		WebDAV: WebDAVConfig{
			Auth:       AuthBasic,
			RemoteRoot: "/backup",
		},
		Storage: StorageConfig{TempDir: "/opt/cnb-sync"},
	}
}

func (c Config) Profile(name string) (Profile, bool) {
	for _, profile := range c.Profiles {
		if profile.Name == name {
			return profile, true
		}
	}
	return Profile{}, false
}

func (p Profile) EncryptionPassword(c Config) string {
	if p.Password != "" {
		return p.Password
	}
	return c.Archive.Password
}

func Load(path string) (Config, error) {
	info, err := os.Stat(path)
	if err != nil {
		return Config{}, err
	}
	if !info.Mode().IsRegular() {
		return Config{}, fmt.Errorf("config is not a regular file: %s", path)
	}
	if err := ensureMode(filepath.Dir(path), 0o700); err != nil {
		return Config{}, fmt.Errorf("secure config directory: %w", err)
	}
	if err := ensureMode(path, 0o600); err != nil {
		return Config{}, fmt.Errorf("secure config file: %w", err)
	}

	file, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("open config: %w", err)
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}

	cfg := Defaults()
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple YAML documents are not supported")
		}
		return Config{}, fmt.Errorf("parse config: %w", err)
	}

	cfg.restoreModeSet = hasTopLevelKey(data, "restore_mode")
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func Save(path string, cfg Config) error {
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if err := ensureMode(dir, 0o700); err != nil {
		return fmt.Errorf("secure config directory: %w", err)
	}

	var data bytes.Buffer
	encoder := yaml.NewEncoder(&data)
	encoder.SetIndent(2)
	if err := encoder.Encode(cfg); err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return fmt.Errorf("encode config: %w", err)
	}

	temp, err := os.CreateTemp(dir, ".cnb-sync-conf-*")
	if err != nil {
		return fmt.Errorf("create temporary config: %w", err)
	}
	tempName := temp.Name()
	defer func() {
		if tempName != "" {
			_ = os.Remove(tempName)
		}
	}()

	if err := temp.Chmod(0o600); err != nil {
		_ = temp.Close()
		return fmt.Errorf("set temporary config permissions: %w", err)
	}
	if _, err := temp.Write(data.Bytes()); err != nil {
		_ = temp.Close()
		return fmt.Errorf("write temporary config: %w", err)
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return fmt.Errorf("sync temporary config: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close temporary config: %w", err)
	}
	if err := os.Rename(tempName, path); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	tempName = ""

	if dirFile, err := os.Open(dir); err == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
	return nil
}

func (c *Config) Normalize() {
	if c.Language == "" {
		c.Language = LanguageChinese
	}
	c.RestoreMode = strings.ToLower(strings.TrimSpace(c.RestoreMode))
	if c.RestoreMode == "" {
		c.RestoreMode = RestoreAsk
	}
	c.WebDAV.BaseURL = strings.TrimRight(c.WebDAV.BaseURL, "/")
	c.WebDAV.Auth = strings.ToLower(strings.TrimSpace(c.WebDAV.Auth))
	if c.WebDAV.Auth == "" {
		c.WebDAV.Auth = AuthBasic
	}
	c.WebDAV.RemoteRoot = normalizeRemotePath(c.WebDAV.RemoteRoot)
	if c.WebDAV.RemoteRoot == "" {
		c.WebDAV.RemoteRoot = "/"
	}
	c.Storage.TempDir = filepath.Clean(c.Storage.TempDir)
	for i := range c.Profiles {
		c.Profiles[i].Name = strings.TrimSpace(c.Profiles[i].Name)
		c.Profiles[i].SourceDir = filepath.Clean(c.Profiles[i].SourceDir)
		c.Profiles[i].RemoteDir = normalizeRemotePath(c.Profiles[i].RemoteDir)
	}
}

func (c Config) Validate() error {
	if c.Language != LanguageChinese && c.Language != LanguageEnglish {
		return fmt.Errorf("language must be %q or %q", LanguageChinese, LanguageEnglish)
	}
	if c.RestoreMode != RestoreReplace && c.RestoreMode != RestoreMerge && c.RestoreMode != RestoreAsk {
		return fmt.Errorf("restore_mode must be %q, %q, or %q", RestoreReplace, RestoreMerge, RestoreAsk)
	}
	if c.WebDAV.Auth != AuthBasic && c.WebDAV.Auth != AuthDigest {
		return fmt.Errorf("webdav.auth must be %q or %q", AuthBasic, AuthDigest)
	}
	if c.WebDAV.BaseURL != "" {
		parsed, err := url.Parse(c.WebDAV.BaseURL)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return errors.New("webdav.base_url must be an absolute http or https URL")
		}
		if parsed.User != nil {
			return errors.New("webdav.base_url must not contain credentials")
		}
		if parsed.RawQuery != "" || parsed.Fragment != "" {
			return errors.New("webdav.base_url must not contain a query or fragment")
		}
	}
	if !validRemotePath(c.WebDAV.RemoteRoot) {
		return errors.New("webdav.remote_root must be an absolute path without dot segments")
	}
	if c.WebDAV.CAFile != "" {
		if !filepath.IsAbs(c.WebDAV.CAFile) {
			return errors.New("webdav.ca_file must be an absolute path")
		}
		if _, err := LoadCertPool(c.WebDAV.CAFile); err != nil {
			return err
		}
	}
	if err := validateTempDir(c.Storage.TempDir); err != nil {
		return err
	}

	seen := make(map[string]struct{}, len(c.Profiles))
	for i, profile := range c.Profiles {
		if !profileNamePattern.MatchString(profile.Name) {
			return fmt.Errorf("profiles[%d].name must contain only letters, digits, dot, underscore, or hyphen", i)
		}
		if _, ok := seen[profile.Name]; ok {
			return fmt.Errorf("duplicate profile name %q", profile.Name)
		}
		seen[profile.Name] = struct{}{}
		if err := validateSourceDir(profile.SourceDir); err != nil {
			return fmt.Errorf("profiles[%d].source_dir: %w", i, err)
		}
		if !validRemotePath(profile.RemoteDir) {
			return fmt.Errorf("profiles[%d].remote_dir must be an absolute path without dot segments", i)
		}
	}
	return nil
}

func (c Config) RestoreModeConfigured() bool {
	return c.restoreModeSet
}

func (c Config) ValidateForExecution(profile Profile) error {
	if err := c.ValidateForRemote(); err != nil {
		return err
	}
	if err := validateTempDir(c.Storage.TempDir); err != nil {
		return err
	}
	if profile.EncryptionPassword(c) == "" {
		return errors.New("archive password is required; run cnb-sync --config")
	}
	return nil
}

func (c Config) ValidateForRemote() error {
	if c.WebDAV.BaseURL == "" {
		return errors.New("webdav.base_url is required; run cnb-sync --config")
	}
	if c.WebDAV.Username == "" {
		return errors.New("webdav.username is required; run cnb-sync --config")
	}
	return nil
}

func validateSourceDir(path string) error {
	if path == "" {
		return errors.New("must not be empty")
	}
	if !filepath.IsAbs(path) {
		return errors.New("must be absolute")
	}
	if filepath.Clean(path) == "/" {
		return errors.New("must not be the filesystem root")
	}
	return nil
}

func validateTempDir(path string) error {
	if path == "" || !filepath.IsAbs(path) {
		return errors.New("storage.temp_dir must be an absolute path")
	}
	if filepath.Clean(path) == "/" {
		return errors.New("storage.temp_dir must not be the filesystem root")
	}
	return nil
}

func normalizeRemotePath(path string) string {
	path = strings.TrimSpace(strings.ReplaceAll(path, `\`, "/"))
	if path == "" {
		return ""
	}
	clean := "/" + strings.TrimPrefix(strings.TrimSuffix(path, "/"), "/")
	clean = strings.ReplaceAll(clean, "//", "/")
	return clean
}

func validRemotePath(value string) bool {
	if value == "" || !strings.HasPrefix(value, "/") {
		return false
	}
	for _, component := range strings.Split(strings.TrimPrefix(value, "/"), "/") {
		if component == "." || component == ".." {
			return false
		}
	}
	return true
}

func hasTopLevelKey(data []byte, key string) bool {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil || len(document.Content) == 0 {
		return false
	}
	root := document.Content[0]
	if root.Kind != yaml.MappingNode {
		return false
	}
	for index := 0; index+1 < len(root.Content); index += 2 {
		if root.Content[index].Value == key {
			return true
		}
	}
	return false
}

func ensureMode(path string, mode os.FileMode) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm() == mode {
		return nil
	}
	return os.Chmod(path, mode)
}

func LoadCertPool(path string) (*x509.CertPool, error) {
	pemData, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read webdav.ca_file: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, errors.New("webdav.ca_file does not contain a valid PEM certificate")
	}
	return pool, nil
}

// ValidateUpload checks requirements which must be known before touching the
// source tree or WebDAV server.
func ValidateUpload(c Config, profile Profile) error {
	if err := c.ValidateForExecution(profile); err != nil {
		return err
	}
	if err := validateSourceDir(profile.SourceDir); err != nil {
		return fmt.Errorf("source_dir: %w", err)
	}
	sourceDir := filepath.Clean(profile.SourceDir)
	info, err := os.Stat(sourceDir)
	if err != nil {
		return fmt.Errorf("source directory is not accessible: %w", err)
	}
	if !info.IsDir() {
		return errors.New("source_dir is not a directory")
	}
	rootInfo, err := os.Lstat(sourceDir)
	if err != nil {
		return fmt.Errorf("source directory is not accessible: %w", err)
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("source_dir must not be a symbolic link")
	}
	if err := validateTempOutsideSource(c.Storage.TempDir, sourceDir); err != nil {
		return err
	}
	file, err := os.Open(sourceDir)
	if err != nil {
		return fmt.Errorf("source directory is not readable: %w", err)
	}
	return file.Close()
}

func validateTempOutsideSource(tempDir, sourceDir string) error {
	resolvedSource, err := filepath.EvalSymlinks(sourceDir)
	if err != nil {
		return fmt.Errorf("resolve source directory: %w", err)
	}
	resolvedTemp, err := resolvePathWithExistingPrefix(tempDir)
	if err != nil {
		return fmt.Errorf("resolve storage.temp_dir: %w", err)
	}
	relative, err := filepath.Rel(resolvedSource, resolvedTemp)
	if err != nil {
		return fmt.Errorf("compare storage.temp_dir with source_dir: %w", err)
	}
	if relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))) {
		return errors.New("storage.temp_dir must not be the same as or inside source_dir")
	}
	return nil
}

// resolvePathWithExistingPrefix resolves symlinks in the longest existing
// prefix so a not-yet-created temp directory can still be compared safely.
func resolvePathWithExistingPrefix(value string) (string, error) {
	current := filepath.Clean(value)
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}

func ValidateDownload(c Config, profile Profile) error {
	if err := c.ValidateForExecution(profile); err != nil {
		return err
	}
	parent := filepath.Dir(profile.SourceDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("create or access source_dir parent: %w", err)
	}
	info, err := os.Stat(parent)
	if err != nil {
		return fmt.Errorf("inspect source_dir parent: %w", err)
	}
	if !info.IsDir() {
		return errors.New("source_dir parent is not a directory")
	}
	probe, err := os.CreateTemp(parent, ".cnb-sync-write-test-*")
	if err != nil {
		return fmt.Errorf("source_dir parent is not writable: %w", err)
	}
	probeName := probe.Name()
	closeErr := probe.Close()
	removeErr := os.Remove(probeName)
	if closeErr != nil {
		return fmt.Errorf("close source_dir write test: %w", closeErr)
	}
	if removeErr != nil {
		return fmt.Errorf("clean source_dir write test: %w", removeErr)
	}
	return nil
}

func IsMissing(err error) bool {
	return errors.Is(err, os.ErrNotExist)
}
