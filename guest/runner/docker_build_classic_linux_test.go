package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	control "github.com/moby/buildkit/api/services/control"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestClassicBuildRequestParameters(t *testing.T) {
	q := url.Values{
		"t": {"app:ci", "registry.test/app:1", ""}, "dockerfile": {"build/Dockerfile"}, "target": {"final"},
		"buildargs": {`{"V":"1","UNSET":null}`}, "labels": {`{"a":"b"}`}, "nocache": {"1"}, "pull": {"1"},
		"extrahosts": {"db:10.0.0.2", ""}, "networkmode": {"none"}, "cachefrom": {`["cache:1",""]`}, "shmsize": {"67108864"},
		"q": {"1"}, "rm": {"1"}, "forcerm": {"1"}, "memory": {"0"}, "version": {"1"},
	}
	p, err := classicBuildRequest(q)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"filename": "build/Dockerfile", "target": "final", "build-arg:V": "1", "label:a": "b", "no-cache": "",
		"image-resolve-mode": "pull", "add-hosts": "db:10.0.0.2", "force-network-mode": "none", "shm-size": "67108864"}
	if !mapsEqual(p.attrs, want) || !slices.Equal(p.tags, []string{"app:ci", "registry.test/app:1"}) || !p.quiet || p.remote != "" {
		t.Errorf("plan %+v", p)
	}
	if len(p.cacheImports) != 1 || p.cacheImports[0].Type != "registry" || p.cacheImports[0].Attrs["ref"] != "cache:1" {
		t.Errorf("cache imports %v", p.cacheImports)
	}
	if p, err := classicBuildRequest(url.Values{}); err != nil || !mapsEqual(p.attrs, map[string]string{"filename": "Dockerfile"}) {
		t.Errorf("defaults %+v %v", p, err)
	}
	if p, err := classicBuildRequest(url.Values{"remote": {"https://github.com/example/app.git#main:dir"}}); err != nil || p.remote == "" {
		t.Errorf("git context %+v %v", p, err)
	}
	for query, want := range map[string]string{
		"version=2":                  "version=2",
		"networkmode=host":           "--network host is not available",
		"networkmode=container:abc":  "--network container:abc is not available",
		"squash=1":                   "--squash is not available",
		`outputs=[{"Type":"local"}]`: "--output needs buildx",
		"dockerfile=../Dockerfile":   "must be inside the build context",
		"dockerfile=/etc/passwd":     "must be inside the build context",
		"t=BAD TAG":                  "invalid tag",
		"buildargs=nope":             "invalid buildargs",
		"remote=file:///etc":         "unsupported build context",
		"platform=linux/riscv64":     "unsupported platform",
	} {
		values, _ := url.ParseQuery(query)
		_, err := classicBuildRequest(values)
		var api apiError
		if !errors.As(err, &api) || api.code != http.StatusBadRequest || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want 400 %q", query, err, want)
		}
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func TestClassicBuildCredentials(t *testing.T) {
	configs := map[string]any{
		"https://index.docker.io/v1/": map[string]string{"username": "hub-user", "password": "hub-pass"},
		"ghcr.io":                     map[string]string{"identitytoken": "ghcr-token"},
		"https://registry.test:5000":  map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte("r-user:r:pass"))},
	}
	raw, _ := json.Marshal(configs)
	for _, enc := range []*base64.Encoding{base64.URLEncoding, base64.StdEncoding} {
		creds, err := classicBuildCredentials(enc.EncodeToString(raw))
		if err != nil {
			t.Fatal(err)
		}
		for host, want := range map[string][2]string{
			"registry-1.docker.io": {"hub-user", "hub-pass"}, "docker.io": {"hub-user", "hub-pass"},
			"ghcr.io": {"", "ghcr-token"}, "registry.test:5000": {"r-user", "r:pass"}, "quay.io": {"", ""},
		} {
			if user, secret := creds.lookup(host); user != want[0] || secret != want[1] {
				t.Errorf("%s: %q %q", host, user, secret)
			}
		}
	}
	if creds, err := classicBuildCredentials(""); err != nil || creds != nil {
		t.Errorf("no header: %v %v", creds, err)
	}
	if _, err := classicBuildCredentials("!!"); err == nil {
		t.Error("an invalid header was accepted")
	}
}

// fakeSessionConn is a Control.Session server stream of the fake buildkitd
// as the connection it carries (buildkitd's grpchijack).
type fakeSessionConn struct {
	ss   grpc.ServerStream
	rest []byte
}

func (c *fakeSessionConn) Read(p []byte) (int, error) {
	for len(c.rest) == 0 {
		var b []byte
		if err := c.ss.RecvMsg(&b); err != nil {
			return 0, err
		}
		var m control.BytesMessage
		if err := proto.Unmarshal(b, &m); err != nil {
			return 0, err
		}
		c.rest = m.Data
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

func (c *fakeSessionConn) Write(p []byte) (int, error) {
	out, err := proto.Marshal(&control.BytesMessage{Data: p})
	if err == nil {
		err = c.ss.SendMsg(&out)
	}
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *fakeSessionConn) Close() error                     { return nil }
func (c *fakeSessionConn) LocalAddr() net.Addr              { return classicSessionAddr{} }
func (c *fakeSessionConn) RemoteAddr() net.Addr             { return classicSessionAddr{} }
func (c *fakeSessionConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeSessionConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeSessionConn) SetWriteDeadline(time.Time) error { return nil }

// sessionSeen is what the fake buildkitd got from a classic build's session.
type sessionSeen struct {
	md      metadata.MD
	healthy bool
	context []byte
	hub, gh [2]string
	pullErr error
}

// A classic build runs as the caller's build through its socket's proxy:
// its body reaches buildkitd as the build context, through the build's
// session (with the registry credentials the request carried), its query is
// the Dockerfile frontend's, its tags are a moby exporter's, an untrusted
// caller's cache mounts are in its own namespace, and BuildKit's progress
// and error come back as the classic builder's JSON stream.
func TestClassicBuildRunsAsTheCallersBuild(t *testing.T) {
	viewer := strings.Repeat("b", 64)
	h := newBuilderExecHarness(t, viewer)
	var tarball bytes.Buffer
	tw := tar.NewWriter(&tarball)
	for name, body := range map[string]string{"build/Dockerfile": "FROM alpine\nRUN echo hello from RUN\n", "app.txt": "app"} {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))})
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()

	solves, pulled := make(chan *control.SolveRequest, 1), make(chan sessionSeen, 1)
	h.up.mu.Lock()
	h.up.onSolve = func(req *control.SolveRequest) (*control.SolveResponse, error) {
		solves <- req
		select {
		case <-time.After(10 * time.Second):
		case seen := <-pulled:
			pulled <- seen
		}
		return nil, status.Error(codes.Unknown, `process "/bin/sh -c false" did not complete successfully: exit code: 1`)
	}
	started := timestamppb.New(time.Unix(100, 0))
	h.up.onStatus = func(string) []*control.StatusResponse {
		return []*control.StatusResponse{
			{Vertexes: []*control.Vertex{{Digest: "sha256:v1", Name: "[1/2] FROM docker.io/library/alpine", Started: started}}},
			{Logs: []*control.VertexLog{{Vertex: "sha256:v2", Msg: []byte("hello from RUN\n")}}},
			{Vertexes: []*control.Vertex{{Digest: "sha256:v1", Started: started, Completed: timestamppb.New(time.Unix(101, 0))},
				{Digest: "sha256:v3", Name: "[internal] load metadata", Cached: true}}},
		}
	}
	h.up.onSession = func(ss grpc.ServerStream) error {
		var seen sessionSeen
		seen.md, _ = metadata.FromIncomingContext(ss.Context())
		var dialed bool
		cc, err := grpc.NewClient("passthrough:///session", grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
				if dialed {
					return nil, errors.New("one session connection")
				}
				dialed = true
				return &fakeSessionConn{ss: ss}, nil
			}))
		if err != nil {
			return err
		}
		defer cc.Close()
		var req *control.SolveRequest
		select {
		case req = <-solves:
			solves <- req
		case <-time.After(10 * time.Second):
			return errors.New("no solve")
		}
		ctx, cancel := context.WithTimeout(ss.Context(), 10*time.Second)
		defer cancel()
		_, err = healthpb.NewHealthClient(cc).Check(ctx, &healthpb.HealthCheckRequest{})
		seen.healthy = err == nil
		for host, into := range map[string]*[2]string{"registry-1.docker.io": &seen.hub, "ghcr.io": &seen.gh} {
			in := dynamicpb.NewMessage(classicAuthRequest)
			in.Set(classicAuthRequest.Fields().ByNumber(1), protoreflect.ValueOfString(host))
			out := dynamicpb.NewMessage(classicAuthResponse)
			if err := cc.Invoke(ctx, "/moby.filesync.v1.Auth/Credentials", in, out); err == nil {
				into[0] = out.Get(classicAuthResponse.Fields().ByNumber(1)).String()
				into[1] = out.Get(classicAuthResponse.Fields().ByNumber(2)).String()
			}
		}
		u, _ := url.Parse(req.GetFrontendAttrs()["context"])
		stream, err := cc.NewStream(metadata.AppendToOutgoingContext(ctx, "urlpath", u.Path, "urlhost", u.Host),
			&grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, "/moby.upload.v1.Upload/Pull")
		if err == nil {
			err = stream.CloseSend()
		}
		for err == nil {
			var msg control.BytesMessage
			if err = stream.RecvMsg(&msg); err == nil {
				seen.context = append(seen.context, msg.Data...)
			}
		}
		if !errors.Is(err, io.EOF) {
			seen.pullErr = err
		}
		pulled <- seen
		<-ss.Context().Done()
		return nil
	}
	h.up.mu.Unlock()

	sock := filepath.Join(h.dir, "classic.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := h.engine.classicBuild(w, r.WithContext(withViewer(r.Context(), viewer))); err != nil {
			writeJSON(w, 500, map[string]string{"message": err.Error()})
		}
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	creds, _ := json.Marshal(map[string]any{"https://index.docker.io/v1/": map[string]string{"username": "hub-user", "password": "hub-pass"},
		"ghcr.io": map[string]string{"identitytoken": "ghcr-token"}})
	query := url.Values{"t": {"app:ci", "registry.test/app:1"}, "dockerfile": {"build/Dockerfile"}, "buildargs": {`{"V":"1"}`}, "cachefrom": {`["cache:1"]`}}
	req, _ := http.NewRequest(http.MethodPost, "http://docker/v1.47/build?"+query.Encode(), bytes.NewReader(tarball.Bytes()))
	req.Header.Set("Content-Type", "application/x-tar")
	req.Header.Set("X-Registry-Config", base64.URLEncoding.EncodeToString(creds))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("classic build answered %s %v", resp.Status, resp.Header)
	}
	var lines []string
	var failure string
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		var msg struct {
			Stream      string
			Error       string
			ErrorDetail struct{ Message string }
		}
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			t.Fatalf("not a JSON message: %q", scanner.Text())
		}
		lines = append(lines, msg.Stream)
		if msg.Error != "" {
			failure = msg.ErrorDetail.Message
		}
	}
	solved := <-solves
	seen := <-pulled
	if !strings.Contains(failure, "exit code: 1") {
		t.Errorf("the build's error reached the client as %q", failure)
	}
	for _, want := range []string{"#1 [1/2] FROM docker.io/library/alpine\n", "#2 hello from RUN\n", "#1 DONE 1.0s\n", "#3 [internal] load metadata\n", "#3 CACHED\n"} {
		if !slices.Contains(lines, want) {
			t.Errorf("progress %q is missing from %q", want, lines)
		}
	}
	if !bytes.Equal(seen.context, tarball.Bytes()) || seen.pullErr != nil {
		t.Errorf("buildkitd pulled %d bytes of a %d byte context: %v", len(seen.context), tarball.Len(), seen.pullErr)
	}
	if !seen.healthy || seen.hub != [2]string{"hub-user", "hub-pass"} || seen.gh != [2]string{"", "ghcr-token"} {
		t.Errorf("session health %v, credentials %v %v", seen.healthy, seen.hub, seen.gh)
	}
	id := seen.md.Get("x-docker-expose-session-uuid")
	if len(id) != 1 || solved.GetSession() != id[0] || !slices.Contains(seen.md.Get("x-docker-expose-session-grpc-method"), "/moby.upload.v1.Upload/Pull") {
		t.Errorf("session metadata %v, solve session %q", seen.md, solved.GetSession())
	}
	attrs := solved.GetFrontendAttrs()
	if solved.GetFrontend() != "dockerfile.v0" || attrs["filename"] != "build/Dockerfile" || attrs["build-arg:V"] != "1" ||
		!strings.HasPrefix(attrs["context"], "http://buildkit-session/") || attrs[buildCacheMountNS] != untrustedBuildCaches || solved.GetRef() == "" {
		t.Errorf("frontend %q attributes %v ref %q", solved.GetFrontend(), attrs, solved.GetRef())
	}
	exporters := solved.GetExporters()
	if len(exporters) != 1 || exporters[0].Type != "image" || exporters[0].Attrs["name"] != "docker.io/library/app:ci,registry.test/app:1" || exporters[0].Attrs["unpack"] != "true" {
		t.Errorf("exporters %v", exporters)
	}
	if imports := solved.GetCache().GetImports(); len(imports) != 1 || imports[0].Attrs["ref"] != "cache:1" {
		t.Errorf("cache imports %v", imports)
	}
}

// The classic builder's last messages: the image ID (aux), then its
// "Successfully" lines, or, quiet, the ID alone, as `docker build -q`
// prints it.
func TestClassicBuildOutput(t *testing.T) {
	id := "sha256:" + strings.Repeat("ab", 32)
	read := func(b *bytes.Buffer) []map[string]any {
		var out []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(b.String()), "\n") {
			var msg map[string]any
			if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &msg); err != nil {
				t.Fatalf("%q: %v", line, err)
			}
			out = append(out, msg)
		}
		return out
	}
	var b bytes.Buffer
	o := &classicOutput{w: &b, flush: func() error { return nil }, vertices: map[string]*classicVertex{}}
	o.finish(map[string]string{"containerimage.config.digest": id}, []string{"app:ci", "registry.test/app", "docker.io/library/tool:1"})
	got := read(&b)
	if len(got) != 5 || got[0]["aux"].(map[string]any)["ID"] != id || got[1]["stream"] != "Successfully built abababababab\n" ||
		got[2]["stream"] != "Successfully tagged app:ci\n" || got[3]["stream"] != "Successfully tagged registry.test/app:latest\n" ||
		got[4]["stream"] != "Successfully tagged tool:1\n" {
		t.Errorf("messages %v", got)
	}
	b.Reset()
	o.quiet = true
	o.status(&control.StatusResponse{Logs: []*control.VertexLog{{Vertex: "v", Msg: []byte("quiet please\n")}}})
	o.finish(map[string]string{"containerimage.config.digest": id}, []string{"app:ci"})
	if got := read(&b); len(got) != 2 || got[1]["stream"] != id+"\n" {
		t.Errorf("quiet messages %v", got)
	}
	b.Reset()
	o.finish(map[string]string{}, nil)
	if got := read(&b); len(got) != 1 || got[0]["error"] == nil {
		t.Errorf("a build that named no image: %v", got)
	}
}

// classicResponse is a classic build's response writer that notes what is
// written after the build's last message (its error), and after the handler
// returned. onLast runs as the last message is written.
type classicResponse struct {
	mu       sync.Mutex
	header   http.Header
	last     bool
	late     []string
	onLast   func()
	returned atomic.Bool
	after    atomic.Int32
}

func (w *classicResponse) Header() http.Header { return w.header }
func (w *classicResponse) WriteHeader(int)     {}
func (w *classicResponse) Flush()              {}

func (w *classicResponse) Write(p []byte) (int, error) {
	if w.returned.Load() {
		w.after.Add(1)
	}
	w.mu.Lock()
	if w.last {
		w.late = append(w.late, string(p))
	}
	last := bytes.Contains(p, []byte(`"errorDetail"`))
	w.last = w.last || last
	w.mu.Unlock()
	if last && w.onLast != nil {
		w.onLast()
	}
	return len(p), nil
}

// A build's progress that goes on after the build has ended is cut off, and
// what it was writing is written, before the build's last message: nothing
// is written after it, or after the handler has returned (when net/http has
// finished the response).
func TestAClassicBuildWritesNothingAfterItsLastMessage(t *testing.T) {
	h := newBuilderExecHarness(t, "")
	late := make(chan struct{})
	h.up.mu.Lock()
	h.up.onSolve = func(*control.SolveRequest) (*control.SolveResponse, error) {
		return nil, status.Error(codes.Unknown, "the build failed")
	}
	// Progress that does not end with the build, and has one more message as
	// the build's last one is written.
	h.up.onStatusStream = func(ctx context.Context, _ string, send func(*control.StatusResponse) error) error {
		select {
		case <-late:
			_ = send(&control.StatusResponse{Logs: []*control.VertexLog{{Vertex: "v", Msg: []byte("late progress\n")}}})
		case <-ctx.Done():
		}
		<-ctx.Done()
		return nil
	}
	h.up.onSession = func(ss grpc.ServerStream) error {
		<-ss.Context().Done()
		return nil
	}
	h.up.mu.Unlock()
	w := &classicResponse{header: http.Header{}, onLast: func() {
		close(late)
		// Long enough for the message to reach the build's progress reader.
		time.Sleep(300 * time.Millisecond)
	}}
	r := httptest.NewRequest(http.MethodPost, "/v1.47/build", strings.NewReader("context"))
	if err := h.engine.classicBuild(w, r); err != nil {
		t.Fatal(err)
	}
	w.returned.Store(true)
	time.Sleep(500 * time.Millisecond)
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.last || len(w.late) != 0 || w.after.Load() != 0 {
		t.Errorf("last message written %v; after it: %q; writes after the handler returned: %d", w.last, w.late, w.after.Load())
	}
}

func TestDelegatedSocketsServeClassicBuilds(t *testing.T) {
	if !delegatedRoute(http.MethodPost, "/v1.47/build") || delegatedRoute(http.MethodGet, "/build") {
		t.Error("POST /build is a delegated socket's route, and only POST")
	}
	w := httptest.NewRecorder()
	if err := (&dockerEngine{}).classicBuild(w, httptest.NewRequest(http.MethodPost, "/build", nil)); err == nil || !strings.Contains(err.Error(), "BuildKit is unavailable") {
		t.Errorf("a classic build without BuildKit: %v", err)
	}
}
