package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/platforms"
	"github.com/distribution/reference"
	control "github.com/moby/buildkit/api/services/control"
	"golang.org/x/net/http2"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// POST /build: the classic builder's API.
//
// A Docker client without buildx, or with DOCKER_BUILDKIT=0, and compose's
// classic build send the build context as a tar in the request body and read
// a stream of JSON messages back. The machine's BuildKit builds it, as moby
// does: the body is the build's context, offered to buildkitd through the
// build's own session (BuildKit's upload service, the
// http://buildkit-session/<id> context the Dockerfile frontend fetches and
// unpacks), and the image is named and loaded as a buildx build through the
// Docker socket names and loads it (the moby exporter).
//
// The engine is the BuildKit client here, and it reaches BuildKit the way
// every client does: through the proxy of the request's socket
// (serveBuildkitConn), so the build is the caller's own (a delegated socket
// sees only its builds, its cache mounts are in its family's namespace, its
// image names are its family's), exactly as a buildx build on the same socket.
//
// The session-based classic build of older CLIs (version=2, with the CLI's
// own BuildKit) is refused: a current CLI builds through buildx instead.

// classicBuildPlan is what a POST /build asks BuildKit for.
type classicBuildPlan struct {
	attrs        map[string]string
	tags         []string
	cacheImports []*control.CacheOptionsEntry
	// remote is the context's URL (a git repository or an HTTP tar or
	// Dockerfile); "" for a tar in the body.
	remote string
	quiet  bool
}

// classicBuildRequest reads the classic builder's query parameters.
// Resource limits, rm and forcerm, isolation and cgroupparent are the
// classic builder's own containers' and mean nothing to BuildKit.
func classicBuildRequest(q url.Values) (*classicBuildPlan, error) {
	if q.Get("version") == "2" {
		return nil, fail(http.StatusBadRequest, "this engine does not serve the classic API's BuildKit session builds (version=2): "+
			"build with buildx (docker buildx build), which this engine serves, or with DOCKER_BUILDKIT=0")
	}
	p := &classicBuildPlan{attrs: map[string]string{}, quiet: truth(q.Get("q"))}
	p.attrs["filename"] = "Dockerfile"
	if f := q.Get("dockerfile"); f != "" {
		if path.IsAbs(f) || strings.HasPrefix(path.Clean(f), "../") || path.Clean(f) == ".." {
			return nil, fail(http.StatusBadRequest, "the Dockerfile must be inside the build context: "+strconv.Quote(f))
		}
		p.attrs["filename"] = f
	}
	for _, t := range q["t"] {
		if t == "" {
			continue
		}
		if _, err := reference.ParseNormalizedNamed(t); err != nil {
			return nil, fail(http.StatusBadRequest, "invalid tag "+strconv.Quote(t)+": "+err.Error())
		}
		p.tags = append(p.tags, t)
	}
	if t := q.Get("target"); t != "" {
		p.attrs["target"] = t
	}
	if raw := q.Get("buildargs"); raw != "" {
		var args map[string]*string
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return nil, fail(http.StatusBadRequest, "invalid buildargs: "+err.Error())
		}
		for k, v := range args {
			if v != nil {
				p.attrs["build-arg:"+k] = *v
			}
		}
	}
	if raw := q.Get("labels"); raw != "" {
		var labels map[string]string
		if err := json.Unmarshal([]byte(raw), &labels); err != nil {
			return nil, fail(http.StatusBadRequest, "invalid labels: "+err.Error())
		}
		for k, v := range labels {
			p.attrs["label:"+k] = v
		}
	}
	if truth(q.Get("nocache")) {
		p.attrs["no-cache"] = ""
	}
	if pull := q.Get("pull"); pull != "" && pull != "0" && pull != "false" {
		p.attrs["image-resolve-mode"] = "pull"
	}
	if raw := q.Get("platform"); raw != "" {
		platform, err := requestedPlatform(raw)
		if err != nil {
			return nil, err
		}
		p.attrs["platform"] = platforms.Format(*platform)
	}
	if hosts := slices.DeleteFunc(slices.Clone(q["extrahosts"]), func(h string) bool { return h == "" }); len(hosts) > 0 {
		p.attrs["add-hosts"] = strings.Join(hosts, ",")
	}
	if raw := q.Get("shmsize"); raw != "" && raw != "0" {
		if _, err := strconv.ParseInt(raw, 10, 64); err != nil {
			return nil, fail(http.StatusBadRequest, "invalid shmsize")
		}
		p.attrs["shm-size"] = raw
	}
	switch mode := q.Get("networkmode"); mode {
	case "", "default", "bridge":
	case "none":
		p.attrs["force-network-mode"] = "none"
	case "host":
		return nil, fail(http.StatusBadRequest, "--network host is not available: every job's builds share this machine's network namespace, "+
			"and a build step on it would reach the other jobs and the machine itself; a build step has a network of its own")
	default:
		return nil, fail(http.StatusBadRequest, "--network "+mode+" is not available for a build: a build step has a network of its own")
	}
	if raw := q.Get("cachefrom"); raw != "" {
		var refs []string
		if err := json.Unmarshal([]byte(raw), &refs); err != nil {
			return nil, fail(http.StatusBadRequest, "invalid cachefrom: "+err.Error())
		}
		for _, ref := range refs {
			if ref != "" {
				p.cacheImports = append(p.cacheImports, &control.CacheOptionsEntry{Type: "registry", Attrs: map[string]string{"ref": ref}})
			}
		}
	}
	if truth(q.Get("squash")) {
		return nil, fail(http.StatusBadRequest, "--squash is not available: BuildKit builds this engine's images")
	}
	if raw := q.Get("outputs"); raw != "" && raw != "[]" && raw != "null" {
		return nil, fail(http.StatusBadRequest, "--output needs buildx (docker buildx build), which this engine serves")
	}
	switch remote := q.Get("remote"); {
	case remote == "":
	case strings.HasPrefix(remote, "https://"), strings.HasPrefix(remote, "http://"), strings.HasPrefix(remote, "git://"),
		strings.HasPrefix(remote, "git@"), strings.HasPrefix(remote, "github.com/"):
		p.remote = remote
	default:
		return nil, fail(http.StatusBadRequest, "unsupported build context "+strconv.Quote(remote))
	}
	return p, nil
}

func (s *dockerEngine) classicBuild(w http.ResponseWriter, r *http.Request) error {
	if s.buildkitSocket == "" {
		return fail(http.StatusServiceUnavailable, "BuildKit is unavailable on this machine")
	}
	plan, err := classicBuildRequest(r.URL.Query())
	if err != nil {
		return err
	}
	creds, err := classicBuildCredentials(r.Header.Get("X-Registry-Config"))
	if err != nil {
		return fail(http.StatusBadRequest, err.Error())
	}
	controller := http.NewResponseController(w)
	// The body is read by the build while it answers, and a build runs as
	// long as it takes: no server-wide deadline cuts it off.
	_ = controller.EnableFullDuplex()
	_ = controller.SetReadDeadline(time.Time{})
	_ = controller.SetWriteDeadline(time.Time{})
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	cc, closeClient, err := s.inProcessBuildkit(ctx)
	if err != nil {
		return err
	}
	defer closeClient()
	bk := control.NewControlClient(cc)
	upload := &classicUploads{}
	if plan.remote != "" {
		plan.attrs["context"] = plan.remote
	} else {
		plan.attrs["context"] = upload.add(r.Body)
	}
	sessionID := engineID()[:25]
	endSession, err := startClassicSession(ctx, bk, sessionID, upload, creds)
	if err != nil {
		return fail(http.StatusServiceUnavailable, "start the build's BuildKit session: "+err.Error())
	}
	defer endSession()

	out := &classicOutput{w: w, flush: controller.Flush, quiet: plan.quiet, vertices: map[string]*classicVertex{}}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = controller.Flush()
	ref := engineID()[:25]
	statusCtx, stopStatus := context.WithCancel(ctx)
	defer stopStatus()
	statusDone := make(chan struct{})
	go func() {
		defer close(statusDone)
		out.follow(statusCtx, bk, ref)
	}()
	exporter := &control.Exporter{Type: "moby", Attrs: map[string]string{"name": strings.Join(plan.tags, ",")}}
	res, err := bk.Solve(ctx, &control.SolveRequest{
		Ref: ref, Session: sessionID, Frontend: "dockerfile.v0", FrontendAttrs: plan.attrs,
		Exporters: []*control.Exporter{exporter}, Cache: &control.CacheOptions{Imports: plan.cacheImports},
	})
	// The progress ends with the build. A stream that goes on after it is cut
	// off, and its last message written, before the build's last messages:
	// nothing writes to w after them, or after this handler returns.
	select {
	case <-statusDone:
	case <-time.After(5 * time.Second):
		stopStatus()
		<-statusDone
	}
	if err != nil {
		out.fail(status.Convert(err).Message())
		return nil
	}
	noteBuildCacheChanged()
	s.imageLock.noteChange()
	out.finish(res.GetExporterResponse(), plan.tags)
	return nil
}

// inProcessBuildkit is a BuildKit client of the request's own socket proxy
// (serveBuildkitConn), over a socket pair: what the engine asks of BuildKit
// for a caller, it asks as that caller.
func (s *dockerEngine) inProcessBuildkit(ctx context.Context) (*grpc.ClientConn, func(), error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	ends := make([]net.Conn, 2)
	for i, fd := range fds {
		f := os.NewFile(uintptr(fd), "buildkit-client")
		ends[i], err = net.FileConn(f)
		f.Close()
		if err != nil {
			for _, c := range ends[:i] {
				c.Close()
			}
			if i == 0 {
				unix.Close(fds[1])
			}
			return nil, nil, err
		}
	}
	client, server := ends[0], ends[1]
	served := make(chan struct{})
	go func() {
		defer close(served)
		defer server.Close()
		_ = s.serveBuildkitConn(ctx, server)
	}()
	var dialed atomic.Bool
	cc, err := grpc.NewClient("passthrough:///micropod-engine", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			if dialed.Swap(true) {
				return nil, errors.New("the engine's BuildKit connection is gone")
			}
			return client, nil
		}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(buildkitMaxMessage), grpc.MaxCallSendMsgSize(buildkitMaxMessage)))
	if err != nil {
		client.Close()
		server.Close()
		<-served
		return nil, nil, err
	}
	return cc, func() {
		cc.Close()
		client.Close()
		<-served
	}, nil
}

// classicUploads are the bodies a classic build's session serves through
// BuildKit's upload service (moby.upload.v1.Upload/Pull), each once, by the
// id its http://buildkit-session/<id> URL names.
type classicUploads struct {
	mu     sync.Mutex
	bodies map[string]io.Reader
}

func (u *classicUploads) add(body io.Reader) string {
	id := engineID()[:25]
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.bodies == nil {
		u.bodies = map[string]io.Reader{}
	}
	u.bodies[id] = body
	return "http://buildkit-session/" + id
}

func (u *classicUploads) take(id string) io.Reader {
	u.mu.Lock()
	defer u.mu.Unlock()
	body := u.bodies[id]
	delete(u.bodies, id)
	return body
}

// classicUploadService is BuildKit's moby.upload.v1.Upload. Its
// BytesMessage (bytes data = 1) has the control API's BytesMessage's wire
// form, which the stream sends.
var classicUploadService = grpc.ServiceDesc{
	ServiceName: "moby.upload.v1.Upload",
	HandlerType: (*any)(nil),
	Streams: []grpc.StreamDesc{{StreamName: "Pull", ServerStreams: true, ClientStreams: true,
		Handler: func(srv any, stream grpc.ServerStream) error {
			md, _ := metadata.FromIncomingContext(stream.Context())
			var p string
			if v := md.Get("urlpath"); len(v) > 0 {
				p = v[0]
			}
			body := srv.(*classicUploads).take(path.Base(p))
			if body == nil {
				return status.Errorf(codes.NotFound, "no build context %s in this session", p)
			}
			buf := make([]byte, 1<<20)
			for {
				n, err := body.Read(buf)
				if n > 0 {
					if err := stream.SendMsg(&control.BytesMessage{Data: buf[:n]}); err != nil {
						return err
					}
				}
				if errors.Is(err, io.EOF) {
					return nil
				}
				if err != nil {
					return fmt.Errorf("read the build context: %w", err)
				}
			}
		}}},
}

// classicCredentials are a classic build's registry credentials (the
// X-Registry-Config header: base64 JSON of registry to auth config), by
// registry host.
type classicCredentials map[string]dockerRegistryAuth

func classicBuildCredentials(header string) (classicCredentials, error) {
	if header == "" {
		return nil, nil
	}
	var raw []byte
	var err error
	for _, enc := range []*base64.Encoding{base64.URLEncoding, base64.StdEncoding, base64.RawURLEncoding, base64.RawStdEncoding} {
		if raw, err = enc.DecodeString(header); err == nil {
			break
		}
	}
	if err != nil {
		return nil, errors.New("invalid X-Registry-Config")
	}
	var configs map[string]dockerRegistryAuth
	if err := json.Unmarshal(raw, &configs); err != nil {
		return nil, errors.New("invalid X-Registry-Config")
	}
	out := classicCredentials{}
	for key, auth := range configs {
		if auth.Username == "" && auth.Password == "" && auth.Auth != "" {
			if b, err := base64.StdEncoding.DecodeString(auth.Auth); err == nil {
				auth.Username, auth.Password, _ = strings.Cut(string(b), ":")
			}
		}
		out[classicRegistryHost(key)] = auth
	}
	return out, nil
}

// classicRegistryHost is the host a credential key or a BuildKit request
// names, Docker Hub's names as one.
func classicRegistryHost(key string) string {
	key = strings.ToLower(key)
	if _, rest, ok := strings.Cut(key, "://"); ok {
		key = rest
	}
	key, _, _ = strings.Cut(key, "/")
	switch key {
	case "registry-1.docker.io", "index.docker.io", "docker.io":
		return "index.docker.io"
	}
	return key
}

// lookup is what BuildKit's auth provider answers for host: an identity
// token as the secret with no user, else the user and password.
func (c classicCredentials) lookup(host string) (string, string) {
	auth, ok := c[classicRegistryHost(host)]
	if !ok {
		return "", ""
	}
	if auth.IdentityToken != "" {
		return "", auth.IdentityToken
	}
	return auth.Username, auth.Password
}

// BuildKit's moby.filesync.v1.Auth Credentials messages, by their
// descriptor: CredentialsRequest {string Host = 1}, CredentialsResponse
// {string Username = 1; string Secret = 2}.
var classicAuthRequest, classicAuthResponse = func() (protoreflect.MessageDescriptor, protoreflect.MessageDescriptor) {
	field := func(name string, number int32) *descriptorpb.FieldDescriptorProto {
		return &descriptorpb.FieldDescriptorProto{Name: proto.String(name), JsonName: proto.String(name), Number: proto.Int32(number),
			Type: descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(), Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()}
	}
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: proto.String("micropod/classic-build-auth.proto"), Package: proto.String("moby.filesync.v1"), Syntax: proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: proto.String("CredentialsRequest"), Field: []*descriptorpb.FieldDescriptorProto{field("Host", 1)}},
			{Name: proto.String("CredentialsResponse"), Field: []*descriptorpb.FieldDescriptorProto{field("Username", 1), field("Secret", 2)}},
		},
	}, new(protoregistry.Files))
	if err != nil {
		panic(err)
	}
	return file.Messages().Get(0), file.Messages().Get(1)
}()

var classicAuthService = grpc.ServiceDesc{
	ServiceName: "moby.filesync.v1.Auth",
	HandlerType: (*any)(nil),
	Methods: []grpc.MethodDesc{{MethodName: "Credentials",
		Handler: func(srv any, _ context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			in := dynamicpb.NewMessage(classicAuthRequest)
			if err := dec(in); err != nil {
				return nil, err
			}
			user, secret := srv.(classicCredentials).lookup(in.Get(classicAuthRequest.Fields().ByNumber(1)).String())
			out := dynamicpb.NewMessage(classicAuthResponse)
			out.Set(classicAuthResponse.Fields().ByNumber(1), protoreflect.ValueOfString(user))
			out.Set(classicAuthResponse.Fields().ByNumber(2), protoreflect.ValueOfString(secret))
			return out, nil
		}}},
}

// startClassicSession opens the build's BuildKit session as a client does
// (Control.Session, carrying an HTTP/2 connection on which the client serves
// gRPC to buildkitd): the build context's upload, the registry credentials,
// and the health check buildkitd keeps calling. end closes it.
func startClassicSession(ctx context.Context, bk control.ControlClient, id string, uploads *classicUploads, creds classicCredentials) (func(), error) {
	methods := []string{"/grpc.health.v1.Health/Check", "/moby.upload.v1.Upload/Pull", "/moby.filesync.v1.Auth/Credentials"}
	md := metadata.MD{
		"x-docker-expose-session-uuid":        {id},
		"x-docker-expose-session-name":        {"micropod-classic-build"},
		"x-docker-expose-session-sharedkey":   {id},
		"x-docker-expose-session-grpc-method": methods,
	}
	ctx, cancel := context.WithCancel(ctx)
	stream, err := bk.Session(metadata.NewOutgoingContext(ctx, md))
	if err != nil {
		cancel()
		return nil, err
	}
	srv := grpc.NewServer(grpc.MaxRecvMsgSize(buildkitMaxMessage), grpc.MaxSendMsgSize(buildkitMaxMessage))
	healthpb.RegisterHealthServer(srv, health.NewServer())
	srv.RegisterService(&classicUploadService, uploads)
	if creds == nil {
		creds = classicCredentials{}
	}
	srv.RegisterService(&classicAuthService, creds)
	conn := &classicSessionConn{stream: stream}
	served := make(chan struct{})
	go func() {
		defer close(served)
		(&http2.Server{}).ServeConn(conn, &http2.ServeConnOpts{Context: ctx, Handler: srv})
	}()
	return func() {
		_ = stream.CloseSend()
		cancel()
		srv.Stop()
		<-served
	}, nil
}

// classicSessionConn is the session's Control.Session stream as the
// connection it carries.
type classicSessionConn struct {
	stream control.Control_SessionClient
	rest   []byte
}

func (c *classicSessionConn) Read(p []byte) (int, error) {
	for len(c.rest) == 0 {
		msg, err := c.stream.Recv()
		if err != nil {
			return 0, err
		}
		c.rest = msg.GetData()
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

func (c *classicSessionConn) Write(p []byte) (int, error) {
	if err := c.stream.Send(&control.BytesMessage{Data: p}); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *classicSessionConn) Close() error                     { return c.stream.CloseSend() }
func (c *classicSessionConn) LocalAddr() net.Addr              { return classicSessionAddr{} }
func (c *classicSessionConn) RemoteAddr() net.Addr             { return classicSessionAddr{} }
func (c *classicSessionConn) SetDeadline(time.Time) error      { return nil }
func (c *classicSessionConn) SetReadDeadline(time.Time) error  { return nil }
func (c *classicSessionConn) SetWriteDeadline(time.Time) error { return nil }

type classicSessionAddr struct{}

func (classicSessionAddr) Network() string { return "buildkit-session" }
func (classicSessionAddr) String() string  { return "buildkit-session" }

// classicOutput writes a classic build's JSON message stream: BuildKit's
// progress as text lines ({"stream": ...}), then the image ID ({"aux":
// {"ID": ...}}) and the classic builder's last lines, or the error.
type classicOutput struct {
	mu       sync.Mutex
	w        io.Writer
	flush    func() error
	quiet    bool
	vertices map[string]*classicVertex
	next     int
}

type classicVertex struct {
	n            int
	started, end bool
}

func (o *classicOutput) message(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = o.w.Write(append(b, '\r', '\n'))
	_ = o.flush()
}

func (o *classicOutput) line(text string) {
	if !o.quiet {
		o.message(map[string]string{"stream": text})
	}
}

// follow writes the build's progress until it ends.
func (o *classicOutput) follow(ctx context.Context, bk control.ControlClient, ref string) {
	stream, err := bk.Status(ctx, &control.StatusRequest{Ref: ref})
	if err != nil {
		return
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			return
		}
		o.status(msg)
	}
}

func (o *classicOutput) vertex(digest string) *classicVertex {
	v := o.vertices[digest]
	if v == nil {
		o.next++
		v = &classicVertex{n: o.next}
		o.vertices[digest] = v
	}
	return v
}

func (o *classicOutput) status(msg *control.StatusResponse) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, vx := range msg.GetVertexes() {
		v := o.vertex(vx.GetDigest())
		if (vx.GetStarted() != nil || vx.GetCached()) && !v.started {
			v.started = true
			o.line(fmt.Sprintf("#%d %s\n", v.n, vx.GetName()))
		}
		switch {
		case vx.GetCached() && !v.end:
			v.end = true
			o.line(fmt.Sprintf("#%d CACHED\n", v.n))
		case vx.GetError() != "" && !v.end:
			v.end = true
			o.line(fmt.Sprintf("#%d ERROR: %s\n", v.n, vx.GetError()))
		case vx.GetCompleted() != nil && !v.end:
			v.end = true
			took := ""
			if vx.GetStarted() != nil {
				took = fmt.Sprintf(" %.1fs", vx.GetCompleted().AsTime().Sub(vx.GetStarted().AsTime()).Seconds())
			}
			o.line(fmt.Sprintf("#%d DONE%s\n", v.n, took))
		}
	}
	for _, l := range msg.GetLogs() {
		v := o.vertex(l.GetVertex())
		for _, text := range strings.SplitAfter(string(l.GetMsg()), "\n") {
			if strings.TrimSpace(text) == "" {
				continue
			}
			if !strings.HasSuffix(text, "\n") {
				text += "\n"
			}
			o.line(fmt.Sprintf("#%d %s", v.n, text))
		}
	}
	for _, warning := range msg.GetWarnings() {
		v := o.vertex(warning.GetVertex())
		o.line(fmt.Sprintf("#%d WARN: %s\n", v.n, warning.GetShort()))
	}
}

func (o *classicOutput) fail(message string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.message(map[string]any{"errorDetail": map[string]string{"message": message}, "error": message})
}

func (o *classicOutput) finish(response map[string]string, tags []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	id := response["containerimage.config.digest"]
	if id == "" {
		id = response["containerimage.digest"]
	}
	if id == "" {
		o.message(map[string]any{"errorDetail": map[string]string{"message": "BuildKit named no image"}, "error": "BuildKit named no image"})
		return
	}
	o.message(map[string]any{"aux": map[string]string{"ID": id}})
	if o.quiet {
		o.message(map[string]string{"stream": id + "\n"})
		return
	}
	o.line("Successfully built " + strings.TrimPrefix(id, "sha256:")[:min(12, len(strings.TrimPrefix(id, "sha256:")))] + "\n")
	for _, tag := range tags {
		if named, err := reference.ParseNormalizedNamed(tag); err == nil {
			tag = reference.FamiliarString(reference.TagNameOnly(named))
		}
		o.line("Successfully tagged " + tag + "\n")
	}
}
