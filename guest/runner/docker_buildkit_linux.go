package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/containerd/api/types"
	control "github.com/moby/buildkit/api/services/control"
	gwpb "github.com/moby/buildkit/frontend/gateway/pb"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	_ "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// net/http may have read the first HTTP/2 frame along with the upgrade headers.
type buildkitClientConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c buildkitClientConn) Read(b []byte) (int, error) { return c.reader.Read(b) }

func (s *dockerEngine) dockerBuildkitUpgrade(w http.ResponseWriter, r *http.Request, path string) error {
	if s.buildkitSocket == "" {
		return fail(http.StatusServiceUnavailable, "BuildKit is unavailable")
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "h2c") ||
		!httpguts.HeaderValuesContainsToken(r.Header.Values("Connection"), "upgrade") {
		return fail(http.StatusBadRequest, "BuildKit requires an h2c connection upgrade")
	}
	if path == "session" {
		sessionID, err := extractBuildkitSessionID(r.Header)
		if err != nil {
			return fail(http.StatusBadRequest, err.Error())
		}
		if sessionID == "" {
			return fail(http.StatusBadRequest, "missing BuildKit session ID")
		}
		release, err := s.sessions.claim(sessionID, viewerOf(r.Context()), requestOwner(r.Context()))
		if err != nil {
			switch status.Code(err) {
			case codes.InvalidArgument:
				return fail(http.StatusBadRequest, status.Convert(err).Message())
			case codes.ResourceExhausted:
				return fail(http.StatusTooManyRequests, status.Convert(err).Message())
			default:
				return fail(http.StatusForbidden, status.Convert(err).Message())
			}
		}
		defer release()
	}
	cc, err := s.dialBuildkit()
	if err != nil {
		return err
	}
	defer cc.Close()
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return err
	}
	defer conn.Close()
	// The HTTP server's request timeout must not cut off a long build.
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil
	}
	if _, err := rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n"); err != nil || rw.Flush() != nil {
		return nil
	}
	stop := context.AfterFunc(r.Context(), func() { conn.Close() })
	defer stop()
	client := buildkitClientConn{conn, rw.Reader}
	bk := control.NewControlClient(cc)
	if path == "session" {
		serveDockerBuildSession(r, client, bk)
	} else {
		s.serveDockerBuildControl(r.Context(), client, bk, cc)
	}
	return nil
}

// dialBuildkit is a client of the machine's buildkitd, through the engine's
// BuildKit socket (which starts buildkitd on first use).
func (s *dockerEngine) dialBuildkit() (*grpc.ClientConn, error) {
	return grpc.NewClient("unix://"+s.buildkitSocket, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(buildkitMaxMessage), grpc.MaxCallSendMsgSize(buildkitMaxMessage)))
}

// serveBuildkitConn serves BuildKit's control API on conn, an HTTP/2
// connection its client opened with prior knowledge, as /grpc serves the
// upgraded one: whose the builds are, and what of the machine's BuildKit they
// reach, follow ctx's caller (serveDockerBuildControl). A buildx builder
// container's `buildctl dial-stdio` (docker_standin_linux.go) and a classic
// POST /build (docker_build_classic_linux.go) come in here, so every way into
// BuildKit keeps one set of rules.
func (s *dockerEngine) serveBuildkitConn(ctx context.Context, conn net.Conn) error {
	if s.buildkitSocket == "" {
		return fail(http.StatusServiceUnavailable, "BuildKit is unavailable")
	}
	cc, err := s.dialBuildkit()
	if err != nil {
		return err
	}
	defer cc.Close()
	s.serveDockerBuildControl(ctx, conn, control.NewControlClient(cc), cc)
	return nil
}

// Docker hands its Buildx control client an HTTP/2 connection. Pass streaming
// RPCs, status trailers, and frontend gateway calls through to the local worker.
// Only Solve needs the embedded Docker exporter's name translated.
//
// There is one buildkitd for the machine, and its API takes no caller: any
// client can list every build (ListenBuildHistory), read a record's build
// args, exporter response and logs (the record and its blobs through the
// content service), stream an active build's output (Status), drive its
// frontend gateway (LLBBridge, by build ID) or delete and pin records. On a
// delegated socket (viewerOf(ctx) set) a build is its own job's: Solve
// records whose each build is (dockerBuildRefs) and takes no ref buildkitd
// already has (knownToBuildkit), Status and the frontend
// gateway reach only a build of the same socket's, the cache (DiskUsage,
// Prune), the workers, Info, a session and the health check stay the
// machine's, and anything else (the history, the content and trace
// services, reflection) is refused.
func (s *dockerEngine) serveDockerBuildControl(ctx context.Context, conn net.Conn, bk control.ControlClient, cc grpc.ClientConnInterface) {
	proxy, closeProxy := buildkitPassthrough(s.buildkitSocket)
	defer closeProxy()
	viewer := viewerOf(ctx)
	owner := requestOwner(ctx)
	cacheNS := s.buildCacheNamespace(viewer)
	solver := grpc.NewServer(grpc.MaxRecvMsgSize(buildkitMaxMessage), grpc.MaxSendMsgSize(buildkitMaxMessage))
	control.RegisterControlServer(solver, dockerBuildSolver{backend: bk, node: s.node, viewer: viewer, owner: owner,
		builds: &s.builds, sessions: &s.sessions, cacheNS: cacheNS, scope: s.imageScopeOf(ctx), onImageChange: s.imageLock.noteChange})
	if cacheNS != "" {
		gwpb.RegisterLLBBridgeServer(solver, dockerBuildGateway{backend: gwpb.NewLLBBridgeClient(cc), cacheNS: cacheNS})
	}
	defer solver.Stop()
	refuse := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		if method, _ := grpc.MethodFromServerStream(stream); strings.HasPrefix(method, buildkitGatewayService) {
			return status.Error(codes.NotFound, "no such build on this Docker socket")
		}
		return status.Error(codes.PermissionDenied, "this BuildKit call is unavailable on a container's Docker socket: the machine's builds are not its own")
	}))
	defer refuse.Stop()
	serveError := func(w http.ResponseWriter, req *http.Request, err error) {
		errServer := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, _ grpc.ServerStream) error {
			return err
		}))
		defer errServer.Stop()
		errServer.ServeHTTP(w, req)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		method := req.URL.Path
		switch {
		case method == control.Control_Solve_FullMethodName:
			solver.ServeHTTP(w, req)
		case method == control.Control_Session_FullMethodName:
			sessionID, err := extractBuildkitSessionID(req.Header)
			if err != nil {
				serveError(w, req, status.Error(codes.InvalidArgument, err.Error()))
				return
			}
			if viewer != "" && sessionID == "" {
				serveError(w, req, status.Error(codes.InvalidArgument, "a BuildKit session on a container's Docker socket needs its own session ID"))
				return
			}
			if sessionID != "" {
				release, err := s.sessions.claim(sessionID, viewer, owner)
				if err != nil {
					serveError(w, req, err)
					return
				}
				defer release()
			}
			proxy.ServeHTTP(w, req)
		case viewer == "":
			proxy.ServeHTTP(w, req)
		case method == control.Control_Status_FullMethodName:
			solver.ServeHTTP(w, req)
		case strings.HasPrefix(method, buildkitGatewayService):
			// The gateway client may call before its Solve has arrived.
			if s.builds.owns(req.Context(), req.Header.Get(buildkitBuildIDHeader), viewer, buildkitRefWait) {
				if cacheNS != "" && method == gwpb.LLBBridge_Solve_FullMethodName {
					solver.ServeHTTP(w, req) // dockerBuildGateway names its cache mounts
				} else {
					proxy.ServeHTTP(w, req)
				}
			} else {
				refuse.ServeHTTP(w, req)
			}
		case delegatedBuildkitCall(method):
			proxy.ServeHTTP(w, req)
		default:
			refuse.ServeHTTP(w, req)
		}
	})
	server := &http2.Server{IdleTimeout: time.Minute}
	server.ServeConn(conn, &http2.ServeConnOpts{Context: ctx, Handler: handler})
}

// buildkitPassthrough forwards a gRPC call to the buildkitd at socket as it
// is (its headers, messages and trailers), over an HTTP/2 connection of its
// own, which the returned func drops.
func buildkitPassthrough(socket string) (*httputil.ReverseProxy, func()) {
	transport := &http2.Transport{AllowHTTP: true, DialTLSContext: func(ctx context.Context, _, _ string, _ *tls.Config) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	return &httputil.ReverseProxy{Transport: transport, FlushInterval: -1, Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = "http", "localhost", "localhost"
	}, ModifyResponse: grpcTrailersOnlyAsTrailers}, transport.CloseIdleConnections
}

// grpcTrailersOnlyAsTrailers passes on the status of a call that ends before
// it answers anything as trailers. buildkitd (grpc-go) ends such a call, an
// error or a stream of no messages, with gRPC's Trailers-Only response: one
// HEADERS frame that ends the stream, whose grpc-status, grpc-message,
// grpc-status-details-bin and metadata stand where headers otherwise do.
// ReverseProxy relays those as the response's headers and arms a flush that
// can send them before the handler returns (FlushInterval -1 flushes at
// once, on a timer's goroutine); sent that way, they are headers of a stream
// that then ends without trailers, and the client gets "server closed the
// stream without sending trailers" (Internal) in place of BuildKit's own
// status and error details. As trailers they reach the client whether or not
// the headers went first, as grpc-go's ServeHTTP sends a status.
func grpcTrailersOnlyAsTrailers(res *http.Response) error {
	if res.Header.Get("Grpc-Status") == "" {
		return nil // gRPC sends grpc-status in the headers only in Trailers-Only
	}
	header := http.Header{}
	for key, values := range res.Header {
		if key == "Content-Type" {
			header[key] = values
		} else {
			header[http.TrailerPrefix+key] = values
		}
	}
	res.Header = header
	return nil
}

// buildkitGatewayService is the frontend gateway's service, whose calls name
// their build by buildkitBuildIDHeader (BuildKit's client/buildid).
const (
	buildkitGatewayService = "/moby.buildkit.v1.frontend.LLBBridge/"
	buildkitBuildIDHeader  = "buildkit-controlapi-buildid"
)

// buildkitRefWait is how long a delegated socket's Status or gateway call
// waits for the Solve of its build to arrive (a client starts both at once);
// a build that is not the socket's own is refused after it. A variable for
// tests.
var buildkitRefWait = 10 * time.Second

// buildkitRefGrace is how long whose a build is stays known once its Solve
// has returned, for a client's trailing Status of it.
const buildkitRefGrace = time.Minute

// What a socket can make the engine keep is bounded: a delegated socket's
// build refs are at most buildkitMaxRef bytes (BuildKit's own are 25
// characters), and dockerBuildRefs holds the builds that run or ended less
// than buildkitRefGrace ago, at most buildkitRefsPerOwner of them for each
// owner (requestOwner: a delegated socket's owner, a family a request on the
// machine's socket names) and buildkitJobRefs for all of them together. The
// machine's own requests have buildkitRefsMachineShare outside the jobs', so
// jobs that fill theirs leave the Mac's own builds theirs; the engine keeps
// buildkitRefsLimit at most. A ref is a few hundred bytes.
const (
	buildkitMaxRef           = 64
	buildkitRefsPerOwner     = 256
	buildkitJobRefs          = 8192
	buildkitRefsMachineShare = 2048
	buildkitRefsLimit        = buildkitJobRefs + buildkitRefsMachineShare
)

// buildkitRefShare is how many refs owner may hold.
func buildkitRefShare(owner string) int {
	if owner == "" {
		return buildkitRefsMachineShare
	}
	return buildkitRefsPerOwner
}

// delegatedBuildkitCall reports whether a delegated socket passes method
// through as it is: the machine's cache, workers and version, and the health
// check. Control.Session is handled explicitly with per-viewer session ID
// ownership tracking.
func delegatedBuildkitCall(method string) bool {
	switch method {
	case control.Control_DiskUsage_FullMethodName, control.Control_Prune_FullMethodName,
		control.Control_ListWorkers_FullMethodName, control.Control_Info_FullMethodName:
		return true
	}
	return strings.HasPrefix(method, "/grpc.health.v1.Health/")
}

const (
	buildkitMaxSessionID       = 128
	buildkitSessionsPerOwner   = 128
	buildkitSessionsTotalLimit = 4096
)

// extractBuildkitSessionID reads the BuildKit session UUID from HTTP/2 or
// HTTP/1.1 upgrade headers and rejects conflicting dual headers so a caller
// cannot present one ID to the proxy and another to buildkitd.
func extractBuildkitSessionID(h http.Header) (string, error) {
	uuid := strings.TrimSpace(h.Get("X-Docker-Expose-Session-Uuid"))
	alt := strings.TrimSpace(h.Get("X-Buildkit-Session-Id"))
	if uuid != "" && alt != "" && uuid != alt {
		return "", errors.New("conflicting BuildKit session ID headers")
	}
	if uuid != "" {
		return uuid, nil
	}
	return alt, nil
}

// dockerBuildSessions records which caller (viewer: "" for the host socket, or
// a delegated socket's owner) owns each active BuildKit session UUID. A
// delegated socket cannot claim an active session belonging to another caller
// or pass another caller's (or an expired/unclaimed) session ID to Solve.
type dockerBuildSessions struct {
	mu       sync.Mutex
	sessions map[string]*dockerBuildSession
	held     map[string]int
	claimed  chan struct{}
}

type dockerBuildSession struct {
	viewer string
	owner  string
	refs   int
}

func (s *dockerBuildSessions) claim(id, viewer, owner string) (func(), error) {
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "missing BuildKit session ID")
	}
	if viewer != "" && len(id) > buildkitMaxSessionID {
		return nil, status.Errorf(codes.InvalidArgument, "a BuildKit session ID on a container's Docker socket is at most %d bytes", buildkitMaxSessionID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, taken := s.sessions[id]; taken {
		if existing.viewer != viewer {
			return nil, status.Error(codes.AlreadyExists, "the BuildKit session is another caller's")
		}
		existing.refs++
	} else {
		if owner != "" && s.held[owner] >= buildkitSessionsPerOwner {
			return nil, status.Errorf(codes.ResourceExhausted, "this job has %d active BuildKit sessions, the most one job may hold", s.held[owner])
		}
		if len(s.sessions) >= buildkitSessionsTotalLimit {
			return nil, status.Errorf(codes.ResourceExhausted, "engine has %d active BuildKit sessions", len(s.sessions))
		}
		if s.sessions == nil {
			s.sessions = map[string]*dockerBuildSession{}
		}
		if s.held == nil {
			s.held = map[string]int{}
		}
		s.sessions[id] = &dockerBuildSession{viewer: viewer, owner: owner, refs: 1}
		s.held[owner]++
		if s.claimed != nil {
			close(s.claimed)
			s.claimed = nil
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			cur, ok := s.sessions[id]
			if !ok || cur.viewer != viewer {
				return
			}
			cur.refs--
			if cur.refs <= 0 {
				delete(s.sessions, id)
				if s.held[cur.owner]--; s.held[cur.owner] <= 0 {
					delete(s.held, cur.owner)
				}
			}
		})
	}, nil
}

// owns reports whether session id is currently held by viewer, waiting up to
// wait when no caller has registered id yet (Buildx opens /session and calls
// Solve concurrently). Fails closed when held by another caller or unclaimed.
func (s *dockerBuildSessions) owns(ctx context.Context, id, viewer string, wait time.Duration) bool {
	if id == "" {
		return true
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		s.mu.Lock()
		if cur, ok := s.sessions[id]; ok {
			s.mu.Unlock()
			return cur.viewer == viewer
		}
		if s.claimed == nil {
			s.claimed = make(chan struct{})
		}
		claimed := s.claimed
		s.mu.Unlock()
		select {
		case <-claimed:
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// dockerBuildRefs records whose each build solved through the Docker socket
// proxy is (its Solve ref: BuildKit's job ID, the gateway's build ID): the
// host's socket ("") or a delegated socket's owner, which alone may follow
// it; and whom it counts against (requestOwner).
type dockerBuildRefs struct {
	mu   sync.Mutex
	refs map[string]dockerBuildRef
	// held counts each owner's refs.
	held map[string]int
	// claimed is closed and dropped when a build is recorded, for waiters.
	claimed chan struct{}
	// running counts the Solves that run now (claimed, not yet released):
	// /micropod/metrics "builds", which the Mac reads before a restart it
	// would otherwise make while a build runs with no container to show.
	running int
}

type dockerBuildRef struct{ viewer, owner string }

// claim records ref as viewer's build, counted against owner (requestOwner),
// for as long as its Solve runs (and buildkitRefGrace after: call the
// returned release when it returns). It refuses a ref that is another
// socket's build, and one past owner's share or the engine's limit.
func (b *dockerBuildRefs) claim(ref, viewer, owner string) (release func(), err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	held, taken := b.refs[ref]
	if taken && held.viewer != viewer {
		return nil, status.Error(codes.AlreadyExists, "the build ref is another build's")
	}
	if !taken {
		if n := b.held[owner]; n >= buildkitRefShare(owner) {
			if owner == "" {
				return nil, status.Errorf(codes.ResourceExhausted, "the machine's own requests (no job's socket or family) have %d builds "+
					"running or ended in the last minute, the most they may have; start the next once one has ended", n)
			}
			return nil, status.Errorf(codes.ResourceExhausted, "this job has %d builds running or ended in the last minute, "+
				"the most one job may have; start the next once one has ended", n)
		}
		if jobs := len(b.refs) - b.held[""]; owner != "" && jobs >= buildkitJobRefs {
			return nil, status.Errorf(codes.ResourceExhausted, "jobs hold %d builds running or ended in the last minute, "+
				"the most the engine keeps for them; start the next once one has ended", jobs)
		}
		if b.refs == nil {
			b.refs = map[string]dockerBuildRef{}
		}
		if b.held == nil {
			b.held = map[string]int{}
		}
		b.refs[ref] = dockerBuildRef{viewer: viewer, owner: owner}
		b.held[owner]++
		if b.claimed != nil {
			close(b.claimed)
			b.claimed = nil
		}
	}
	b.running++
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			b.running--
			b.mu.Unlock()
			time.AfterFunc(buildkitRefGrace, func() { b.forget(ref, viewer) })
		})
	}, nil
}

// runningBuilds is how many Solves run now.
func (b *dockerBuildRefs) runningBuilds() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running
}

// forget drops ref, when it is still viewer's build.
func (b *dockerBuildRefs) forget(ref, viewer string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	held, known := b.refs[ref]
	if !known || held.viewer != viewer {
		return
	}
	delete(b.refs, ref)
	if b.held[held.owner]--; b.held[held.owner] <= 0 {
		delete(b.held, held.owner)
	}
}

// owns reports whether ref is viewer's build, waiting up to wait for its
// Solve to arrive when it is no socket's yet.
func (b *dockerBuildRefs) owns(ctx context.Context, ref, viewer string, wait time.Duration) bool {
	if ref == "" {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		b.mu.Lock()
		held, known := b.refs[ref]
		if known {
			b.mu.Unlock()
			return held.viewer == viewer
		}
		if b.claimed == nil {
			b.claimed = make(chan struct{})
		}
		claimed := b.claimed
		b.mu.Unlock()
		select {
		case <-claimed:
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

type dockerBuildSolver struct {
	control.UnimplementedControlServer
	backend control.ControlClient
	node    node
	// viewer is the delegated socket's owner ("" for the host's socket),
	// owner whom its builds count against (requestOwner), and builds whose
	// each build is.
	viewer, owner string
	builds        *dockerBuildRefs
	sessions      *dockerBuildSessions
	// cacheNS: see buildCacheNamespace; "" leaves the request as it is.
	cacheNS string
	// scope is whose image names the build's image exporters write
	// (scopeBuildExports).
	scope         imageScope
	onImageChange func()
}

// untrustedBuildCaches is the BuildKit cache-mount namespace of every build
// made through an untrusted container's Docker socket.
const untrustedBuildCaches = "micropod-untrusted"

// buildCacheNamespace is the namespace a build through viewer's delegated
// socket keeps its `RUN --mount=type=cache` directories in: "" (BuildKit's
// own, shared with the host's builds) for the host and for a trusted owner,
// untrustedBuildCaches for an owner that only reads the shared caches or
// that is gone. BuildKit keys a cache mount by its id alone, so without a
// namespace an untrusted job's build could fill the directory a trusted
// build's `--mount=type=cache,id=...` reads next, which is the write into a
// shared store that the copy-on-write cache views exist to refuse. Untrusted
// builds share one namespace with each other and stay warm between jobs.
//
// The Dockerfile frontend applies it (its BUILDKIT_CACHE_MOUNT_NS build
// argument), so it covers Dockerfile builds, the ones a Docker client makes.
// A client that sends BuildKit its own LLB, or a Dockerfile that names its
// own frontend image, chooses its cache mount ids itself.
func (s *dockerEngine) buildCacheNamespace(viewer string) string {
	if viewer == "" {
		return ""
	}
	pol := s.cachePolicy.get()
	s.mu.Lock()
	defer s.mu.Unlock()
	if owner := s.containers[viewer]; owner != nil && !owner.cacheReadOnly(pol) {
		return ""
	}
	return untrustedBuildCaches
}

// buildCacheMountNS is the frontend attribute the Dockerfile frontend reads
// its cache-mount namespace from.
const buildCacheMountNS = "build-arg:BUILDKIT_CACHE_MOUNT_NS"

// namespaceBuildCaches puts a frontend request's cache mounts in ns, keeping
// a namespace the build named itself inside it. A request without a frontend
// (LLB the client wrote) has no attributes to read.
func namespaceBuildCaches(ns, frontend string, attrs *map[string]string) {
	if ns == "" || frontend == "" {
		return
	}
	if *attrs == nil {
		*attrs = map[string]string{}
	}
	if own := (*attrs)[buildCacheMountNS]; own != "" {
		ns += "-" + own
	}
	(*attrs)[buildCacheMountNS] = ns
}

// dockerBuildGateway serves the one frontend gateway call that starts a
// frontend, for a build on an untrusted container's socket: buildx runs its
// Dockerfile builds through it (the control Solve carries no frontend), so
// this is where the cache-mount namespace goes in. Every other gateway call
// passes through untouched (serveDockerBuildControl).
type dockerBuildGateway struct {
	gwpb.UnimplementedLLBBridgeServer
	backend gwpb.LLBBridgeClient
	cacheNS string
}

func (g dockerBuildGateway) Solve(ctx context.Context, req *gwpb.SolveRequest) (*gwpb.SolveResponse, error) {
	namespaceBuildCaches(g.cacheNS, req.Frontend, &req.FrontendOpt)
	md, _ := metadata.FromIncomingContext(ctx)
	var header, trailer metadata.MD
	result, err := g.backend.Solve(metadata.NewOutgoingContext(ctx, buildkitMetadata(md)), req, grpc.Header(&header), grpc.Trailer(&trailer))
	_ = grpc.SetHeader(ctx, buildkitMetadata(header))
	grpc.SetTrailer(ctx, buildkitMetadata(trailer))
	return result, err
}

// Status streams a build's progress; on a delegated socket only its own
// build's (serveDockerBuildControl).
func (s dockerBuildSolver) Status(req *control.StatusRequest, stream grpc.ServerStreamingServer[control.StatusResponse]) error {
	ctx := stream.Context()
	if s.viewer != "" && !s.builds.owns(ctx, req.GetRef(), s.viewer, buildkitRefWait) {
		return status.Error(codes.NotFound, "no such build on this Docker socket")
	}
	md, _ := metadata.FromIncomingContext(ctx)
	up, err := s.backend.Status(metadata.NewOutgoingContext(ctx, buildkitMetadata(md)), req)
	if err != nil {
		return err
	}
	if header, err := up.Header(); err == nil {
		_ = stream.SetHeader(buildkitMetadata(header))
	}
	for {
		msg, err := up.Recv()
		if errors.Is(err, io.EOF) {
			stream.SetTrailer(buildkitMetadata(up.Trailer()))
			return nil
		}
		if err != nil {
			return err
		}
		if err := stream.Send(msg); err != nil {
			return err
		}
	}
}

func dockerImageExporter(kind *string, attrs *map[string]string) ([]string, error) {
	if *kind != "moby" {
		return nil, nil
	}
	*kind = "image"
	if *attrs == nil {
		*attrs = make(map[string]string)
	}
	(*attrs)["unpack"] = "true"
	if _, set := (*attrs)["dangling-name-prefix"]; !set {
		(*attrs)["dangling-name-prefix"] = "moby-dangling"
	}
	// BuildKit v0.34 uses this spelling for OptKeyDanglingEmptyOnly.
	(*attrs)["danging-name-empty-only"] = "true"
	// CRI and Docker address the canonical containerd image record. Leaving
	// "repo:tag" in the store publishes an image that tag-based inspect cannot open.
	names := (*attrs)["name"]
	tags := make([]string, 0)
	for _, raw := range strings.Split(names, ",") {
		if raw == "" {
			continue
		}
		tag, err := destinationImageTag(raw, "")
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid build image tag %q", raw)
		}
		if !slices.Contains(tags, tag.String()) {
			tags = append(tags, tag.String())
		}
	}
	(*attrs)["name"] = strings.Join(tags, ",")
	if store, err := strconv.ParseBool((*attrs)["store"]); err == nil && !store {
		return nil, nil
	}
	return tags, nil
}

// The grpc client supplies transport metadata for the upstream connection.
func buildkitMetadata(md metadata.MD) metadata.MD {
	out := md.Copy()
	for key := range out {
		if strings.HasPrefix(key, ":") || strings.HasPrefix(key, "grpc-") ||
			key == "content-type" || key == "user-agent" || key == "te" {
			delete(out, key)
		}
	}
	return out
}

func (s dockerBuildSolver) Solve(ctx context.Context, req *control.SolveRequest) (*control.SolveResponse, error) {
	ref := req.GetRef()
	if s.builds != nil && s.viewer != "" {
		if ref == "" {
			return nil, status.Error(codes.InvalidArgument, "a build on a container's Docker socket needs its own ref")
		}
		if len(ref) > buildkitMaxRef {
			return nil, status.Errorf(codes.InvalidArgument, "a build ref on a container's Docker socket is at most %d bytes", buildkitMaxRef)
		}
	}
	if s.sessions != nil && s.viewer != "" {
		if sessionID := req.GetSession(); sessionID != "" && !s.sessions.owns(ctx, sessionID, s.viewer, buildkitRefWait) {
			return nil, status.Error(codes.PermissionDenied, "the BuildKit session is not this Docker socket's")
		}
		if faSession := req.GetFrontendAttrs()["session"]; faSession != "" && !s.sessions.owns(ctx, faSession, s.viewer, buildkitRefWait) {
			return nil, status.Error(codes.PermissionDenied, "the BuildKit session is not this Docker socket's")
		}
	}
	// A buildx docker-container builder's images stay in its builder
	// (docker_standin_linux.go).
	if viaBuilderStandIn(ctx) {
		keepImagesInBuilder(req)
	}
	// What the proxy refuses, it refuses before it records the build, so a
	// refused Solve holds no ref: every claimed one reaches buildkitd.
	if s.scope.family() {
		if err := refuseFamilySolve(req); err != nil {
			return nil, err
		}
	}
	tags, err := dockerImageExporter(&req.ExporterDeprecated, &req.ExporterAttrsDeprecated)
	if err != nil {
		return nil, err
	}
	if len(req.Exporters) > 0 {
		tags = nil
	}
	namespaceBuildCaches(s.cacheNS, req.Frontend, &req.FrontendAttrs)
	for _, exporter := range req.Exporters {
		if exporter != nil {
			current, err := dockerImageExporter(&exporter.Type, &exporter.Attrs)
			if err != nil {
				return nil, err
			}
			if len(req.Exporters) == 1 {
				tags = current
			}
		}
	}
	// A job family's build names its images with its own names
	// (docker_image_scope_linux.go).
	platform := req.FrontendAttrs["platform"]
	local := platform == "" || platform == runtime.GOOS+"/"+runtime.GOARCH
	if tags, err = s.scopeBuildExports(ctx, req, tags, local); err != nil {
		return nil, err
	}
	if s.builds != nil && ref != "" {
		if s.viewer != "" {
			known, err := s.knownToBuildkit(ctx, ref)
			if err != nil {
				return nil, status.Errorf(codes.Unavailable, "look the build ref up in BuildKit: %v", err)
			}
			if known {
				return nil, status.Error(codes.AlreadyExists, "the build ref is another build's")
			}
		}
		release, err := s.builds.claim(ref, s.viewer, s.owner)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	md, _ := metadata.FromIncomingContext(ctx)
	var header, trailer metadata.MD
	activeBuildClients.Add(1)
	defer func() {
		activeBuildClients.Add(-1)
		noteBuildCacheChanged()
	}()
	result, err := s.backend.Solve(metadata.NewOutgoingContext(ctx, buildkitMetadata(md)), req,
		grpc.Header(&header), grpc.Trailer(&trailer))
	_ = grpc.SetHeader(ctx, buildkitMetadata(header))
	grpc.SetTrailer(ctx, buildkitMetadata(trailer))
	if err == nil && s.scope.family() {
		s.scope.publicExporterResponse(result.GetExporterResponse())
	}
	// A successful native single-platform load is immediately usable by the next
	// Docker request, including when the same tag previously named another image.
	if err == nil && local && tags != nil {
		if err := s.finishLocalLoad(ctx, tags, result.GetExporterResponse()); err != nil {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
	}
	// A load for another platform (linux/amd64 alone or beside linux/arm64)
	// is unpacked and named so it runs (image_unpack_linux.go), before the
	// sync below makes it durable.
	if err == nil && !local && !buildIsNative(platform) && tags != nil {
		if err := s.finishEmulatedLoad(ctx, tags, result.GetExporterResponse()); err != nil {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
	}
	// What the build stored (an image, its unpacked layers, BuildKit's cache
	// records) is on the disk before its Solve answers
	// (image_durability_linux.go).
	if err == nil {
		noteBuildCacheChanged()
		if s.onImageChange != nil {
			s.onImageChange()
		}
		if err := imageSync.Sync(); err != nil {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
	}
	return result, err
}

// knownToBuildkit reports whether buildkitd has a build of ref, running or
// in its history. The ref table forgets a build buildkitRefGrace after its
// Solve, and never records one through the raw BuildKit bridge
// (serveBuildKit), while buildkitd's Status of a ref replays that build's
// whole log from its history; so a delegated socket that learned such a ref
// may not take it.
//
// The look-up names no ref to buildkitd (BuildHistoryRequest.Ref). Its
// Listen of a ref counts a listener of it and leaves the ref's count, at
// zero, once that listener is gone; a record whose ref has a count is only
// marked deleted, never removed, by a history rm or by buildkitd's own age
// and count limits, and nothing later removes it (a Listen of a deleted ref
// is refused), so the record and the blobs its lease holds stayed until
// buildkitd restarted, for every delegated build (BuildKit v0.26 and v0.34,
// solver/llbsolver/history: Queue.Listen and Queue.delete). The look-up
// lists the history instead: filtered to ref when the filter syntax takes it
// as it is (buildkitFilterableRef), which only narrows what is sent, since
// buildkitd sends every running build whatever the filter; the match is the
// ref itself. What this cannot see is a record buildkitd has marked deleted
// but kept because another client's Listen of its ref holds it: the history
// hides it, while its Status still replays its log.
func (s dockerBuildSolver) knownToBuildkit(ctx context.Context, ref string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req := &control.BuildHistoryRequest{EarlyExit: true}
	if buildkitFilterableRef(ref) {
		req.Filter = []string{"ref==" + ref}
	}
	records, err := s.backend.ListenBuildHistory(ctx, req)
	if err != nil {
		return false, err
	}
	for {
		event, err := records.Recv()
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if event.GetRecord().GetRef() == ref {
			return true, nil
		}
	}
}

// buildkitFilterableRef reports whether ref can stand unquoted as the value
// of a history filter (ref==<ref>): BuildKit's own refs (25 characters of
// [a-z0-9]) can. Another is looked up in the whole history.
func buildkitFilterableRef(ref string) bool {
	if ref == "" {
		return false
	}
	for _, r := range ref {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func (s dockerBuildSolver) finishLocalLoad(ctx context.Context, tags []string, response map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	id := response["containerimage.config.digest"]
	if !fullDockerImageID(id) {
		raw, err := base64.StdEncoding.DecodeString(response["containerimage.descriptor"])
		if err != nil {
			return err
		}
		if len(raw) == 0 {
			return nil
		}
		var desc ocispec.Descriptor
		if err := json.Unmarshal(raw, &desc); err != nil {
			return err
		}
		if !fullDockerImageID(desc.Digest.String()) || response["containerimage.digest"] != desc.Digest.String() {
			return errors.New("BuildKit result descriptor and manifest digest differ")
		}
		switch desc.MediaType {
		case ocispec.MediaTypeImageManifest, "application/vnd.docker.distribution.manifest.v2+json":
			id, err = s.node.manifestConfigID(imageMetadataContext(ctx), &types.Descriptor{
				MediaType: desc.MediaType, Size: desc.Size, Digest: desc.Digest.String(),
			})
		case ocispec.MediaTypeImageIndex, "application/vnd.docker.distribution.manifest.list.v2+json":
			// A provenance attestation adds a second manifest. The index's
			// runnable manifest names the config. CRI's config-ID record is no
			// answer here: builds of one config with different provenance
			// publish different indexes, and that one record targets whichever
			// index CRI indexed last (nativeIndexConfigID). The tag wait below
			// still confirms that CRI runs this config for every tag.
			id, err = s.node.nativeIndexConfigID(imageMetadataContext(ctx), &types.Descriptor{
				MediaType: desc.MediaType, Size: desc.Size, Digest: desc.Digest.String(),
			})
			if err != nil || id != "" {
				break
			}
			// The runnable manifest is not here: CRI records the config it
			// selected for the local platform on this index.
			err = waitForDockerImageIndex(ctx, func(visible context.Context) (bool, error) {
				record, err := s.node.dockerConfigRecordForTarget(imageMetadataContext(visible), desc.Digest.String())
				if record != nil && (record.GetTarget().GetMediaType() != desc.MediaType || record.GetTarget().GetSize() != desc.Size) {
					return false, errors.New("published index and local image descriptor differ")
				}
				id = record.GetName()
				return id != "", err
			})
		default:
			return nil
		}
		if err != nil {
			return err
		}
		// Older clients consume the config ID. The containerd-aware Buildx
		// driver selects the manifest digest. Both must resolve locally.
		response["containerimage.config.digest"] = id
	}
	if len(tags) == 0 {
		return s.node.waitForDockerImageTag(ctx, "", id)
	}
	for _, tag := range tags {
		if err := s.node.waitForDockerImageTag(ctx, tag, id); err != nil {
			return err
		}
	}
	return nil
}

// The session HTTP/2 connection runs in the reverse direction. BuildKit calls
// the client to read the context and deliver local exports over Control.Session.
func serveDockerBuildSession(r *http.Request, client net.Conn, bk control.ControlClient) {
	md := metadata.MD{}
	for key, values := range r.Header {
		key = strings.ToLower(key)
		if strings.HasPrefix(key, "x-docker-expose-session-") || strings.HasPrefix(key, "x-buildkit-session-") {
			md[key] = values
		}
	}
	ctx, cancel := context.WithCancel(metadata.NewOutgoingContext(r.Context(), md))
	defer cancel()
	stream, err := bk.Session(ctx)
	if err != nil {
		return
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			buf := make([]byte, 32<<10)
			n, readErr := client.Read(buf)
			if n > 0 {
				if err := stream.Send(&control.BytesMessage{Data: buf[:n]}); err != nil {
					cancel()
					return
				}
			}
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) || stream.CloseSend() != nil {
					cancel()
				}
				return
			}
		}
	}()
	for {
		msg, err := stream.Recv()
		if err != nil {
			break
		}
		if _, err := client.Write(msg.Data); err != nil {
			break
		}
	}
	cancel()
	client.Close()
	<-finished
}
