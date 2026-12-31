package config

import (
	"bytes"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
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
	RestoreKeep     = "keep"
	RestoreAsk      = "ask"
)

var profileNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

type Config struct {
	Language string        `yaml:"language"`
	WebDAV   WebDAVConfig  `yaml:"webdav"`
	Storage  StorageConfig `yaml:"storage"`
	Archive  ArchiveConfig `yaml:"archive"`
	Upload   UploadConfig  `yaml:"upload"`
	Profiles []Profile     `yaml:"profiles"`

	languageSet bool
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

type UploadConfig struct {
	PartSizeMiB int64 `yaml:"part_size_mib"`
	Concurrency int   `yaml:"concurrency"`
	Retries     int   `yaml:"retries"`
}

type Profile struct {
	Name             string            `yaml:"name"`
	SourceDirs       []string          `yaml:"source_dirs"`
	RestoreMode      string            `yaml:"restore_mode"`
	RestoreOverrides []RestoreOverride `yaml:"restore_overrides"`
	RemoteDir        string            `yaml:"remote_dir"`
	Password         string            `yaml:"password"`
	MultipartUpload  bool              `yaml:"multipart_upload"`
}

type RestoreOverride struct {
	Path string `yaml:"path"`
	Mode string `yaml:"mode"`
}

func (p *Profile) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return errors.New("profile must be a mapping")
	}
	*p = Profile{}
	seen := make(map[string]struct{}, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		value := node.Content[i+1]
		if _, ok := seen[key]; ok {
			return fmt.Errorf("duplicate profile field %q", key)
		}
		seen[key] = struct{}{}
		switch key {
		case "name":
			if err := value.Decode(&p.Name); err != nil {
				return err
			}
		case "source_dirs":
			if err := decodeSourceDirs(value, &p.SourceDirs); err != nil {
				return err
			}
		case "restore_mode":
			if err := value.Decode(&p.RestoreMode); err != nil {
				return err
			}
		case "restore_overrides":
			if err := decodeRestoreOverrides(value, &p.RestoreOverrides); err != nil {
				return err
			}
		case "remote_dir":
			if err := value.Decode(&p.RemoteDir); err != nil {
				return err
			}
		case "password":
			if err := value.Decode(&p.Password); err != nil {
				return err
			}
		case "multipart_upload":
			if err := value.Decode(&p.MultipartUpload); err != nil {
				return err
			}
		default:
			return fmt.Errorf("field %s not found in type config.Profile", key)
		}
	}
	return nil
}

func decodeRestoreOverrides(node *yaml.Node, target *[]RestoreOverride) error {
	if node.Kind != yaml.SequenceNode {
		return errors.New("restore_overrides must be a list")
	}
	if len(node.Content) == 0 {
		*target = nil
		return nil
	}
	overrides := make([]RestoreOverride, len(node.Content))
	for index, item := range node.Content {
		if item.Kind != yaml.MappingNode {
			return fmt.Errorf("restore_overrides[%d] must be a mapping", index)
		}
		seen := make(map[string]struct{}, len(item.Content)/2)
		for field := 0; field+1 < len(item.Content); field += 2 {
			key := item.Content[field].Value
			value := item.Content[field+1]
			if _, ok := seen[key]; ok {
				return fmt.Errorf("restore_overrides[%d]: duplicate field %q", index, key)
			}
			seen[key] = struct{}{}
			switch key {
			case "path":
				if err := value.Decode(&overrides[index].Path); err != nil {
					return fmt.Errorf("restore_overrides[%d].path: %w", index, err)
				}
			case "mode":
				if err := value.Decode(&overrides[index].Mode); err != nil {
					return fmt.Errorf("restore_overrides[%d].mode: %w", index, err)
				}
			default:
				return fmt.Errorf("restore_overrides[%d]: field %s not found in type config.RestoreOverride", index, key)
			}
		}
		if overrides[index].Path == "" || overrides[index].Mode == "" {
			return fmt.Errorf("restore_overrides[%d] requires path and mode", index)
		}
	}
	*target = overrides
	return nil
}

func decodeSourceDirs(node *yaml.Node, target *[]string) error {
	switch node.Kind {
	case yaml.ScalarNode:
		var value string
		if err := node.Decode(&value); err != nil {
			return err
		}
		*target = []string{value}
		return nil
	case yaml.SequenceNode:
		values := make([]string, len(node.Content))
		for i, item := range node.Content {
			if err := item.Decode(&values[i]); err != nil {
				return fmt.Errorf("source_dirs[%d]: %w", i, err)
			}
		}
		*target = values
		return nil
	default:
		return errors.New("source_dirs must be a string or a list of strings")
	}
}

func Defaults() Config {
	return Config{
		Language: LanguageChinese,
		WebDAV: WebDAVConfig{
			Auth:       AuthBasic,
			RemoteRoot: "/backup",
		},
		Storage: StorageConfig{TempDir: "/opt/cnb-sync"},
		Upload: UploadConfig{
			PartSizeMiB: 256,
			Concurrency: 4,
			Retries:     3,
		},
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

	cfg.languageSet = hasTopLevelKey(data, "language")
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
		for j, sourceDir := range c.Profiles[i].SourceDirs {
			if sourceDir != "" {
				c.Profiles[i].SourceDirs[j] = filepath.Clean(sourceDir)
			}
		}
		c.Profiles[i].RestoreMode = strings.ToLower(strings.TrimSpace(c.Profiles[i].RestoreMode))
		if c.Profiles[i].RestoreMode == "" {
			c.Profiles[i].RestoreMode = RestoreAsk
		}
		for j := range c.Profiles[i].RestoreOverrides {
			override := &c.Profiles[i].RestoreOverrides[j]
			if override.Path != "" {
				override.Path = filepath.Clean(override.Path)
			}
			override.Mode = strings.ToLower(strings.TrimSpace(override.Mode))
		}
		c.Profiles[i].RemoteDir = normalizeRemotePath(c.Profiles[i].RemoteDir)
	}
}

func (c Config) Validate() error {
	if c.Language != LanguageChinese && c.Language != LanguageEnglish {
		return fmt.Errorf("language must be %q or %q", LanguageChinese, LanguageEnglish)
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
	if c.Upload.PartSizeMiB <= 0 || c.Upload.PartSizeMiB > math.MaxInt64/(1024*1024) {
		return errors.New("upload.part_size_mib is out of range")
	}
	if c.Upload.Concurrency < 1 || c.Upload.Concurrency > 8 {
		return errors.New("upload.concurrency must be between 1 and 8")
	}
	if c.Upload.Retries < 0 {
		return errors.New("upload.retries must not be negative")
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
		if err := validateSourceDirs(profile.SourceDirs); err != nil {
			return fmt.Errorf("profiles[%d].source_dirs: %w", i, err)
		}
		for sourceIndex, sourceDir := range profile.SourceDirs {
			if err := validateTempOutsideSource(c.Storage.TempDir, sourceDir); err != nil {
				return fmt.Errorf("profiles[%d].source_dirs[%d]: %w", i, sourceIndex, err)
			}
		}
		if profile.RestoreMode != RestoreReplace && profile.RestoreMode != RestoreMerge &&
			profile.RestoreMode != RestoreKeep && profile.RestoreMode != RestoreAsk {
			return fmt.Errorf("profiles[%d].restore_mode must be %q, %q, %q, or %q",
				i, RestoreReplace, RestoreMerge, RestoreKeep, RestoreAsk)
		}
		if err := ValidateRestoreOverrides(profile.SourceDirs, profile.RestoreOverrides); err != nil {
			return fmt.Errorf("profiles[%d].restore_overrides: %w", i, err)
		}
		if !validRemotePath(profile.RemoteDir) {
			return fmt.Errorf("profiles[%d].remote_dir must be an absolute path without dot segments", i)
		}
	}
	return nil
}

// ValidateRestoreOverrides checks that each rule names a path below a source
// directory and that normalized paths are unique.
func ValidateRestoreOverrides(sourceDirs []string, overrides []RestoreOverride) error {
	seen := make(map[string]struct{}, len(overrides))
	for index, override := range overrides {
		if override.Path == "" || !filepath.IsAbs(override.Path) || filepath.Clean(override.Path) == "/" {
			return fmt.Errorf("rule[%d].path must be an absolute path other than /", index)
		}
		cleanPath := filepath.Clean(override.Path)
		within := false
		for _, sourceDir := range sourceDirs {
			cleanSource := filepath.Clean(sourceDir)
			if cleanPath != cleanSource && promptPathWithin(cleanSource, cleanPath) {
				within = true
				break
			}
		}
		if !within {
			return fmt.Errorf("rule[%d].path %s must be inside a source directory", index, cleanPath)
		}
		if override.Mode != RestoreReplace && override.Mode != RestoreMerge && override.Mode != RestoreKeep {
			return fmt.Errorf("rule[%d].mode must be %q, %q, or %q",
				index, RestoreReplace, RestoreMerge, RestoreKeep)
		}
		if _, ok := seen[cleanPath]; ok {
			return fmt.Errorf("duplicate path %s", cleanPath)
		}
		seen[cleanPath] = struct{}{}
	}
	return nil
}

func promptPathWithin(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

func (c Config) LanguageConfigured() bool {
	return c.languageSet
}

func (c Config) ValidateForExecution(profile Profile) error {
	if err := c.ValidateForRemote(); err != nil {
		return err
	}
	if err := validateTempDir(c.Storage.TempDir); err != nil {
		return err
	}
	if profile.EncryptionPassword(c) == "" {
		return errors.New("archive password is required; run cnb-sync --config=settings")
	}
	return nil
}

func (c Config) ValidateForRemote() error {
	if c.WebDAV.BaseURL == "" {
		return errors.New("webdav.base_url is required; run cnb-sync --config=settings")
	}
	if c.WebDAV.Username == "" {
		return errors.New("webdav.username is required; run cnb-sync --config=settings")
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

func validateSourceDirs(paths []string) error {
	if len(paths) == 0 {
		return errors.New("must contain at least one directory")
	}
	seen := make(map[string]struct{}, len(paths))
	resolved := make([]string, len(paths))
	for i, sourceDir := range paths {
		if err := validateSourceDir(sourceDir); err != nil {
			return fmt.Errorf("[%d]: %w", i, err)
		}
		clean := filepath.Clean(sourceDir)
		if _, ok := seen[clean]; ok {
			return fmt.Errorf("duplicate directory %s", clean)
		}
		seen[clean] = struct{}{}
		info, err := os.Lstat(clean)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("[%d] must not be a symbolic link", i)
			}
			if !info.IsDir() {
				return fmt.Errorf("[%d] is not a directory", i)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("[%d]: inspect directory: %w", i, err)
		}
		resolved[i], err = resolvePathWithExistingPrefix(clean)
		if err != nil {
			return fmt.Errorf("[%d]: resolve directory: %w", i, err)
		}
	}
	for i := range paths {
		for j := i + 1; j < len(paths); j++ {
			if pathWithin(paths[i], paths[j]) || pathWithin(paths[j], paths[i]) {
				return fmt.Errorf("directories must not be equal or nested: %s and %s", paths[i], paths[j])
			}
			if pathWithin(resolved[i], resolved[j]) || pathWithin(resolved[j], resolved[i]) {
				return fmt.Errorf("directories resolve to overlapping paths: %s and %s", paths[i], paths[j])
			}
		}
	}
	return nil
}

func pathWithin(parent, child string) bool {
	relative, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(child))
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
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
	if err := validateSourceDirs(profile.SourceDirs); err != nil {
		return fmt.Errorf("source_dirs: %w", err)
	}
	for i, rawSourceDir := range profile.SourceDirs {
		sourceDir := filepath.Clean(rawSourceDir)
		info, err := os.Stat(sourceDir)
		if err != nil {
			return fmt.Errorf("source_dirs[%d] is not accessible: %w", i, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("source_dirs[%d] is not a directory", i)
		}
		rootInfo, err := os.Lstat(sourceDir)
		if err != nil {
			return fmt.Errorf("source_dirs[%d] is not accessible: %w", i, err)
		}
		if rootInfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("source_dirs[%d] must not be a symbolic link", i)
		}
		if err := validateTempOutsideSource(c.Storage.TempDir, sourceDir); err != nil {
			return err
		}
		file, err := os.Open(sourceDir)
		if err != nil {
			return fmt.Errorf("source_dirs[%d] is not readable: %w", i, err)
		}
		if err := file.Close(); err != nil {
			return fmt.Errorf("source_dirs[%d] close: %w", i, err)
		}
	}
	return nil
}

func validateTempOutsideSource(tempDir, sourceDir string) error {
	resolvedSource, err := resolvePathWithExistingPrefix(sourceDir)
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
		return fmt.Errorf("storage.temp_dir must not be the same as or inside source directory %s", sourceDir)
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
	if err := validateSourceDirs(profile.SourceDirs); err != nil {
		return fmt.Errorf("source_dirs: %w", err)
	}
	for i, targetDir := range profile.SourceDirs {
		if err := validateTempOutsideSource(c.Storage.TempDir, targetDir); err != nil {
			return fmt.Errorf("source_dirs[%d]: %w", i, err)
		}
		parent := filepath.Dir(filepath.Clean(targetDir))
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return fmt.Errorf("create or access source_dirs[%d] parent: %w", i, err)
		}
		info, err := os.Stat(parent)
		if err != nil {
			return fmt.Errorf("inspect source_dirs[%d] parent: %w", i, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("source_dirs[%d] parent is not a directory", i)
		}
		probe, err := os.CreateTemp(parent, ".cnb-sync-write-test-*")
		if err != nil {
			return fmt.Errorf("source_dirs[%d] parent is not writable: %w", i, err)
		}
		probeName := probe.Name()
		closeErr := probe.Close()
		removeErr := os.Remove(probeName)
		if closeErr != nil {
			return fmt.Errorf("close source_dirs[%d] write test: %w", i, closeErr)
		}
		if removeErr != nil {
			return fmt.Errorf("clean source_dirs[%d] write test: %w", i, removeErr)
		}
	}
	return nil
}

func IsMissing(err error) bool {
	return errors.Is(err, os.ErrNotExist)
}
