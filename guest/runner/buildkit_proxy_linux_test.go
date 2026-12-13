package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/containerd/filters"
	control "github.com/moby/buildkit/api/services/control"
	types "github.com/moby/buildkit/api/types"
	gwpb "github.com/moby/buildkit/frontend/gateway/pb"
	"github.com/moby/buildkit/solver/errdefs"
	"github.com/moby/buildkit/solver/pb"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// The fake upstream decodes the known BuildKit RPCs using their real generated
// bindings. Its generic probe accepts an opaque stream to test forwarding.
type buildkitTestCodec struct{}

func (buildkitTestCodec) Marshal(v any) ([]byte, error) { return *v.(*[]byte), nil }
func (buildkitTestCodec) Unmarshal(b []byte, v any) error {
	*v.(*[]byte) = append([]byte(nil), b...)
	return nil
}
func (buildkitTestCodec) Name() string { return "proto" }

type fakeBuildkit struct {
	mu     sync.Mutex
	calls  map[string]metadata.MD
	counts map[string]int
	solve  *control.SolveRequest
	// gateway is the last frontend gateway Solve it decoded.
	gateway *gwpb.SolveRequest
	// known are the refs of the builds it has (every ref it solved), which
	// ListenBuildHistory lists. listening and deleted are BuildKit's own
	// (solver/llbsolver/history, Queue.Listen and Queue.delete, v0.26 and
	// v0.34): a Listen of a ref counts in listening and leaves the ref there,
	// at zero, after it; a deletion of a record whose ref is there only marks
	// it deleted, and the last listener of a deleted ref to end removes it.
	known     map[string]bool
	listening map[string]int
	deleted   map[string]bool
	// filters is the Filter of every ListenBuildHistory.
	filters [][]string
	// onSession, onSolve and onStatus, when set, answer those calls as a
	// test's buildkitd would (after the call is recorded).
	onSession func(grpc.ServerStream) error
	onSolve   func(*control.SolveRequest) (*control.SolveResponse, error)
	onStatus  func(ref string) []*control.StatusResponse
	// onStatusStream, when set, is a Status stream, until it returns.
	onStatusStream func(ctx context.Context, ref string, send func(*control.StatusResponse) error) error
}

// listenHistory answers a ListenBuildHistory as buildkitd's history queue
// does for the records it has (it has no running builds): EarlyExit, the
// filters in containerd's syntax.
func (f *fakeBuildkit) listenHistory(req *control.BuildHistoryRequest, ss grpc.ServerStream) error {
	filter, err := filters.ParseAll(req.Filter...)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	f.mu.Lock()
	if f.listening == nil {
		f.listening, f.deleted = map[string]int{}, map[string]bool{}
	}
	f.filters = append(f.filters, req.Filter)
	if ref := req.Ref; ref != "" {
		if f.deleted[ref] {
			f.mu.Unlock()
			return status.Errorf(codes.NotFound, "ref %s is deleted", ref)
		}
		f.listening[ref]++
		defer func() {
			f.mu.Lock()
			f.listening[ref]--
			if f.deleted[ref] && f.listening[ref] == 0 {
				delete(f.listening, ref)
				f.deleteLocked(ref)
			}
			f.mu.Unlock()
		}()
	}
	var refs []string
	for ref := range f.known {
		if (req.Ref == "" || ref == req.Ref) && !f.deleted[ref] {
			refs = append(refs, ref)
		}
	}
	f.mu.Unlock()
	slices.Sort(refs)
	for _, ref := range refs {
		if !filter.Match(filters.AdapterFunc(func(path []string) (string, bool) {
			return ref, len(path) == 1 && path[0] == "ref"
		})) {
			continue
		}
		resp, err := proto.Marshal(&control.BuildHistoryEvent{Type: control.BuildHistoryEventType_COMPLETE,
			Record: &control.BuildHistoryRecord{Ref: ref}})
		if err != nil {
			return err
		}
		if err := ss.SendMsg(&resp); err != nil {
			return err
		}
	}
	return nil
}

// deleteHistory deletes the record of ref as buildkitd's history queue does.
func (f *fakeBuildkit) deleteHistory(ref string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, listened := f.listening[ref]; listened {
		f.deleted[ref] = true
		return
	}
	f.deleteLocked(ref)
}

func (f *fakeBuildkit) deleteLocked(ref string) {
	delete(f.known, ref)
	delete(f.deleted, ref)
}

// count is how many times method reached the fake.
func (f *fakeBuildkit) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counts[method]
}

func (f *fakeBuildkit) handle(_ any, ss grpc.ServerStream) error {
	method, _ := grpc.MethodFromServerStream(ss)
	md, _ := metadata.FromIncomingContext(ss.Context())
	f.mu.Lock()
	f.calls[method] = md
	if f.counts == nil {
		f.counts = map[string]int{}
	}
	f.counts[method]++
	onSession, onStatus, onStatusStream := f.onSession, f.onStatus, f.onStatusStream
	f.mu.Unlock()
	switch method {
	case control.Control_Status_FullMethodName:
		var b []byte
		if err := ss.RecvMsg(&b); err != nil {
			return err
		}
		var req control.StatusRequest
		if err := proto.Unmarshal(b, &req); err != nil {
			return err
		}
		if onStatusStream != nil {
			return onStatusStream(ss.Context(), req.Ref, func(msg *control.StatusResponse) error {
				out, err := proto.Marshal(msg)
				if err == nil {
					err = ss.SendMsg(&out)
				}
				return err
			})
		}
		if onStatus != nil {
			for _, msg := range onStatus(req.Ref) {
				out, err := proto.Marshal(msg)
				if err != nil {
					return err
				}
				if err := ss.SendMsg(&out); err != nil {
					return err
				}
			}
			return nil
		}
		resp, err := proto.Marshal(&control.StatusResponse{Logs: []*control.VertexLog{{Msg: []byte("log of " + req.Ref)}}})
		if err != nil {
			return err
		}
		return ss.SendMsg(&resp)
	case control.Control_Solve_FullMethodName:
		var b []byte
		if err := ss.RecvMsg(&b); err != nil {
			return err
		}
		var req control.SolveRequest
		if err := proto.Unmarshal(b, &req); err != nil {
			return err
		}
		f.mu.Lock()
		f.solve = &req
		if f.known == nil {
			f.known = map[string]bool{}
		}
		f.known[req.Ref] = true
		onSolve := f.onSolve
		f.mu.Unlock()
		_ = ss.SetHeader(metadata.Pairs("x-up-header", "h1"))
		ss.SetTrailer(metadata.Pairs("x-up-trailer", "t1"))
		answer := &control.SolveResponse{ExporterResponse: map[string]string{"test": "solved"}}
		if onSolve != nil {
			var err error
			if answer, err = onSolve(&req); err != nil {
				return err
			}
		}
		resp, err := proto.Marshal(answer)
		if err != nil {
			return err
		}
		return ss.SendMsg(&resp)
	case control.Control_ListenBuildHistory_FullMethodName:
		var b []byte
		if err := ss.RecvMsg(&b); err != nil {
			return err
		}
		var req control.BuildHistoryRequest
		if proto.Unmarshal(b, &req) != nil {
			return ss.SendMsg(&b) // a probe of opaque bytes is echoed
		}
		return f.listenHistory(&req, ss)
	case control.Control_UpdateBuildHistory_FullMethodName:
		var b []byte
		if err := ss.RecvMsg(&b); err != nil {
			return err
		}
		var req control.UpdateBuildHistoryRequest
		if proto.Unmarshal(b, &req) != nil {
			return ss.SendMsg(&b) // a probe of opaque bytes is echoed
		}
		if req.Delete {
			f.deleteHistory(req.Ref)
		}
		resp, err := proto.Marshal(&control.UpdateBuildHistoryResponse{})
		if err != nil {
			return err
		}
		return ss.SendMsg(&resp)
	case gwpb.LLBBridge_Solve_FullMethodName:
		var b []byte
		if err := ss.RecvMsg(&b); err != nil {
			return err
		}
		var req gwpb.SolveRequest
		if err := proto.Unmarshal(b, &req); err != nil {
			return ss.SendMsg(&b) // a probe of opaque bytes is echoed
		}
		f.mu.Lock()
		f.gateway = &req
		f.mu.Unlock()
		resp, err := proto.Marshal(&gwpb.SolveResponse{})
		if err != nil {
			return err
		}
		return ss.SendMsg(&resp)
	case control.Control_ListWorkers_FullMethodName, control.Control_Info_FullMethodName:
		var b []byte
		if err := ss.RecvMsg(&b); err != nil {
			return err
		}
		// Whatever the request (a probe sends opaque bytes): one arm64 worker
		// that emulates amd64, and buildkitd's version.
		var resp proto.Message = &control.InfoResponse{BuildkitVersion: &types.BuildkitVersion{
			Package: "github.com/moby/buildkit", Version: "v0.34.1", Revision: "f1e2d3"}}
		if method == control.Control_ListWorkers_FullMethodName {
			resp = &control.ListWorkersResponse{Record: []*types.WorkerRecord{{ID: "w0", Platforms: []*pb.Platform{
				{OS: "linux", Architecture: "arm64"}, {OS: "linux", Architecture: "amd64"}}}}}
		}
		out, err := proto.Marshal(resp)
		if err != nil {
			return err
		}
		return ss.SendMsg(&out)
	case "/test.Echo/Fail":
		// As buildkitd fails a call before it answers anything: its status,
		// error details and trailer in one Trailers-Only response.
		ss.SetTrailer(metadata.Pairs("x-up-trailer", "t-fail"))
		st, err := status.New(codes.NotFound, "nope").WithDetails(&errdefs.Vertex{Digest: "sha256:f00d"})
		if err != nil {
			return err
		}
		return st.Err()
	case control.Control_Session_FullMethodName:
		if onSession != nil {
			return onSession(ss)
		}
		for {
			var b []byte
			if err := ss.RecvMsg(&b); errors.Is(err, io.EOF) {
				return nil
			} else if err != nil {
				return err
			}
			var req control.BytesMessage
			if err := proto.Unmarshal(b, &req); err != nil {
				return err
			}
			out, err := proto.Marshal(&control.BytesMessage{Data: bytes.ToUpper(req.Data)})
			if err != nil {
				return err
			}
			if err := ss.SendMsg(&out); err != nil {
				return err
			}
		}
	default:
		for {
			var b []byte
			if err := ss.RecvMsg(&b); errors.Is(err, io.EOF) {
				return nil
			} else if err != nil {
				return err
			}
			out := bytes.ToUpper(b)
			if err := ss.SendMsg(&out); err != nil {
				return err
			}
		}
	}
}

// proxyHarness runs a fake buildkitd, the engine's /grpc and /session upgrade
// handler in front of it, and dials the handler the way buildx does.
type proxyHarness struct {
	up     *fakeBuildkit
	sock   string
	engine *dockerEngine
	dir    string
}

func newProxyHarness(t *testing.T) *proxyHarness {
	t.Helper()
	dir := t.TempDir()
	h := &proxyHarness{up: &fakeBuildkit{calls: map[string]metadata.MD{}}, sock: filepath.Join(dir, "docker.sock")}
	upSock := filepath.Join(dir, "buildkitd.sock")
	ul, err := net.Listen("unix", upSock)
	if err != nil {
		t.Fatal(err)
	}
	upstream := grpc.NewServer(grpc.UnknownServiceHandler(h.up.handle), grpc.ForceServerCodec(buildkitTestCodec{}))
	go upstream.Serve(ul)
	t.Cleanup(upstream.Stop)
	pl, err := net.Listen("unix", h.sock)
	if err != nil {
		t.Fatal(err)
	}
	h.engine, h.dir = &dockerEngine{buildkitSocket: upSock}, dir
	srv := &http.Server{ReadTimeout: 30 * time.Second, Handler: h.engine}
	go srv.Serve(pl)
	t.Cleanup(func() { srv.Close() })
	return h
}

// delegated is a harness on the same engine and fake buildkitd whose socket
// is viewer's delegated one.
func (h *proxyHarness) delegated(t *testing.T, viewer string) *proxyHarness {
	t.Helper()
	d := &proxyHarness{up: h.up, sock: filepath.Join(h.dir, viewer[:8]+".sock"), engine: h.engine, dir: h.dir}
	pl, err := net.Listen("unix", d.sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadTimeout: 30 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.engine.ServeHTTP(w, r.WithContext(withViewer(r.Context(), viewer)))
	})}
	go srv.Serve(pl)
	t.Cleanup(func() { srv.Close() })
	return d
}

// upgrade sends what the Docker client's DialHijack sends and returns the
// switched connection, or the refusal.
func (h *proxyHarness) upgrade(t *testing.T, path string, header http.Header) (net.Conn, *http.Response) {
	t.Helper()
	conn, err := net.Dial("unix", h.sock)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", "http://docker"+path, nil)
	for k, v := range header {
		req.Header[k] = v
	}
	if req.Header.Get("Upgrade") == "" {
		req.Header.Set("Upgrade", "h2c")
	}
	req.Header.Set("Connection", "Upgrade")
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, resp
	}
	if resp.Header.Get("Upgrade") != "h2c" {
		t.Fatalf("101 without Upgrade: h2c: %v", resp.Header)
	}
	return buildkitClientConn{conn, br}, resp
}

func (h *proxyHarness) client(t *testing.T) *grpc.ClientConn {
	t.Helper()
	conn, _ := h.upgrade(t, "/grpc", nil)
	if conn == nil {
		t.Fatal("upgrade refused")
	}
	used := false
	cc, err := grpc.NewClient("passthrough:///docker", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			if used {
				return nil, errors.New("the hijacked connection is gone")
			}
			used = true
			return conn, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	return cc
}

func TestGRPCProxyForwardsAndRewritesSolve(t *testing.T) {
	h := newProxyHarness(t)
	cc := h.client(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "x-client-md", "v1")

	req := &control.SolveRequest{Ref: "r1", ExporterDeprecated: "moby", ExporterAttrsDeprecated: map[string]string{"name": "app:1"},
		Exporters: []*control.Exporter{{Type: "moby", Attrs: map[string]string{"name": "app:1"}}}}
	var header, trailer metadata.MD
	result, err := control.NewControlClient(cc).Solve(ctx, req, grpc.Header(&header), grpc.Trailer(&trailer))
	if err != nil {
		t.Fatal(err)
	}
	if result.GetExporterResponse()["test"] != "solved" {
		t.Fatalf("Solve response %v", result)
	}
	if !slices.Equal(header.Get("x-up-header"), []string{"h1"}) || !slices.Equal(trailer.Get("x-up-trailer"), []string{"t1"}) {
		t.Fatalf("upstream header %v / trailer %v", header, trailer)
	}
	h.up.mu.Lock()
	got := h.up.solve
	md := h.up.calls[control.Control_Solve_FullMethodName]
	h.up.mu.Unlock()
	if got.GetExporterDeprecated() != "image" || len(got.GetExporters()) != 1 || got.Exporters[0].Type != "image" ||
		got.Exporters[0].Attrs["name"] != "docker.io/library/app:1" || got.GetExporterAttrsDeprecated()["unpack"] != "true" {
		t.Fatalf("upstream received %+v", got)
	}
	if v := md.Get("x-client-md"); len(v) != 1 || v[0] != "v1" {
		t.Fatalf("client metadata not forwarded: %v", md)
	}

	// Any other service passes through byte for byte, as a bidirectional stream.
	stream, err := cc.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, "/moby.buildkit.v1.frontend.LLBBridge/Ping", grpc.ForceCodec(buildkitTestCodec{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"a\x00b", "cd", strings.Repeat("e", 3<<20)} {
		msg := []byte(s)
		if err := stream.SendMsg(&msg); err != nil {
			t.Fatal(err)
		}
		var echo []byte
		if err := stream.RecvMsg(&echo); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(echo, bytes.ToUpper(msg)) {
			t.Fatalf("echo of %d bytes differs", len(msg))
		}
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	var tail []byte
	if err := stream.RecvMsg(&tail); !errors.Is(err, io.EOF) {
		t.Fatalf("stream end: %v", err)
	}

	// An upstream status reaches the client unchanged.
	assertUpstreamFailure(t, ctx, cc)
}

// assertUpstreamFailure calls the fake buildkitd's failing method through cc
// and requires its status, error details and trailer as buildkitd sent them.
func assertUpstreamFailure(t *testing.T, ctx context.Context, cc *grpc.ClientConn) {
	t.Helper()
	var reqBytes, resp []byte
	var trailer metadata.MD
	err := cc.Invoke(ctx, "/test.Echo/Fail", &reqBytes, &resp, grpc.ForceCodec(buildkitTestCodec{}), grpc.Trailer(&trailer))
	st, _ := status.FromError(err)
	if st.Code() != codes.NotFound || st.Message() != "nope" {
		t.Errorf("upstream error became %v", err)
		return
	}
	if details := st.Details(); len(details) != 1 {
		t.Errorf("upstream error details became %v", details)
	} else if v, ok := details[0].(*errdefs.Vertex); !ok || v.GetDigest() != "sha256:f00d" {
		t.Errorf("upstream error detail became %v", details[0])
	}
	if !slices.Equal(trailer.Get("x-up-trailer"), []string{"t-fail"}) {
		t.Errorf("upstream error trailer became %v", trailer)
	}
}

// headersFirst sends a response's headers as soon as they are written, as
// ReverseProxy's immediate flush (a timer's, FlushInterval -1) can before the
// handler has read to the end of buildkitd's response.
type headersFirst struct{ http.ResponseWriter }

func (w headersFirst) WriteHeader(code int) {
	w.ResponseWriter.WriteHeader(code)
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w headersFirst) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// A call buildkitd ends before it answers anything (an error, or a stream of
// no messages) comes back as one Trailers-Only HEADERS frame. Through the
// passthrough its status reaches the client as buildkitd sent it, details and
// trailer too, even when the response's headers have gone out first: not as
// "server closed the stream without sending trailers".
func TestGRPCPassthroughKeepsAStatusWhenTheHeadersGoFirst(t *testing.T) {
	h := newProxyHarness(t)
	proxy, closeProxy := buildkitPassthrough(h.engine.buildkitSocket)
	t.Cleanup(closeProxy)
	sock := filepath.Join(h.dir, "passthrough.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { proxy.ServeHTTP(headersFirst{w}, r) })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				(&http2.Server{}).ServeConn(conn, &http2.ServeConnOpts{Handler: handler})
			}()
		}
	}()
	cc, err := grpc.NewClient("unix://"+sock, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	assertUpstreamFailure(t, ctx, cc)

	// A stream that ends with no messages (no build in the history) ends OK.
	history, err := control.NewControlClient(cc).ListenBuildHistory(ctx, &control.BuildHistoryRequest{EarlyExit: true})
	if err != nil {
		t.Fatal(err)
	}
	if event, err := history.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("an empty history ended with %v, %v", event, err)
	}
	if n := h.up.count(control.Control_ListenBuildHistory_FullMethodName); n != 1 {
		t.Fatalf("ListenBuildHistory reached buildkitd %d times", n)
	}
}

func TestSessionBridge(t *testing.T) {
	h := newProxyHarness(t)
	conn, resp := h.upgrade(t, "/session", http.Header{
		"X-Docker-Expose-Session-Uuid":             {"u1"},
		"X-Docker-Expose-Session-Sharedkey":        {"k1"},
		"X-Docker-Expose-Session-Grpc-Method":      {"/moby.filesync.v1.FileSync/DiffCopy", "/grpc.health.v1.Health/Check"},
		"X-Buildkit-Session-Health-Custom-Timeout": {"30s"},
		"X-Unrelated": {"no"},
	})
	if conn == nil {
		t.Fatalf("session upgrade refused: %s", resp.Status)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	big := bytes.Repeat([]byte("xy"), 100<<10) // spans several 32 KiB frames
	go func() { conn.Write([]byte("hello")); conn.Write(big) }()
	want := append([]byte("HELLO"), bytes.ToUpper(big)...)
	got := make([]byte, len(want))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("session bytes changed in transit")
	}
	h.up.mu.Lock()
	md := h.up.calls[control.Control_Session_FullMethodName]
	h.up.mu.Unlock()
	if md.Get("x-docker-expose-session-uuid")[0] != "u1" || md.Get("x-docker-expose-session-sharedkey")[0] != "k1" ||
		!slices.Equal(md.Get("x-docker-expose-session-grpc-method"), []string{"/moby.filesync.v1.FileSync/DiffCopy", "/grpc.health.v1.Health/Check"}) ||
		!slices.Equal(md.Get("x-buildkit-session-health-custom-timeout"), []string{"30s"}) || len(md.Get("x-unrelated")) != 0 {
		t.Fatalf("session metadata %v", md)
	}
	// The client's half-close ends the upstream session, which closes the connection.
	if err := conn.(buildkitClientConn).Conn.(*net.UnixConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if n, err := conn.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("after half-close: n=%d err=%v", n, err)
	}
}

func TestUpgradeRequiresH2C(t *testing.T) {
	h := newProxyHarness(t)
	for _, path := range []string{"/grpc", "/session"} {
		conn, resp := h.upgrade(t, path, http.Header{"Upgrade": {"tcp"}})
		if conn != nil || resp.StatusCode != 400 {
			t.Fatalf("%s with Upgrade: tcp answered %v", path, resp.Status)
		}
	}
}

func TestExtraRoutesAndVersionCapabilities(t *testing.T) {
	saved := extraRoutes
	t.Cleanup(func() { extraRoutes = saved })
	var seen []string
	extraRoutes = append(extraRoutes[:len(extraRoutes):len(extraRoutes)],
		func(_ *dockerEngine, w http.ResponseWriter, _ *http.Request, method, path string) (bool, error) {
			seen = append(seen, method+" "+path)
			if path == "micropod/test-route" {
				writeJSON(w, 200, map[string]string{"route": "first"})
				return true, nil
			}
			return false, nil
		},
		func(_ *dockerEngine, w http.ResponseWriter, _ *http.Request, _, path string) (bool, error) {
			if path == "micropod/test-route" {
				t.Error("a later route ran after an earlier one handled the request")
			}
			if path == "micropod/test-error" {
				return true, fail(418, "teapot")
			}
			return false, nil
		})
	s := &dockerEngine{}
	call := func(target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
		return rec
	}
	if rec := call("/v1.47/micropod/test-route"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "first") {
		t.Fatalf("route: %d %s", rec.Code, rec.Body)
	}
	if rec := call("/micropod/test-error"); rec.Code != 418 || !strings.Contains(rec.Body.String(), "teapot") {
		t.Fatalf("route error: %d %s", rec.Code, rec.Body)
	}
	if rec := call("/v1.44/nothing/here"); rec.Code != 501 {
		t.Fatalf("unrouted request: %d %s", rec.Code, rec.Body)
	}
	if !slices.Equal(seen, []string{"GET micropod/test-route", "GET micropod/test-error", "GET nothing/here"}) {
		t.Fatalf("routes saw %v", seen)
	}

	for _, socket := range []string{"", "/local/buildkit.sock"} {
		s.buildkitSocket = socket
		if ping := call("/_ping"); (ping.Header().Get("Builder-Version") == "2") != (socket != "") {
			t.Fatalf("socket %q: Builder-Version %q", socket, ping.Header().Get("Builder-Version"))
		}
		var version struct {
			GitCommit            string
			MicropodCapabilities []string
		}
		if err := json.Unmarshal(call("/version").Body.Bytes(), &version); err != nil {
			t.Fatal(err)
		}
		if version.GitCommit != engineCommit || !slices.Equal(version.MicropodCapabilities, engineCapabilities(socket != "")) {
			t.Fatalf("socket %q: version %+v", socket, version)
		}
	}
	if !slices.Equal(engineCapabilities(true), []string{"caches", "buildkit", "grpc-build"}) || !slices.Equal(engineCapabilities(false), []string{"caches"}) {
		t.Fatal("capability lists changed")
	}
}

// What a delegated socket can make the engine keep of its builds is bounded:
// a Solve the proxy refuses records no build (and so reaches no build's
// progress), a ref longer than buildkitMaxRef is refused before anything,
// and a socket holds at most buildkitRefsPerOwner refs, while another
// socket and the host's are not held to its count.
func TestADelegatedSocketsBuildRefsAreBounded(t *testing.T) {
	old := buildkitRefWait
	buildkitRefWait = 200 * time.Millisecond
	t.Cleanup(func() { buildkitRefWait = old })
	host := newProxyHarness(t)
	a := control.NewControlClient(host.delegated(t, strings.Repeat("a", 64)).client(t))
	b := control.NewControlClient(host.delegated(t, strings.Repeat("b", 64)).client(t))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	code := func(err error) codes.Code { st, _ := status.FromError(err); return st.Code() }
	refs := func() int {
		host.engine.builds.mu.Lock()
		defer host.engine.builds.mu.Unlock()
		return len(host.engine.builds.refs)
	}

	bad := []*control.Exporter{{Type: "moby", Attrs: map[string]string{"name": "Bad Tag!"}}}
	if _, err := a.Solve(ctx, &control.SolveRequest{Ref: "refused", Exporters: bad}); code(err) != codes.InvalidArgument {
		t.Fatalf("a Solve with an invalid image name: %v", err)
	}
	if n := refs(); n != 0 {
		t.Errorf("a refused Solve left %d build refs", n)
	}
	stream, err := a.Status(ctx, &control.StatusRequest{Ref: "refused"})
	if err == nil {
		_, err = stream.Recv()
	}
	if code(err) != codes.NotFound || host.up.count(control.Control_Status_FullMethodName) != 0 {
		t.Errorf("the progress of a refused Solve's ref: %v", err)
	}
	if _, err := a.Solve(ctx, &control.SolveRequest{Ref: strings.Repeat("r", 1<<20)}); code(err) != codes.InvalidArgument {
		t.Errorf("a Solve with a 1 MiB ref: %v", err)
	}
	if n := host.up.count(control.Control_Solve_FullMethodName); n != 0 || refs() != 0 {
		t.Fatalf("refused Solves reached buildkitd %d times and left %d refs", n, refs())
	}

	for i := range buildkitRefsPerOwner {
		if _, err := a.Solve(ctx, &control.SolveRequest{Ref: fmt.Sprintf("a-%d", i)}); err != nil {
			t.Fatalf("build %d of a socket: %v", i, err)
		}
	}
	if _, err := a.Solve(ctx, &control.SolveRequest{Ref: "one-too-many"}); code(err) != codes.ResourceExhausted {
		t.Errorf("a socket's build past %d: %v", buildkitRefsPerOwner, err)
	}
	if _, err := b.Solve(ctx, &control.SolveRequest{Ref: "b-1"}); err != nil {
		t.Errorf("another socket's build: %v", err)
	}
	if _, err := control.NewControlClient(host.client(t)).Solve(ctx, &control.SolveRequest{Ref: "host-1"}); err != nil {
		t.Errorf("the host's build: %v", err)
	}
	if n := refs(); n != buildkitRefsPerOwner+2 {
		t.Errorf("%d build refs recorded, want %d", n, buildkitRefsPerOwner+2)
	}
}

// A delegated socket cannot take the ref of a build buildkitd already has,
// which the ref table does not hold: one another socket's Solve ran more
// than buildkitRefGrace ago, or one through the raw BuildKit bridge. Its
// Solve under that ref is refused, and so that build's progress (a finished
// build's whole log, replayed from the history) is not there for Status.
func TestADelegatedSocketCannotTakeARefBuildkitAlreadyHas(t *testing.T) {
	old := buildkitRefWait
	buildkitRefWait = 200 * time.Millisecond
	t.Cleanup(func() { buildkitRefWait = old })
	host := newProxyHarness(t)
	host.up.mu.Lock()
	// One ref a history filter takes as it is, and one it would not.
	unfilterable := `raw bridge, "build"==x`
	host.up.known = map[string]bool{"raw-bridge-build": true, unfilterable: true}
	host.up.mu.Unlock()
	a := control.NewControlClient(host.delegated(t, strings.Repeat("a", 64)).client(t))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	code := func(err error) codes.Code { st, _ := status.FromError(err); return st.Code() }

	for _, ref := range []string{"raw-bridge-build", unfilterable} {
		if _, err := a.Solve(ctx, &control.SolveRequest{Ref: ref}); code(err) != codes.AlreadyExists {
			t.Errorf("a Solve under the ref of a build buildkitd has (%q): %v, want AlreadyExists", ref, err)
		}
	}
	stream, err := a.Status(ctx, &control.StatusRequest{Ref: "raw-bridge-build"})
	if err == nil {
		_, err = stream.Recv()
	}
	if code(err) != codes.NotFound {
		t.Errorf("the progress of a build buildkitd has: %v, want NotFound", err)
	}
	if n, m := host.up.count(control.Control_Solve_FullMethodName), host.up.count(control.Control_Status_FullMethodName); n != 0 || m != 0 {
		t.Errorf("Solve reached buildkitd %d times and Status %d, want neither", n, m)
	}
	// A ref of its own is its own, and the match is the whole ref.
	for _, ref := range []string{"fresh", "raw-bridge", `raw bridge, "build"`} {
		if _, err := a.Solve(ctx, &control.SolveRequest{Ref: ref}); err != nil {
			t.Fatalf("a Solve under a ref buildkitd does not have (%q): %v", ref, err)
		}
	}
	stream, err = a.Status(ctx, &control.StatusRequest{Ref: "fresh"})
	if err == nil {
		_, err = stream.Recv()
	}
	if err != nil {
		t.Errorf("its own build's progress: %v", err)
	}
	host.up.mu.Lock()
	sent := slices.Clone(host.up.filters)
	host.up.mu.Unlock()
	want := [][]string{{"ref==raw-bridge-build"}, nil, {"ref==fresh"}, {"ref==raw-bridge"}, nil}
	if !slices.EqualFunc(sent, want, slices.Equal) {
		t.Errorf("the look-ups filtered the history by %q, want %q", sent, want)
	}
}

// A delegated build's history record goes like any other build's, by a
// history rm (and buildkitd's own age and count limits, which delete the same
// way): the look-up of its ref before its Solve names no ref to buildkitd. A
// Listen of a ref leaves the ref counted as listened to, and buildkitd then
// only marks its record deleted, keeping it and the blobs its lease holds
// until buildkitd restarts.
func TestADelegatedBuildsHistoryRecordCanBeDeleted(t *testing.T) {
	host := newProxyHarness(t)
	a := control.NewControlClient(host.delegated(t, strings.Repeat("a", 64)).client(t))
	hc := control.NewControlClient(host.client(t))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, ref := range []string{"k3xq9z0m4c2v8b1n6l5j7h0gq", `a ref, "quoted"`} {
		if _, err := a.Solve(ctx, &control.SolveRequest{Ref: ref}); err != nil {
			t.Fatal(err)
		}
		if _, err := hc.UpdateBuildHistory(ctx, &control.UpdateBuildHistoryRequest{Ref: ref, Delete: true}); err != nil {
			t.Fatal(err)
		}
		host.up.mu.Lock()
		kept, marked := host.up.known[ref], host.up.deleted[ref]
		_, listened := host.up.listening[ref]
		host.up.mu.Unlock()
		if kept || marked || listened {
			t.Errorf("after a history rm of the delegated build %q: its record kept %v, marked deleted %v, its ref counted as listened to %v",
				ref, kept, marked, listened)
		}
	}
}

// A ref the look-up filters the history by stands for itself in the filter
// syntax buildkitd parses (containerd's): it matches that ref and no other.
// One that would not is looked up in the whole history.
func TestBuildkitHistoryFilterMatchesTheWholeRef(t *testing.T) {
	field := func(ref string) filters.Adaptor {
		return filters.AdapterFunc(func(path []string) (string, bool) { return ref, len(path) == 1 && path[0] == "ref" })
	}
	for _, ref := range []string{"k3xq9z0m4c2v8b1n6l5j7h0gq", "-x", "_y", "A-b_9", strings.Repeat("z", buildkitMaxRef)} {
		if !buildkitFilterableRef(ref) {
			t.Errorf("%q is not filtered by", ref)
			continue
		}
		filter, err := filters.ParseAll("ref==" + ref)
		if err != nil {
			t.Errorf("the filter of %q: %v", ref, err)
			continue
		}
		if !filter.Match(field(ref)) || filter.Match(field(ref+"z")) || filter.Match(field(ref[1:])) {
			t.Errorf("the filter of %q matches more or less than %q", ref, ref)
		}
	}
	for _, ref := range []string{"", "a,b", "a b", `"a"`, "a.b", "a==b", "a/b", "é"} {
		if buildkitFilterableRef(ref) {
			t.Errorf("%q is filtered by", ref)
		}
	}
}

// On a delegated socket a build is its own job's: another job's build's
// progress, frontend gateway and records, the machine's build history and
// the history's content are not there, while its own build, the cache and
// the workers are. The host's socket still reaches everything.
func TestGRPCProxyKeepsADelegatedSocketToItsOwnBuilds(t *testing.T) {
	old := buildkitRefWait
	buildkitRefWait = 300 * time.Millisecond
	t.Cleanup(func() { buildkitRefWait = old })
	host := newProxyHarness(t)
	a := host.delegated(t, strings.Repeat("a", 64)).client(t)
	b := host.delegated(t, strings.Repeat("b", 64)).client(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	code := func(err error) codes.Code { st, _ := status.FromError(err); return st.Code() }
	raw := func(cc *grpc.ClientConn, ctx context.Context, method string) error {
		in, out := []byte("q"), []byte(nil)
		return cc.Invoke(ctx, method, &in, &out, grpc.ForceCodec(buildkitTestCodec{}))
	}
	statusOf := func(cc *grpc.ClientConn, ref string) (string, error) {
		stream, err := control.NewControlClient(cc).Status(ctx, &control.StatusRequest{Ref: ref})
		if err != nil {
			return "", err
		}
		msg, err := stream.Recv()
		if err != nil {
			return "", err
		}
		return string(msg.GetLogs()[0].GetMsg()), nil
	}

	if _, err := control.NewControlClient(a).Solve(ctx, &control.SolveRequest{Ref: "build-of-a"}); err != nil {
		t.Fatal(err)
	}
	if got, err := statusOf(a, "build-of-a"); err != nil || got != "log of build-of-a" {
		t.Fatalf("its own build's progress: %q %v", got, err)
	}
	for _, ref := range []string{"build-of-a", "build-of-nobody"} {
		if _, err := statusOf(b, ref); code(err) != codes.NotFound {
			t.Errorf("another job's progress of %s: %v, want NotFound", ref, err)
		}
	}
	if n := host.up.count(control.Control_Status_FullMethodName); n != 1 {
		t.Errorf("Status reached buildkitd %d times, want once (its own)", n)
	}
	if _, err := control.NewControlClient(b).Solve(ctx, &control.SolveRequest{Ref: "build-of-a"}); code(err) != codes.AlreadyExists {
		t.Errorf("a solve under another job's build ref: %v", err)
	}
	gateway := buildkitGatewayService + "Ping"
	if err := raw(a, metadata.AppendToOutgoingContext(ctx, buildkitBuildIDHeader, "build-of-a"), gateway); err != nil {
		t.Errorf("its own build's frontend gateway: %v", err)
	}
	for _, md := range [][]string{{buildkitBuildIDHeader, "build-of-a"}, {}} {
		if err := raw(b, metadata.AppendToOutgoingContext(ctx, md...), gateway); code(err) != codes.NotFound {
			t.Errorf("another job's frontend gateway (%v): %v, want NotFound", md, err)
		}
	}
	if n := host.up.count(gateway); n != 1 {
		t.Errorf("the gateway reached buildkitd %d times, want once (its own)", n)
	}
	for _, method := range []string{control.Control_ListenBuildHistory_FullMethodName, control.Control_UpdateBuildHistory_FullMethodName,
		"/containerd.services.content.v1.Content/Info", "/containerd.services.content.v1.Content/Read",
		"/opentelemetry.proto.collector.trace.v1.TraceService/Export", "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo"} {
		// (The proxy's own Solve looks a delegated socket's ref up in the
		// history; the client's call is what must not get there.)
		before := host.up.count(method)
		if err := raw(b, ctx, method); code(err) != codes.PermissionDenied {
			t.Errorf("%s on a delegated socket: %v, want PermissionDenied", method, err)
		}
		if host.up.count(method) != before {
			t.Errorf("%s reached buildkitd from a delegated socket", method)
		}
	}
	for _, method := range []string{control.Control_ListWorkers_FullMethodName, control.Control_Info_FullMethodName, control.Control_DiskUsage_FullMethodName} {
		if err := raw(b, ctx, method); err != nil {
			t.Errorf("%s on a delegated socket: %v", method, err)
		}
	}
	// The host's socket is the machine's.
	hc := host.client(t)
	if err := raw(hc, ctx, control.Control_ListenBuildHistory_FullMethodName); err != nil {
		t.Errorf("the host's build history: %v", err)
	}
	if got, err := statusOf(hc, "build-of-a"); err != nil || got != "log of build-of-a" {
		t.Errorf("the host's view of a job's build: %q %v", got, err)
	}
}

// A build through an untrusted container's Docker socket keeps its
// `RUN --mount=type=cache` directories in a namespace of the untrusted
// builds' own, whichever call carries the frontend (the control Solve of a
// plain client, the gateway Solve buildx makes); a trusted owner's builds and
// the host's share BuildKit's own.
func TestAnUntrustedSocketsBuildsKeepTheirCacheMountsApart(t *testing.T) {
	host := newProxyHarness(t)
	trusted, untrusted, readonly, gone := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64)
	host.engine.cachePolicy = policyLoader{path: filepath.Join(t.TempDir(), "absent.json")}
	host.engine.containers = map[string]*dockerContainer{
		trusted:   {dockerRecord: dockerRecord{ID: trusted, Cache: &cachePlan{Scope: "default", TrustFrom: trustFromLabel}}},
		untrusted: {dockerRecord: dockerRecord{ID: untrusted, Cache: &cachePlan{Scope: "default", ReadOnly: true, Trust: trustUntrusted, TrustFrom: trustFromLabel}}},
		readonly:  {dockerRecord: dockerRecord{ID: readonly, Cache: &cachePlan{Scope: "default", ReadOnly: true, Trust: trustReadOnly, TrustFrom: trustFromLabel}}},
	}
	for viewer, want := range map[string]string{"": "", trusted: "", untrusted: untrustedBuildCaches, readonly: untrustedBuildCaches, gone: untrustedBuildCaches} {
		if got := host.engine.buildCacheNamespace(viewer); got != want {
			t.Errorf("namespace of %.4q: %q, want %q", viewer, got, want)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	solved := func() (control, gateway map[string]string) {
		host.up.mu.Lock()
		defer host.up.mu.Unlock()
		if host.up.solve != nil {
			control = host.up.solve.FrontendAttrs
		}
		if host.up.gateway != nil {
			gateway = host.up.gateway.FrontendOpt
		}
		host.up.solve, host.up.gateway = nil, nil
		return control, gateway
	}
	build := func(cc *grpc.ClientConn, ref string, attrs map[string]string) (map[string]string, map[string]string) {
		t.Helper()
		if _, err := control.NewControlClient(cc).Solve(ctx, &control.SolveRequest{Ref: ref, Frontend: "dockerfile.v0", FrontendAttrs: attrs}); err != nil {
			t.Fatal(err)
		}
		gctx := metadata.AppendToOutgoingContext(ctx, buildkitBuildIDHeader, ref)
		if _, err := gwpb.NewLLBBridgeClient(cc).Solve(gctx, &gwpb.SolveRequest{Frontend: "dockerfile.v0", FrontendOpt: attrs}); err != nil {
			t.Fatal(err)
		}
		return solved()
	}
	for name, cc := range map[string]*grpc.ClientConn{"host": host.client(t), "trusted": host.delegated(t, trusted).client(t)} {
		c, g := build(cc, "ref-"+name, map[string]string{"filename": "Dockerfile"})
		if _, set := c[buildCacheMountNS]; set || len(c) != 1 {
			t.Errorf("%s control solve: %v", name, c)
		}
		if _, set := g[buildCacheMountNS]; set || len(g) != 1 {
			t.Errorf("%s gateway solve: %v", name, g)
		}
	}
	sockets := map[string]*proxyHarness{}
	for name, viewer := range map[string]string{"untrusted": untrusted, "readonly": readonly, "gone": gone} {
		sockets[name] = host.delegated(t, viewer)
		cc := sockets[name].client(t)
		c, g := build(cc, "ref-"+name, map[string]string{"filename": "Dockerfile"})
		if c[buildCacheMountNS] != untrustedBuildCaches || c["filename"] != "Dockerfile" {
			t.Errorf("%s control solve: %v", name, c)
		}
		if g[buildCacheMountNS] != untrustedBuildCaches || g["filename"] != "Dockerfile" {
			t.Errorf("%s gateway solve: %v", name, g)
		}
		// A namespace the build names itself stays inside the untrusted one.
		c, g = build(cc, "ref2-"+name, map[string]string{buildCacheMountNS: "mine"})
		if want := untrustedBuildCaches + "-mine"; c[buildCacheMountNS] != want || g[buildCacheMountNS] != want {
			t.Errorf("%s with its own namespace: control %v gateway %v", name, c, g)
		}
	}
	// LLB the client wrote has no frontend to tell: it is passed as it is.
	cc := sockets["untrusted"].client(t)
	if _, err := control.NewControlClient(cc).Solve(ctx, &control.SolveRequest{Ref: "raw-llb"}); err != nil {
		t.Fatal(err)
	}
	if c, _ := solved(); len(c) != 0 {
		t.Errorf("a solve without a frontend got attributes: %v", c)
	}
}

// Build refs count against their owner (requestOwner), a header family's as
// a delegated socket's; jobs together hold at most buildkitJobRefs, and the
// machine's own requests have their share outside the jobs'. Each refusal
// names the limit it met.
func TestBuildRefsAreSharedOutByOwnerAndBoundedOnTheEngine(t *testing.T) {
	refused := func(err error, message string) {
		t.Helper()
		if st, _ := status.FromError(err); st.Code() != codes.ResourceExhausted || st.Message() != message {
			t.Fatalf("claim past a limit: %v, want ResourceExhausted %q", err, message)
		}
	}
	var b dockerBuildRefs
	claim := func(owner string, n int) {
		t.Helper()
		for range n {
			if _, err := b.claim(engineID(), "", owner); err != nil {
				t.Fatalf("build of %q: %v", owner, err)
			}
		}
	}
	claim("family job-c", buildkitRefsPerOwner)
	_, err := b.claim("one-too-many", "", "family job-c")
	refused(err, "this job has 256 builds running or ended in the last minute, the most one job may have; start the next once one has ended")

	for i := 0; len(b.refs) < buildkitJobRefs; i++ {
		claim(fmt.Sprintf("viewer filler-%d", i/buildkitRefsPerOwner), 1)
	}
	_, err = b.claim("past-the-jobs", "", "family late")
	refused(err, "jobs hold 8192 builds running or ended in the last minute, the most the engine keeps for them; start the next once one has ended")
	// The machine's own builds are not the jobs': its share is all there.
	claim("", buildkitRefsMachineShare)
	_, err = b.claim("one-too-many", "", "")
	refused(err, "the machine's own requests (no job's socket or family) have 2048 builds running or ended in the last minute, "+
		"the most they may have; start the next once one has ended")
	if len(b.refs) != buildkitRefsLimit {
		t.Fatalf("%d refs held, want the engine's %d", len(b.refs), buildkitRefsLimit)
	}

	for ref, held := range b.refs {
		if held.owner != "" {
			b.forget(ref, "")
			break
		}
	}
	if _, err := b.claim("past-the-jobs", "", "family late"); err != nil {
		t.Fatalf("a build once one was forgotten: %v", err)
	}
}

// A build counts as running from its claim until its release, once however
// often the release is called, and a claim refused counts nothing: the
// Mac's restart-if-idle reads it (/micropod/metrics "builds").
func TestBuildRefsCountTheBuildsThatRun(t *testing.T) {
	var b dockerBuildRefs
	first, err := b.claim("build-1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := b.claim("build-2", "viewer a", "viewer a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.claim("build-2", "viewer b", "viewer b"); err == nil {
		t.Fatal("another socket's ref was claimed")
	}
	if got := b.runningBuilds(); got != 2 {
		t.Fatalf("%d builds running, want 2", got)
	}
	first()
	first()
	if got := b.runningBuilds(); got != 1 {
		t.Fatalf("%d builds running after one ended (its release called twice), want 1", got)
	}
	second()
	if got := b.runningBuilds(); got != 0 {
		t.Fatalf("%d builds running after both ended, want 0", got)
	}
}

// A Solve on the machine's socket that names a family (X-Micropod-Family)
// counts against that family, as a delegated socket's does against its
// owner: its 257th build in a minute is refused, while the machine's own
// and another family's are not.
func TestAHeaderFamilysBuildRefsAreBounded(t *testing.T) {
	oldKey := imageScopeSecretPath
	imageScopeSecretPath = t.TempDir() + "/image-scope.key" // a header family's image names are keyed by it
	t.Cleanup(func() { imageScopeSecretPath = oldKey })
	host := newProxyHarness(t)
	familyClient := func(family string) control.ControlClient {
		t.Helper()
		conn, _ := host.upgrade(t, "/grpc", http.Header{familyHeader: {family}})
		if conn == nil {
			t.Fatal("upgrade refused")
		}
		used := false
		cc, err := grpc.NewClient("passthrough:///docker", grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
				if used {
					return nil, errors.New("the hijacked connection is gone")
				}
				used = true
				return conn, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cc.Close() })
		return control.NewControlClient(cc)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := familyClient("job-c")
	for i := range buildkitRefsPerOwner {
		if _, err := c.Solve(ctx, &control.SolveRequest{Ref: fmt.Sprintf("c-%d", i)}); err != nil {
			t.Fatalf("build %d of the family: %v", i, err)
		}
	}
	if _, err := c.Solve(ctx, &control.SolveRequest{Ref: "one-too-many"}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("the family's build past %d: %v", buildkitRefsPerOwner, err)
	}
	if _, err := familyClient("job-d").Solve(ctx, &control.SolveRequest{Ref: "d-1"}); err != nil {
		t.Fatalf("another family's build: %v", err)
	}
	if _, err := control.NewControlClient(host.client(t)).Solve(ctx, &control.SolveRequest{Ref: "host-1"}); err != nil {
		t.Fatalf("the machine's own build: %v", err)
	}
	host.engine.builds.mu.Lock()
	held := maps.Clone(host.engine.builds.held)
	host.engine.builds.mu.Unlock()
	if held["family job-c"] != buildkitRefsPerOwner || held["family job-d"] != 1 || held[""] != 1 {
		t.Fatalf("refs held by owner: %v", held)
	}
}

// BuildKit sessions carry host file sync, secrets, SSH agents, and registry
// credentials. A delegated socket must only solve against sessions it opened
// itself, and must not hijack or reuse the host's or another job's active or
// closed session UUIDs (#198).
func TestBuildkitSessionOwnershipAcrossDelegatedSockets(t *testing.T) {
	oldWait := buildkitRefWait
	buildkitRefWait = 50 * time.Millisecond
	t.Cleanup(func() { buildkitRefWait = oldWait })

	host := newProxyHarness(t)
	sessionReady := make(chan string, 4)
	host.up.onSession = func(ss grpc.ServerStream) error {
		md, _ := metadata.FromIncomingContext(ss.Context())
		if uuids := md.Get("x-docker-expose-session-uuid"); len(uuids) > 0 {
			sessionReady <- uuids[0]
		}
		<-ss.Context().Done()
		return ss.Context().Err()
	}

	jobA := host.delegated(t, strings.Repeat("a", 64))
	jobB := host.delegated(t, strings.Repeat("b", 64))

	// 1. Conflicting session headers are refused up front.
	if conn, resp := jobA.upgrade(t, "/session", http.Header{
		"X-Docker-Expose-Session-Uuid": {"sess-1"},
		"X-Buildkit-Session-Id":        {"sess-2"},
	}); conn != nil || resp == nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("conflicting session headers: conn=%v resp=%v, want 400", conn, resp)
	}

	// 2. Host opens a session; neither jobA nor jobB can claim or solve with it.
	hostConn, hostResp := host.upgrade(t, "/session", http.Header{
		"X-Docker-Expose-Session-Uuid": {"host-sess-1"},
	})
	if hostConn == nil || hostResp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("host /session failed: conn=%v resp=%v", hostConn, hostResp)
	}
	defer hostConn.Close()
	<-sessionReady

	if conn, resp := jobA.upgrade(t, "/session", http.Header{
		"X-Docker-Expose-Session-Uuid": {"host-sess-1"},
	}); conn != nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("delegated hijack of host /session: conn=%v resp=%v, want 403", conn, resp)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	clientA := control.NewControlClient(jobA.client(t))
	clientB := control.NewControlClient(jobB.client(t))

	beforeSolves := host.up.count(control.Control_Solve_FullMethodName)
	if _, err := clientA.Solve(ctx, &control.SolveRequest{Ref: "ref-hijack-host", Session: "host-sess-1"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("jobA solve with host session: got %v, want PermissionDenied", err)
	}
	if _, err := clientA.Solve(ctx, &control.SolveRequest{
		Ref:           "ref-hijack-host-fa",
		FrontendAttrs: map[string]string{"session": "host-sess-1"},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("jobA solve with host session in frontend attrs: got %v, want PermissionDenied", err)
	}
	if host.up.count(control.Control_Solve_FullMethodName) != beforeSolves {
		t.Fatal("refused cross-caller Solve reached upstream buildkitd")
	}

	// Control.Session over /grpc must also enforce ownership.
	hijackCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("x-docker-expose-session-uuid", "host-sess-1"))
	if stream, err := clientA.Session(hijackCtx); err == nil {
		if _, recvErr := stream.Recv(); status.Code(recvErr) != codes.AlreadyExists {
			t.Fatalf("jobA Control.Session hijack of host session: got %v, want AlreadyExists", recvErr)
		}
	} else if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("jobA Control.Session hijack of host session: got %v, want AlreadyExists", err)
	}

	// 3. jobA opens its own session; jobA can Solve with it, jobB cannot.
	connA, respA := jobA.upgrade(t, "/session", http.Header{
		"X-Docker-Expose-Session-Uuid": {"joba-sess-1"},
	})
	if connA == nil || respA.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("jobA /session failed: conn=%v resp=%v", connA, respA)
	}
	<-sessionReady

	if _, err := clientA.Solve(ctx, &control.SolveRequest{Ref: "ref-a-ok", Session: "joba-sess-1"}); err != nil {
		t.Fatalf("jobA solve with own session failed: %v", err)
	}
	if _, err := clientB.Solve(ctx, &control.SolveRequest{Ref: "ref-b-steal-a", Session: "joba-sess-1"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("jobB solve with jobA session: got %v, want PermissionDenied", err)
	}
	if conn, resp := jobB.upgrade(t, "/session", http.Header{
		"X-Docker-Expose-Session-Uuid": {"joba-sess-1"},
	}); conn != nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("jobB hijack of jobA /session: conn=%v resp=%v, want 403", conn, resp)
	}

	// 4. Closing jobA's session releases it; stale Solve referencing it fails closed.
	connA.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		host.engine.sessions.mu.Lock()
		_, stillHeld := host.engine.sessions.sessions["joba-sess-1"]
		host.engine.sessions.mu.Unlock()
		if !stillHeld {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := clientA.Solve(ctx, &control.SolveRequest{Ref: "ref-a-stale", Session: "joba-sess-1"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("jobA solve after session closed: got %v, want PermissionDenied", err)
	}
}
