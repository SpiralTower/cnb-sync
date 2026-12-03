package testutil

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
)

type DAVServer struct {
	server *httptest.Server
	mu     sync.Mutex
	files  map[string][]byte
	dirs   map[string]struct{}
}

type davChild struct {
	name  string
	isDir bool
	size  int64
}

func NewDAVServer() *DAVServer {
	dav := &DAVServer{
		files: make(map[string][]byte),
		dirs: map[string]struct{}{
			"/dav/":        {},
			"/dav/backup/": {},
		},
	}
	dav.server = httptest.NewServer(http.HandlerFunc(dav.serveHTTP))
	return dav
}

func (d *DAVServer) Close() { d.server.Close() }

func (d *DAVServer) URL() string { return d.server.URL + "/dav" }

func (d *DAVServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	user, password, ok := r.BasicAuth()
	if !ok || user != "user" || password != "pass" {
		w.Header().Set("WWW-Authenticate", `Basic realm="dav"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case "MKCOL":
		d.mu.Lock()
		d.dirs[r.URL.Path] = struct{}{}
		d.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	case http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		d.mu.Lock()
		d.files[r.URL.Path] = data
		d.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	case http.MethodGet:
		d.mu.Lock()
		data, found := d.files[r.URL.Path]
		d.mu.Unlock()
		if !found {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
		_, _ = w.Write(data)
	case "PROPFIND":
		d.propfind(w, r)
	case "MOVE":
		d.move(w, r)
	case http.MethodDelete:
		d.mu.Lock()
		delete(d.files, r.URL.Path)
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unsupported", http.StatusMethodNotAllowed)
	}
}

func (d *DAVServer) propfind(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, directory := d.dirs[r.URL.Path]
	data, file := d.files[r.URL.Path]
	if !directory && !file {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:">`)
	writeResponse(w, r.URL.Path, directory, int64(len(data)))
	if directory {
		for _, child := range d.children(r.URL.Path) {
			writeResponse(w, child.name, child.isDir, child.size)
		}
	}
	_, _ = io.WriteString(w, `</d:multistatus>`)
}

func (d *DAVServer) children(parent string) []davChild {
	if !strings.HasSuffix(parent, "/") {
		parent += "/"
	}
	names := make(map[string]struct{})
	for name := range d.files {
		if rest, ok := strings.CutPrefix(name, parent); ok && rest != "" && !strings.Contains(rest, "/") {
			names[name] = struct{}{}
		}
	}
	for name := range d.dirs {
		if rest, ok := strings.CutPrefix(name, parent); ok && rest != "" {
			rest = strings.TrimSuffix(rest, "/")
			if !strings.Contains(rest, "/") {
				names[parent+rest+"/"] = struct{}{}
			}
		}
	}
	children := make([]davChild, 0, len(names))
	for name := range names {
		_, isDir := d.dirs[name]
		children = append(children, davChild{name: name, isDir: isDir, size: int64(len(d.files[name]))})
	}
	sort.Slice(children, func(i, j int) bool { return children[i].name < children[j].name })
	return children
}

func writeResponse(w io.Writer, name string, isDir bool, size int64) {
	escaped := (&url.URL{Path: name}).EscapedPath()
	_, _ = fmt.Fprintf(w, `<d:response><d:href>%s</d:href><d:propstat><d:prop>`, escaped)
	if isDir {
		_, _ = io.WriteString(w, `<d:resourcetype><d:collection/></d:resourcetype>`)
	} else {
		_, _ = fmt.Fprintf(w, `<d:resourcetype/><d:getcontentlength>%d</d:getcontentlength>`, size)
	}
	_, _ = io.WriteString(w, `<d:getlastmodified>Thu, 03 Dec 2026 10:00:00 GMT</d:getlastmodified></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
}

func (d *DAVServer) move(w http.ResponseWriter, r *http.Request) {
	destination, err := url.Parse(r.Header.Get("Destination"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	data, found := d.files[r.URL.Path]
	if !found {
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

func (d *DAVServer) Files() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	files := make([]string, 0, len(d.files))
	for name := range d.files {
		files = append(files, path.Base(name))
	}
	sort.Strings(files)
	return files
}
