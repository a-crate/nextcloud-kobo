package pkg

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/studio-b12/gowebdav"
)

// fakeDAV is a minimal in-memory WebDAV server for the two-way sync tests. It implements the subset
// of WebDAV that gowebdav uses: PROPFIND (depth 0 and 1), GET, PUT, MKCOL, MOVE and DELETE.
type fakeDAV struct {
	mu     sync.Mutex
	prefix string // URL path of the WebDAV root, e.g. "/public.php/webdav"
	files  map[string][]byte
	// modTime is the modification time reported for a file. It defaults to the time of the last PUT.
	modTime map[string]time.Time
	// putStatus, when not zero, is returned instead of 201 for every PUT (e.g. 403 for a read-only share).
	putStatus int
	// putBody is sent with putStatus instead of an empty body, like a server that explains itself.
	putBody string
	// listStatus, when not zero, is returned for every PROPFIND (e.g. 404 for a revoked share).
	listStatus int

	gets, puts, moves, deletes, mkcols int
}

func newFakeDAV() *fakeDAV {
	return &fakeDAV{
		prefix:  "/public.php/webdav",
		files:   make(map[string][]byte),
		modTime: make(map[string]time.Time),
	}
}

// client returns a gowebdav client rooted at the fake server, like the syncer creates for a remote.
// fakeClient returns a gowebdav client rooted at the fake server, like the syncer creates for a remote.
func fakeClient(server *httptest.Server) *gowebdav.Client {
	return gowebdav.NewClient(server.URL+"/public.php/webdav", "", "")
}

// fakeClientWithTransport returns fakeClient, wrapped in the transport that records error response
// bodies like the client of the daemon does.
func fakeClientWithTransport(server *httptest.Server) (*gowebdav.Client, *errorBodyTransport) {
	transport := &errorBodyTransport{base: http.DefaultTransport}
	client := fakeClient(server)
	client.SetTransport(transport)
	return client, transport
}

func (d *fakeDAV) set(p, content string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.files[p] = []byte(content)
	d.modTime[p] = time.Now()
}

func (d *fakeDAV) setModTime(p string, t time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.modTime[p] = t
}

func (d *fakeDAV) remove(p string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.files, p)
	delete(d.modTime, p)
}

func (d *fakeDAV) content(p string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	data, ok := d.files[p]
	return string(data), ok
}

func (d *fakeDAV) paths() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	paths := make([]string, 0, len(d.files))
	for p := range d.files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// davPath maps the URL path of a request to a path relative to the WebDAV root.
func (d *fakeDAV) davPath(urlPath string) (string, bool) {
	if !strings.HasPrefix(urlPath, d.prefix) {
		return "", false
	}
	return path.Clean("/" + strings.TrimPrefix(urlPath, d.prefix)), true
}

func (d *fakeDAV) exists(p string) bool {
	if p == "/" {
		return true
	}
	if _, ok := d.files[p]; ok {
		return true
	}
	files, dirs := d.children(p)
	return len(files) > 0 || len(dirs) > 0
}

// children returns the files and the directories directly inside p.
func (d *fakeDAV) children(p string) (files, dirs []string) {
	prefix := "/"
	if p != "/" {
		prefix = p + "/"
	}
	seen := make(map[string]bool)
	for f := range d.files {
		if !strings.HasPrefix(f, prefix) {
			continue
		}
		rest := strings.TrimPrefix(f, prefix)
		if rest == "" {
			continue
		}
		if i := strings.Index(rest, "/"); i >= 0 {
			dir := prefix + rest[:i]
			if !seen[dir] {
				seen[dir] = true
				dirs = append(dirs, dir)
			}
			continue
		}
		files = append(files, f)
	}
	sort.Strings(files)
	sort.Strings(dirs)
	return files, dirs
}
func (d *fakeDAV) etag(data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf(`"%s"`, hex.EncodeToString(sum[:8]))
}

func escapeDAVPath(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// davCollection marks a resource as a directory in a PROPFIND response.
type davCollection struct {
	Collection *struct{} `xml:"DAV: collection"`
}

type davProp struct {
	XMLName      xml.Name       `xml:"DAV: prop"`
	DisplayName  string         `xml:"DAV: displayname"`
	ResourceType *davCollection `xml:"DAV: resourcetype"`
	Size         string         `xml:"DAV: getcontentlength,omitempty"`
	ETag         string         `xml:"DAV: getetag,omitempty"`
	Modified     string         `xml:"DAV: getlastmodified,omitempty"`
}

type davPropstat struct {
	XMLName xml.Name `xml:"DAV: propstat"`
	Prop    davProp  `xml:"DAV: prop"`
	Status  string   `xml:"DAV: status"`
}

type davResponse struct {
	XMLName   xml.Name      `xml:"DAV: response"`
	Href      string        `xml:"DAV: href"`
	Propstats []davPropstat `xml:"DAV: propstat"`
}

type davMultiStatus struct {
	XMLName   xml.Name      `xml:"DAV: multistatus"`
	Responses []davResponse `xml:"DAV: response"`
}

func (d *fakeDAV) response(p string) davResponse {
	prop := davProp{DisplayName: path.Base(p)}
	modified := d.modTime[p]
	if modified.IsZero() {
		modified = time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	}
	if _, ok := d.files[p]; ok {
		data := d.files[p]
		prop.Size = fmt.Sprintf("%d", len(data))
		prop.ETag = d.etag(data)
		prop.Modified = modified.UTC().Format(time.RFC1123)
	} else {
		prop.ResourceType = &davCollection{Collection: &struct{}{}}
	}
	return davResponse{
		Href:      escapeDAVPath(d.prefix + p),
		Propstats: []davPropstat{{Prop: prop, Status: "HTTP/1.1 200 OK"}},
	}
}

func (d *fakeDAV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p, ok := d.davPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case "PROPFIND":
		if d.listStatus != 0 {
			w.WriteHeader(d.listStatus)
			return
		}
		if !d.exists(p) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		status := davMultiStatus{}
		status.Responses = append(status.Responses, d.response(p))
		if r.Header.Get("Depth") != "0" {
			files, dirs := d.children(p)
			for _, f := range files {
				status.Responses = append(status.Responses, d.response(f))
			}
			for _, dir := range dirs {
				status.Responses = append(status.Responses, d.response(dir))
			}
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_ = xml.NewEncoder(w).Encode(status)
	case "GET":
		data, found := d.files[p]
		if !found {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		d.gets++
		if _, err := w.Write(data); err != nil {
			return
		}
	case "PUT":
		body, _ := io.ReadAll(r.Body)
		// Like Nextcloud 30 and later, which reserves ".part" and ".filepart" for its own chunked
		// uploads and refuses to store files with those extensions.
		if strings.HasSuffix(p, ".part") || strings.HasSuffix(p, ".filepart") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`<?xml version="1.0"?><d:error xmlns:d="DAV:" xmlns:s="http://sabredav.org/ns"><s:message>Filename is a reserved word</s:message></d:error>`))
			return
		}
		if d.putStatus != 0 {
			w.WriteHeader(d.putStatus)
			_, _ = w.Write([]byte(d.putBody))
			return
		}
		d.puts++
		d.files[p] = body
		d.modTime[p] = time.Now()
		w.WriteHeader(http.StatusCreated)
	case "MKCOL":
		d.mkcols++
		w.WriteHeader(http.StatusCreated)
	case "MOVE":
		dest, err := url.Parse(r.Header.Get("Destination"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		target, ok := d.davPath(dest.Path)
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, found := d.files[p]
		if !found {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		d.moves++
		d.files[target] = data
		d.modTime[target] = d.modTime[p]
		delete(d.files, p)
		delete(d.modTime, p)
		w.WriteHeader(http.StatusCreated)
	case "DELETE":
		d.deletes++
		delete(d.files, p)
		delete(d.modTime, p)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
