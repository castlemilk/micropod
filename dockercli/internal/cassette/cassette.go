// Package cassette records and replays Engine API exchanges, so the docker
// command is tested without a live engine.
//
// A cassette is a JSON file of interactions: a request (method, path
// without the /v1.NN prefix, query, and a JSON body when it had one) and the
// engine's response (status, headers, body). Recorded through Recorder, a
// proxy in front of a real engine socket, it holds exactly what the engine
// answered the upstream docker CLI. Server replays it: each request takes
// the first interaction not yet used with the same method, path and query
// (once all are used, the last one again), a JSON request body is compared
// with the recorded one, and a hijacked stream (attach, exec) is replayed
// byte for byte. A request no interaction matches is answered 501 and
// remembered, as is a body that differs, so a test can fail on either.
package cassette

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	Path  string `json:"path"`
	Query string `json:"query,omitempty"`
	// Versioned, when set, requires (true) or forbids (false) the
	// /v1.NN prefix.
	Versioned *bool `json:"versioned,omitempty"`
	// RequestBody is the request's JSON body, compared on replay.
	RequestBody json.RawMessage   `json:"requestBody,omitempty"`
	Status      int               `json:"status"`
	Headers     map[string]string `json:"headers,omitempty"`
	// The response body: JSON as is, Text, or Base64 for anything else.
	Body   json.RawMessage `json:"body,omitempty"`
	Text   string          `json:"text,omitempty"`
	Base64 string          `json:"base64,omitempty"`
	// Hijack is a connection upgraded to a raw stream (attach, exec
	// start): Raw is everything the engine sent, response head included.
	Hijack bool   `json:"hijack,omitempty"`
	Raw    string `json:"raw,omitempty"`
}

// Cassette is a recorded engine.
type Cassette struct {
	// Name says what was recorded, where and when.
	Name string `json:"name"`
	// Edited says what was changed by hand after recording ("" for a pure
	// recording).
	Edited       string        `json:"edited,omitempty"`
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

// Save writes a cassette file.
func (c *Cassette) Save(path string) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// Request is what the fake engine was asked.
type Request struct {
	Method  string
	Path    string // as sent, prefix included
	Query   string
	Version string // "1.47" from /v1.47/..., "" without
	Header  http.Header
	Body    []byte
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

	mu         sync.Mutex
	requests   []Request
	used       []bool
	unexpected []string
	mismatched []string
}

var versioned = regexp.MustCompile(`^/v(1\.[0-9]+)(/.*)$`)

// Start serves c on a new socket in a short temporary directory (a unix
// socket path is limited to 103 bytes on Darwin).
func Start(c *Cassette) (*Server, error) {
	dir, socket, l, err := listen()
	if err != nil {
		return nil, err
	}
	s := &Server{Socket: socket, Host: "unix://" + socket, cassette: c, listener: l, dir: dir,
		used: make([]bool, len(c.Interactions))}
	s.srv = &http.Server{Handler: http.HandlerFunc(s.serve)}
	go func() { _ = s.srv.Serve(l) }()
	return s, nil
}

func listen() (dir, socket string, l net.Listener, err error) {
	dir, err = os.MkdirTemp("", "mpd-cas")
	if err != nil {
		return "", "", nil, err
	}
	socket = filepath.Join(dir, "docker.sock")
	l, err = net.Listen("unix", socket)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", nil, err
	}
	return dir, socket, l, nil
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

// Problems are the requests no interaction matched and the bodies that
// differed from the recorded ones.
func (s *Server) Problems() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append(append([]string(nil), s.unexpected...), s.mismatched...)
}

func split(path string) (string, string) {
	if m := versioned.FindStringSubmatch(path); m != nil {
		return m[1], m[2]
	}
	return "", path
}

// match takes the first unused interaction for the request, else the last
// used one; nil when none has its method, path and query.
func (s *Server) match(r *http.Request, path, version string) *Interaction {
	s.mu.Lock()
	defer s.mu.Unlock()
	last := -1
	for i := range s.cassette.Interactions {
		in := &s.cassette.Interactions[i]
		if !strings.EqualFold(in.Method, r.Method) || in.Path != path || in.Query != r.URL.RawQuery {
			continue
		}
		if in.Versioned != nil && *in.Versioned != (version != "") {
			continue
		}
		if in.Path == "/_ping" || !s.used[i] {
			if in.Path != "/_ping" {
				s.used[i] = true
			}
			return in
		}
		last = i
	}
	if last >= 0 {
		return &s.cassette.Interactions[last]
	}
	return nil
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	version, path := split(r.URL.Path)
	in := s.match(r, path, version)
	var body []byte
	if in == nil || !in.Hijack {
		body, _ = io.ReadAll(r.Body)
	}
	s.mu.Lock()
	s.requests = append(s.requests, Request{
		Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Version: version, Header: r.Header.Clone(),
		Body: body,
	})
	s.mu.Unlock()
	if in == nil {
		s.mu.Lock()
		s.unexpected = append(s.unexpected, fmt.Sprintf("unexpected request %s %s", r.Method, r.URL.RequestURI()))
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotImplemented)
		msg, _ := json.Marshal(map[string]string{
			"message": fmt.Sprintf("cassette %q has no interaction for %s %s", s.cassette.Name, r.Method,
				r.URL.RequestURI()),
		})
		_, _ = w.Write(msg)
		return
	}
	if len(in.RequestBody) > 0 && !in.Hijack && !Equivalent(in.RequestBody, body) {
		s.mu.Lock()
		s.mismatched = append(s.mismatched, fmt.Sprintf("%s %s: body %s, recorded %s", r.Method, r.URL.RequestURI(),
			Normalize(body), Normalize(in.RequestBody)))
		s.mu.Unlock()
	}
	if in.Hijack {
		raw, _ := base64.StdEncoding.DecodeString(in.Raw)
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", 500)
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = buf.Write(raw)
		_ = buf.Flush()
		// The engine closed the stream after its output; so does this.
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
		_ = conn.Close()
		return
	}
	for k, v := range in.Headers {
		w.Header().Set(k, v)
	}
	status := in.Status
	if status == 0 {
		status = http.StatusOK
	}
	payload, isJSON := in.payload()
	if isJSON && w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(payload)
	}
}

// payload is the response body to send.
func (in *Interaction) payload() ([]byte, bool) {
	switch {
	case len(in.Body) > 0:
		return append(append([]byte(nil), in.Body...), '\n'), true
	case in.Base64 != "":
		b, _ := base64.StdEncoding.DecodeString(in.Base64)
		return b, false
	}
	return []byte(in.Text), false
}

// Normalize is a JSON value with every empty member removed (null, "",
// 0, false, [] and {}), keys sorted: two bodies that say the same thing
// normalize to the same text, however each client spells its defaults.
func Normalize(data []byte) string {
	var v any
	if json.Unmarshal(data, &v) != nil {
		return strings.TrimSpace(string(data))
	}
	out, _ := json.Marshal(prune(v))
	return string(out)
}

// Equivalent reports two JSON bodies that normalize alike.
func Equivalent(a, b []byte) bool { return Normalize(a) == Normalize(b) }

func prune(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range t {
			if p := prune(val); !empty(p) {
				out[k] = p
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case []any:
		var out []any
		for _, val := range t {
			out = append(out, prune(val))
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return v
}

func empty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case bool:
		return !t
	case float64:
		return t == 0
	}
	return false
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

// Recorder is a proxy in front of a real engine's socket that records
// every exchange into a cassette. For development only: it is how a
// conformance case captures what an engine answered the upstream CLI.
type Recorder struct {
	Socket string
	Host   string

	target   string
	listener net.Listener
	dir      string
	wg       sync.WaitGroup

	mu       sync.Mutex
	cassette Cassette
}

// Record starts a recorder in front of the engine socket target.
func Record(target, name string) (*Recorder, error) {
	dir, socket, l, err := listen()
	if err != nil {
		return nil, err
	}
	r := &Recorder{Socket: socket, Host: "unix://" + socket, target: target, listener: l, dir: dir,
		cassette: Cassette{Name: name}}
	go r.accept()
	return r, nil
}

// Stop closes the recorder, waits for open exchanges and returns what it
// recorded.
func (r *Recorder) Stop() *Cassette {
	_ = r.listener.Close()
	r.wg.Wait()
	_ = os.RemoveAll(r.dir)
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.cassette
	return &c
}

func (r *Recorder) accept() {
	for {
		conn, err := r.listener.Accept()
		if err != nil {
			return
		}
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			r.handle(conn)
		}()
	}
}

func (r *Recorder) add(in Interaction) {
	r.mu.Lock()
	r.cassette.Interactions = append(r.cassette.Interactions, in)
	r.mu.Unlock()
}

func (r *Recorder) handle(client net.Conn) {
	defer client.Close()
	br := bufio.NewReader(client)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		upgrade := strings.EqualFold(req.Header.Get("Connection"), "Upgrade") || req.Header.Get("Upgrade") != ""
		var body []byte
		if !upgrade || req.ContentLength > 0 {
			body, _ = io.ReadAll(req.Body)
		}
		req.Body.Close()
		upstream, err := net.Dial("unix", r.target)
		if err != nil {
			return
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.ContentLength = int64(len(body))
		if err := req.Write(upstream); err != nil {
			upstream.Close()
			return
		}
		_, path := split(req.URL.Path)
		in := Interaction{Method: req.Method, Path: path, Query: req.URL.RawQuery}
		if len(body) > 0 && json.Valid(body) {
			in.RequestBody = json.RawMessage(body)
		}
		if upgrade {
			r.splice(client, br, upstream, req, in)
			return
		}
		resp, err := http.ReadResponse(bufio.NewReader(upstream), req)
		if err != nil {
			upstream.Close()
			return
		}
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		upstream.Close()
		in.Status = resp.StatusCode
		in.Headers = map[string]string{}
		for _, k := range []string{"Api-Version", "Ostype", "Builder-Version", "Micropod-Engine", "Docker-Experimental",
			"Content-Type"} {
			if v := resp.Header.Get(k); v != "" {
				in.Headers[k] = v
			}
		}
		trimmed := bytes.TrimSpace(payload)
		switch {
		case len(payload) == 0:
		case json.Valid(trimmed) && !bytes.Contains(trimmed, []byte("\n")):
			in.Body = json.RawMessage(trimmed)
		case isText(payload):
			in.Text = string(payload)
		default:
			in.Base64 = base64.StdEncoding.EncodeToString(payload)
		}
		r.add(in)
		out := &http.Response{StatusCode: resp.StatusCode, ProtoMajor: 1, ProtoMinor: 1, Header: resp.Header.Clone(),
			Body: io.NopCloser(bytes.NewReader(payload)), ContentLength: int64(len(payload))}
		out.Header.Del("Transfer-Encoding")
		if err := out.Write(client); err != nil {
			return
		}
	}
}

// splice relays an upgraded connection both ways, recording what the
// engine sent.
func (r *Recorder) splice(client net.Conn, br *bufio.Reader, upstream net.Conn, req *http.Request, in Interaction) {
	var raw bytes.Buffer
	tee := bufio.NewReader(io.TeeReader(upstream, &raw))
	resp, err := http.ReadResponse(tee, req)
	if err != nil {
		upstream.Close()
		return
	}
	in.Status = resp.StatusCode
	head := append([]byte(nil), raw.Bytes()...)
	// http.ReadResponse may have buffered stream bytes beyond the head.
	buffered := make([]byte, tee.Buffered())
	_, _ = io.ReadFull(tee, buffered)
	_, _ = client.Write(head)
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(upstream, br)
		if uc, ok := upstream.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
		close(done)
	}()
	var rest bytes.Buffer
	_, _ = io.Copy(io.MultiWriter(client, &rest), upstream)
	if uc, ok := client.(*net.UnixConn); ok {
		_ = uc.CloseWrite()
	}
	upstream.Close()
	<-done
	in.Hijack = true
	_ = buffered // already part of head (raw captured everything the reader consumed)
	in.Raw = base64.StdEncoding.EncodeToString(append(head, rest.Bytes()...))
	r.add(in)
}

func isText(b []byte) bool {
	for _, c := range b {
		if c < 0x09 || (c > 0x0d && c < 0x20) {
			return false
		}
	}
	return true
}
