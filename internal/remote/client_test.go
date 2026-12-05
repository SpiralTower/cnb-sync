package remote

import (
	"bytes"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SpiralTower/cnb-sync/internal/config"
	"github.com/SpiralTower/cnb-sync/internal/progress"
)

func TestBasicUploadListDownloadAndPartCleanup(t *testing.T) {
	t.Parallel()
	server := newTestDAV(t, config.AuthBasic)
	defer server.Close()

	cfg := server.config()
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	profile := config.Profile{Name: "app", RemoteDir: "/app", SourceDirs: []string{"/srv/app"}}
	local := t.TempDir() + "/app_20261203T010203Z.tar.gz.age"
	data := bytes.Repeat([]byte("archive-data"), 1024)
	if err := os.WriteFile(local, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var uploadOutput bytes.Buffer
	reporter := progress.New(&uploadOutput, int64(len(data)), "Upload", false)
	if err := client.Upload(profile, "app_20261203T010203Z.tar.gz.age", local, false, reporter); err != nil {
		t.Fatalf("Upload() error = %v", err)
	}
	reporter.Finish()
	if !strings.Contains(uploadOutput.String(), "100.0%") {
		t.Fatalf("upload progress = %q", uploadOutput.String())
	}
	if server.has("/dav/backup/app/app_20261203T010203Z.tar.gz.age.part") {
		t.Fatal("remote .part file was not cleaned up")
	}
	if stored := server.data("/dav/backup/app/app_20261203T010203Z.tar.gz.age"); !bytes.Equal(stored, data) {
		t.Fatalf("stored upload has %d bytes, want %d", len(stored), len(data))
	}

	secondName := "app_20261204T010203Z.tar.gz.age"
	secondPath := t.TempDir() + "/" + secondName
	if err := os.WriteFile(secondPath, []byte("newer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := client.Upload(profile, secondName, secondPath, false, nil); err != nil {
		t.Fatalf("second Upload() error = %v", err)
	}
	server.put("/dav/backup/app/ignored.txt", []byte("ignored"))

	archives, err := client.List(profile)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(archives) != 2 {
		t.Fatalf("List() returned %d archives, want 2", len(archives))
	}
	if archives[0].Name != secondName {
		t.Fatalf("newest archive = %q", archives[0].Name)
	}
	exists, err := client.Exists(profile, archives[1].Name)
	if err != nil || !exists {
		t.Fatalf("Exists() = %v, %v", exists, err)
	}

	downloadPath := t.TempDir() + "/download.age"
	var downloadOutput bytes.Buffer
	downloadProgress := progress.New(&downloadOutput, int64(len(data)), "Download", false)
	if err := client.Download(profile, archives[1], downloadPath, downloadProgress); err != nil {
		t.Fatalf("Download() error = %v", err)
	}
	downloadProgress.Finish()
	got, err := os.ReadFile(downloadPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("downloaded data differs from uploaded data: got %d bytes %q, want %d bytes %q",
			len(got), got[:min(len(got), 32)], len(data), data[:32])
	}
}

func TestUploadFailureCleansPartFile(t *testing.T) {
	t.Parallel()
	server := newTestDAV(t, config.AuthBasic)
	defer server.Close()
	server.failPUT(true)
	client, err := NewClient(server.config())
	if err != nil {
		t.Fatal(err)
	}
	local := t.TempDir() + "/app_20261203T010203Z.tar.gz.age"
	if err := os.WriteFile(local, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	profile := config.Profile{Name: "app", RemoteDir: "/app"}
	err = client.Upload(profile, "app_20261203T010203Z.tar.gz.age", local, false, nil)
	if err == nil {
		t.Fatal("Upload() succeeded despite server failure")
	}
	if server.has("/dav/backup/app/app_20261203T010203Z.tar.gz.age.part") {
		t.Fatal("failed upload left a remote .part file")
	}
}

func TestDigestAuthenticationUsesServerChallenge(t *testing.T) {
	t.Parallel()
	server := newTestDAV(t, config.AuthDigest)
	defer server.Close()
	client, err := NewClient(server.config())
	if err != nil {
		t.Fatal(err)
	}
	profile := config.Profile{Name: "digest", RemoteDir: "/digest"}
	if err := client.EnsureCategory(profile); err != nil {
		t.Fatalf("EnsureCategory() with Digest error = %v", err)
	}
	local := t.TempDir() + "/digest_20261203T010203Z.tar.gz.age"
	data := []byte("digest archive data")
	if err := os.WriteFile(local, data, 0o600); err != nil {
		t.Fatal(err)
	}
	reporter := progress.New(io.Discard, int64(len(data)), "Upload", false)
	name := "digest_20261203T010203Z.tar.gz.age"
	if err := client.Upload(profile, name, local, false, reporter); err != nil {
		t.Fatalf("Upload() with Digest error = %v", err)
	}
	if stored := server.data("/dav/backup/digest/" + name); !bytes.Equal(stored, data) {
		t.Fatalf("digest upload stored %q, want %q", stored, data)
	}
}

func TestListMissingCategoryIsEmpty(t *testing.T) {
	t.Parallel()
	server := newTestDAV(t, config.AuthBasic)
	defer server.Close()
	client, err := NewClient(server.config())
	if err != nil {
		t.Fatal(err)
	}
	archives, err := client.List(config.Profile{Name: "missing", RemoteDir: "/missing"})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(archives) != 0 {
		t.Fatalf("List() returned %d archives", len(archives))
	}
}

func TestHTTPSVerificationSupportsCustomCAAndExplicitInsecureMode(t *testing.T) {
	t.Parallel()
	dav := &testDAV{
		t:        t,
		authType: config.AuthBasic,
		files:    make(map[string][]byte),
		dirs:     map[string]struct{}{"/dav/": {}, "/dav/backup/": {}},
	}
	dav.server = httptest.NewTLSServer(http.HandlerFunc(dav.serveHTTP))
	defer dav.Close()

	plainConfig := dav.config()
	if client, err := NewClient(plainConfig); err != nil {
		t.Fatal(err)
	} else if err := client.EnsureCategory(config.Profile{Name: "tls", RemoteDir: "/tls"}); err == nil {
		t.Fatal("NewClient() trusted an unknown self-signed certificate")
	}

	certificatePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: dav.server.Certificate().Raw})
	caFile := t.TempDir() + "/ca.pem"
	if err := os.WriteFile(caFile, certificatePEM, 0o600); err != nil {
		t.Fatal(err)
	}
	caConfig := dav.config()
	caConfig.CAFile = caFile
	client, err := NewClient(caConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.EnsureCategory(config.Profile{Name: "tls-ca", RemoteDir: "/tls-ca"}); err != nil {
		t.Fatalf("custom CA request error = %v", err)
	}

	insecureConfig := dav.config()
	insecureConfig.InsecureSkipVerify = true
	client, err = NewClient(insecureConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.EnsureCategory(config.Profile{Name: "tls-insecure", RemoteDir: "/tls-insecure"}); err != nil {
		t.Fatalf("insecure request error = %v", err)
	}
}

type testDAV struct {
	t                   *testing.T
	authType            string
	server              *httptest.Server
	mu                  sync.Mutex
	files               map[string][]byte
	dirs                map[string]struct{}
	failPut             bool
	lockExistingMKCOL   bool
	putFailures         map[string]int
	putCounts           map[string]int
	getFailures         map[string]int
	activePartPUT       int
	maxActivePartPUT    int
	activePartGET       int
	maxActivePartGET    int
	partDelay           time.Duration
	watchedManifest     string
	watchedManifestSeen bool
}

func newTestDAV(t *testing.T, authType string) *testDAV {
	t.Helper()
	dav := &testDAV{
		t:           t,
		authType:    authType,
		files:       make(map[string][]byte),
		dirs:        map[string]struct{}{"/dav/": {}, "/dav/backup/": {}},
		putFailures: make(map[string]int),
		putCounts:   make(map[string]int),
		getFailures: make(map[string]int),
	}
	dav.server = httptest.NewServer(http.HandlerFunc(dav.serveHTTP))
	return dav
}

func (d *testDAV) Close() { d.server.Close() }

func (d *testDAV) URL() string { return d.server.URL + "/dav" }

func (d *testDAV) config() config.WebDAVConfig {
	return config.WebDAVConfig{
		BaseURL:    d.URL(),
		Username:   "user",
		Password:   "pass",
		Auth:       d.authType,
		RemoteRoot: "/backup",
	}
}

func (d *testDAV) failPUT(value bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failPut = value
}

func (d *testDAV) has(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.files[name]
	return ok
}

func (d *testDAV) data(name string) []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]byte(nil), d.files[name]...)
}

func (d *testDAV) put(name string, data []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.files[name] = append([]byte(nil), data...)
}

func (d *testDAV) failPart(name string, failures int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.putFailures[name] = failures
}

func (d *testDAV) rejectExistingMKCOL() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lockExistingMKCOL = true
}

func (d *testDAV) dropPartGET(name string, failures int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.getFailures[name] = failures
}

func (d *testDAV) putCount(name string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.putCounts[name]
}

func (d *testDAV) maxPartPUT() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.maxActivePartPUT
}

func (d *testDAV) maxPartGET() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.maxActivePartGET
}

func (d *testDAV) setPartDelay(delay time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.partDelay = delay
}

func (d *testDAV) hasPrefix(prefix string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for name := range d.files {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func (d *testDAV) filesWithPrefix(prefix string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var names []string
	for name := range d.files {
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func (d *testDAV) watchManifest(name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.watchedManifest = name
	d.watchedManifestSeen = false
}

func (d *testDAV) manifestWasVisibleDuringPartPut() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.watchedManifestSeen
}

func (d *testDAV) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !d.authorized(w, r) {
		return
	}
	switch r.Method {
	case "MKCOL":
		d.handleMKCOL(w, r)
	case http.MethodPut:
		d.handlePUT(w, r)
	case http.MethodGet:
		d.handleGET(w, r)
	case "PROPFIND":
		d.handlePROPFIND(w, r)
	case "MOVE":
		d.handleMOVE(w, r)
	case http.MethodDelete:
		d.handleDELETE(w, r)
	default:
		http.Error(w, "unsupported", http.StatusMethodNotAllowed)
	}
}

func (d *testDAV) authorized(w http.ResponseWriter, r *http.Request) bool {
	authHeader := r.Header.Get("Authorization")
	if d.authType == config.AuthBasic {
		user, password, ok := r.BasicAuth()
		if !ok || user != "user" || password != "pass" {
			w.Header().Set("WWW-Authenticate", `Basic realm="dav"`)
			w.WriteHeader(http.StatusUnauthorized)
			return false
		}
		return true
	}
	if !strings.HasPrefix(authHeader, "Digest ") {
		w.Header().Set("WWW-Authenticate", `Digest realm="dav", nonce="abc", qop="auth", algorithm=MD5`)
		w.WriteHeader(http.StatusUnauthorized)
		return false
	}
	return true
}

func (d *testDAV) handleMKCOL(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	name := r.URL.Path
	if _, ok := d.dirs[name]; ok {
		if d.lockExistingMKCOL {
			w.WriteHeader(http.StatusLocked)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	d.dirs[name] = struct{}{}
	w.WriteHeader(http.StatusCreated)
}

func (d *testDAV) handlePUT(w http.ResponseWriter, r *http.Request) {
	base := path.Base(r.URL.Path)
	d.mu.Lock()
	if d.failPut {
		d.mu.Unlock()
		http.Error(w, "injected failure", http.StatusInternalServerError)
		return
	}
	d.putCounts[base]++
	if d.putFailures[base] > 0 {
		d.putFailures[base]--
		d.mu.Unlock()
		http.Error(w, "injected part failure", http.StatusInternalServerError)
		return
	}
	part := strings.Contains(r.URL.Path, ".parts/") && strings.HasPrefix(base, "part-")
	if part {
		d.activePartPUT++
		d.maxActivePartPUT = max(d.maxActivePartPUT, d.activePartPUT)
		if d.watchedManifest != "" {
			_, d.watchedManifestSeen = d.files[d.watchedManifest]
		}
	}
	delay := d.partDelay
	d.mu.Unlock()
	if part && delay > 0 {
		time.Sleep(delay)
	}
	data, err := io.ReadAll(r.Body)
	d.mu.Lock()
	if part {
		d.activePartPUT--
	}
	defer d.mu.Unlock()
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	d.files[r.URL.Path] = data
	w.WriteHeader(http.StatusCreated)
}

func (d *testDAV) handleGET(w http.ResponseWriter, r *http.Request) {
	base := path.Base(r.URL.Path)
	d.mu.Lock()
	part := strings.Contains(r.URL.Path, ".parts/") && strings.HasPrefix(base, "part-")
	if part {
		d.activePartGET++
		d.maxActivePartGET = max(d.maxActivePartGET, d.activePartGET)
	}
	drop := d.getFailures[base] > 0
	if drop {
		d.getFailures[base]--
	}
	data, ok := d.files[r.URL.Path]
	delay := d.partDelay
	d.mu.Unlock()
	if drop {
		d.mu.Lock()
		d.activePartGET--
		d.mu.Unlock()
		if hijacker, ok := w.(http.Hijacker); ok {
			connection, _, err := hijacker.Hijack()
			if err == nil {
				_ = connection.Close()
				return
			}
		}
		http.Error(w, "injected timeout", http.StatusGatewayTimeout)
		return
	}
	if !ok {
		if part {
			d.mu.Lock()
			d.activePartGET--
			d.mu.Unlock()
		}
		http.NotFound(w, r)
		return
	}
	if part && delay > 0 {
		time.Sleep(delay)
	}
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	_, _ = w.Write(data)
	if part {
		d.mu.Lock()
		d.activePartGET--
		d.mu.Unlock()
	}
}

func (d *testDAV) handlePROPFIND(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	name := r.URL.Path
	_, isDir := d.dirs[name]
	data, isFile := d.files[name]
	if !isDir && !isFile {
		http.NotFound(w, r)
		return
	}
	children := d.children(name)
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:">`)
	writeDAVResponse(w, name, isDir, int64(len(data)))
	for _, child := range children {
		isDir := child.isDir
		writeDAVResponse(w, child.name, isDir, child.size)
	}
	_, _ = io.WriteString(w, `</d:multistatus>`)
}

type davChild struct {
	name  string
	isDir bool
	size  int64
}

func (d *testDAV) children(parent string) []davChild {
	if !strings.HasSuffix(parent, "/") {
		parent += "/"
	}
	seen := make(map[string]struct{})
	children := make([]davChild, 0)
	for dir := range d.dirs {
		if strings.HasPrefix(dir, parent) && dir != parent {
			rest := strings.TrimPrefix(dir, parent)
			rest = strings.TrimSuffix(rest, "/")
			if rest != "" && !strings.Contains(rest, "/") {
				seen[parent+rest+"/"] = struct{}{}
			}
		}
	}
	for file := range d.files {
		if strings.HasPrefix(file, parent) {
			rest := strings.TrimPrefix(file, parent)
			if rest != "" && !strings.Contains(rest, "/") {
				seen[parent+rest] = struct{}{}
			}
		}
	}
	for name := range seen {
		_, isDir := d.dirs[name]
		if isDir {
			children = append(children, davChild{name: name, isDir: true})
			continue
		}
		children = append(children, davChild{name: name, size: int64(len(d.files[name]))})
	}
	sort.Slice(children, func(i, j int) bool { return children[i].name < children[j].name })
	return children
}

func writeDAVResponse(w io.Writer, name string, isDir bool, size int64) {
	escaped := (&url.URL{Path: name}).EscapedPath()
	_, _ = fmt.Fprintf(w, `<d:response><d:href>%s</d:href><d:propstat><d:prop>`, escaped)
	if isDir {
		_, _ = io.WriteString(w, `<d:resourcetype><d:collection/></d:resourcetype>`)
	} else {
		_, _ = fmt.Fprintf(w, `<d:resourcetype/><d:getcontentlength>%d</d:getcontentlength>`, size)
	}
	_, _ = io.WriteString(w, `<d:getlastmodified>Thu, 03 Dec 2026 10:00:00 GMT</d:getlastmodified></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
}

func (d *testDAV) handleMOVE(w http.ResponseWriter, r *http.Request) {
	destination, err := url.Parse(r.Header.Get("Destination"))
	if err != nil {
		http.Error(w, "bad destination", http.StatusBadRequest)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	data, ok := d.files[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if _, exists := d.files[destination.Path]; exists && r.Header.Get("Overwrite") != "T" {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	d.files[destination.Path] = data
	delete(d.files, r.URL.Path)
	w.WriteHeader(http.StatusCreated)
}

func (d *testDAV) handleDELETE(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.files[r.URL.Path]; ok {
		delete(d.files, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	directory := strings.TrimSuffix(r.URL.Path, "/") + "/"
	if _, ok := d.dirs[directory]; ok {
		prefix := directory
		for name := range d.files {
			if strings.HasPrefix(name, prefix) {
				delete(d.files, name)
			}
		}
		for name := range d.dirs {
			if name == r.URL.Path || strings.HasPrefix(name, prefix) {
				delete(d.dirs, name)
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.NotFound(w, r)
}
