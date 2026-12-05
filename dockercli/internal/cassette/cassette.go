// Package cassette replays recorded Engine API exchanges from a fake engine
// on a unix socket, so the docker command is tested without a live engine.
//
// A cassette is a JSON file of interactions: a request (method, path
// without the /v1.NN prefix, optional query) and the response the engine
// gave (status, headers, body). Requests no interaction matches are
// answered 501 with a message naming them, and every request is recorded
// for assertions.
package cassette

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// Interaction is one recorded request and its response.
type Interaction struct {
	Method string `json:"method"`
	// Path without the /v1.NN prefix, e.g. "/version".
	Path string `json:"path"`
	// Query, when set, must equal the request's raw query.
	Query string `json:"query,omitempty"`
	// Versioned, when set, requires (true) or forbids (false) the
	// /v1.NN prefix.
	Versioned *bool             `json:"versioned,omitempty"`
	Status    int               `json:"status"`
	Headers   map[string]string `json:"headers,omitempty"`
	// Body is a JSON value sent as is; Text a raw body.
	Body json.RawMessage `json:"body,omitempty"`
	Text string          `json:"text,omitempty"`
}

// Cassette is a recorded engine.
type Cassette struct {
	// Name says what was recorded, where and when.
	Name         string        `json:"name"`
	Interactions []Interaction `json:"interactions"`
}

// Load reads a cassette file.
func Load(path string) (*Cassette, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Cassette
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("cassette %s: %w", path, err)
	}
	return &c, nil
}

// Request is what the fake engine was asked.
type Request struct {
	Method  string
	Path    string // as sent, prefix included
	Query   string
	Version string // "1.47" from /v1.47/..., "" without
	Header  http.Header
}

// Server is a fake engine replaying a cassette on a unix socket.
type Server struct {
	// Socket is the unix socket path; Host the docker host URL for it.
	Socket string
	Host   string

	cassette *Cassette
	listener net.Listener
	srv      *http.Server
	dir      string

	mu       sync.Mutex
	requests []Request
}

var versioned = regexp.MustCompile(`^/v(1\.[0-9]+)(/.*)$`)

// Start serves c on a new socket in a short temporary directory (a unix
// socket path is limited to 103 bytes on Darwin).
func Start(c *Cassette) (*Server, error) {
	dir, err := os.MkdirTemp("", "mpd-cas")
	if err != nil {
		return nil, err
	}
	socket := filepath.Join(dir, "docker.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	s := &Server{Socket: socket, Host: "unix://" + socket, cassette: c, listener: l, dir: dir}
	s.srv = &http.Server{Handler: http.HandlerFunc(s.serve)}
	go func() { _ = s.srv.Serve(l) }()
	return s, nil
}

// Close stops the server and removes its socket.
func (s *Server) Close() {
	_ = s.srv.Close()
	_ = os.RemoveAll(s.dir)
}

// Requests returns every request served so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	path, version := r.URL.Path, ""
	if m := versioned.FindStringSubmatch(path); m != nil {
		version, path = m[1], m[2]
	}
	s.mu.Lock()
	s.requests = append(s.requests, Request{
		Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Version: version, Header: r.Header.Clone(),
	})
	s.mu.Unlock()
	for _, in := range s.cassette.Interactions {
		if !strings.EqualFold(in.Method, r.Method) || in.Path != path {
			continue
		}
		if in.Query != "" && in.Query != r.URL.RawQuery {
			continue
		}
		if in.Versioned != nil && *in.Versioned != (version != "") {
			continue
		}
		for k, v := range in.Headers {
			w.Header().Set(k, v)
		}
		status := in.Status
		if status == 0 {
			status = http.StatusOK
		}
		if len(in.Body) > 0 && w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(status)
		if r.Method == http.MethodHead {
			return
		}
		if len(in.Body) > 0 {
			_, _ = w.Write(in.Body)
			_, _ = w.Write([]byte("\n"))
		} else {
			_, _ = w.Write([]byte(in.Text))
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotImplemented)
	msg, _ := json.Marshal(map[string]string{
		"message": fmt.Sprintf("cassette %q has no interaction for %s %s", s.cassette.Name, r.Method, r.URL.RequestURI()),
	})
	_, _ = w.Write(msg)
}

// ErrNoCassette is returned by Find when no file of that name exists.
var ErrNoCassette = errors.New("no such cassette")

// Find returns testdata/cassettes/<name>.json under root.
func Find(root, name string) (string, error) {
	path := filepath.Join(root, "testdata", "cassettes", name+".json")
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("%w: %s", ErrNoCassette, path)
	}
	return path, nil
}
