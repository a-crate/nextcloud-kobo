package pkg

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/studio-b12/gowebdav"
)

// maxErrorBody is how much of the body of an error response is kept for the logs: Nextcloud explains
// itself in a few lines of XML or JSON, and the rest is not worth logging.
const maxErrorBody = 1024

// errorBodyTransport wraps the transport of a gowebdav client and remembers the body of the last error
// response it saw. gowebdav only reports the status code of a failed request and discards the body,
// which is where the server says why it rejected the request (for instance "400" alone does not tell a
// wrong password from a file name that the server refuses).
type errorBodyTransport struct {
	base http.RoundTripper

	mu   sync.Mutex
	body string
}

// newWebDAVClient creates the gowebdav client of a remote, set up so that the reason of a rejected
// request can be added to the error with describe.
func newWebDAVClient(r *Remote) (*gowebdav.Client, *errorBodyTransport) {
	transport := &errorBodyTransport{base: http.DefaultTransport}
	client := gowebdav.NewClient(r.remoteURL.String(), r.Username, r.Password)
	client.SetTransport(transport)
	return client, transport
}

// RoundTrip passes every response through and replaces the body of an error response by a copy of
// its first maxErrorBody bytes, so that the caller can still read it after it has been recorded.
func (t *errorBodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp.Body == nil || resp.StatusCode < http.StatusBadRequest {
		return resp, err
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	//nolint:errcheck
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(data))
	t.mu.Lock()
	t.body = strings.TrimSpace(string(data))
	t.mu.Unlock()
	return resp, nil
}

// describe returns err with the body of the last error response appended, when err is a WebDAV error
// and the server sent an explanation. Errors that have nothing to do with the server (local file
// access, a canceled sync) are returned unchanged.
func (t *errorBodyTransport) describe(err error) error {
	if err == nil {
		return nil
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		return err
	}
	var statusErr gowebdav.StatusError
	if !errors.As(pathErr.Err, &statusErr) {
		return err
	}
	t.mu.Lock()
	body := t.body
	t.mu.Unlock()
	if body == "" {
		return err
	}
	return fmt.Errorf("%w (server replied: %s)", err, body)
}
