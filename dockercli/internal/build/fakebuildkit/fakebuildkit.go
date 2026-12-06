// Package fakebuildkit is a stand-in for an engine's BuildKit, for tests
// only (the program never links it): the control API micropod-docker's
// build uses, served on the Docker socket's /grpc and /session upgrades as
// dockerd serves them, and a Solve that asks the build's session for what a
// Dockerfile frontend and BuildKit's exporters ask of it, so the client's
// side of each of those runs.
package fakebuildkit

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	controlapi "github.com/moby/buildkit/api/services/control"
	apitypes "github.com/moby/buildkit/api/types"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/auth"
	"github.com/moby/buildkit/session/filesync"
	"github.com/moby/buildkit/session/secrets"
	"github.com/moby/buildkit/session/sshforward"
	"github.com/moby/buildkit/solver/pb"
	"github.com/tonistiigi/fsutil"
	fstypes "github.com/tonistiigi/fsutil/types"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Server is the fake BuildKit.
type Server struct {
	controlapi.UnimplementedControlServer

	grpc *grpc.Server
	h2   *http2.Server
	sm   *session.Manager

	// SecretIDs are the secrets each Solve reads from the build's session
	// (as RUN --mount=type=secret,id=ID would), SSHIDs the agents it checks
	// the session forwards (RUN --mount=type=ssh,id=ID), Hosts the
	// registries it asks the session's logins for (a FROM's, a push's):
	// each when the session offers that service.
	SecretIDs, SSHIDs, Hosts []string
	// Probe, when set, runs in each Solve with the build's session: a
	// test's own requests of it.
	Probe func(ctx context.Context, caller session.Caller) error
	// Loaded, when set, is told the names an image export (moby, image)
	// stores, with the image's labels (the fake engine adds the image).
	Loaded func(names []string, labels map[string]string)

	mu     sync.Mutex
	solves []Solve
	done   map[string]chan struct{}
}

// Solve is what one build sent, and what its session answered.
type Solve struct {
	Frontend      string
	FrontendAttrs map[string]string
	Exporters     []string
	// Files are the paths each local (context, dockerfile, context:NAME)
	// sent; Errors what a local or a session request answered instead.
	Files   map[string][]string
	Secrets map[string]string
	Logins  map[string]string
	Errors  []string
}

// New returns a fake BuildKit.
func New() (*Server, error) {
	sm, err := session.NewManager()
	if err != nil {
		return nil, err
	}
	s := &Server{grpc: grpc.NewServer(), h2: &http2.Server{}, sm: sm, done: map[string]chan struct{}{}}
	controlapi.RegisterControlServer(s.grpc, s)
	return s, nil
}

// Solves are the builds served so far.
func (s *Server) Solves() []Solve {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Solve(nil), s.solves...)
}

// ServeGRPC answers POST /grpc: the connection, upgraded, carries the
// control API (as dockerd's router/grpc does).
func (s *Server) ServeGRPC(w http.ResponseWriter, r *http.Request) {
	hj, ok := w.(http.Hijacker)
	if !ok || r.Header.Get("Upgrade") != "h2c" {
		http.Error(w, "upgrade to h2c required", http.StatusBadRequest)
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\n" +
		"Connection: Upgrade\r\nUpgrade: h2c\r\n\r\n"))
	s.h2.ServeConn(conn, &http2.ServeConnOpts{Handler: s.grpc})
}

// ServeSession answers POST /session: the build's session, whose services
// (file sync, secrets, SSH agents, logins, exports) Solve calls.
func (s *Server) ServeSession(w http.ResponseWriter, r *http.Request) {
	if err := s.sm.HandleHTTPRequest(r.Context(), w, r); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}

// Close stops serving.
func (s *Server) Close() { s.grpc.Stop() }

func (s *Server) Info(context.Context, *controlapi.InfoRequest) (*controlapi.InfoResponse, error) {
	return &controlapi.InfoResponse{BuildkitVersion: &apitypes.BuildkitVersion{
		Package: "github.com/moby/buildkit", Version: "v0.26.3", Revision: "fake"}}, nil
}

func (s *Server) ListWorkers(context.Context, *controlapi.ListWorkersRequest) (*controlapi.ListWorkersResponse, error) {
	return &controlapi.ListWorkersResponse{Record: []*apitypes.WorkerRecord{{
		ID:        "fake",
		Labels:    map[string]string{"org.mobyproject.buildkit.worker.snapshotter": "overlayfs"},
		Platforms: []*pb.Platform{{OS: "linux", Architecture: "arm64"}},
	}}}, nil
}

func (s *Server) finished(ref string) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.done[ref]
	if !ok {
		ch = make(chan struct{})
		s.done[ref] = ch
	}
	return ch
}

// Status shows one step, and ends when the build does.
func (s *Server) Status(req *controlapi.StatusRequest, stream grpc.ServerStreamingServer[controlapi.StatusResponse]) error {
	now := timestamppb.New(time.Now())
	v := &controlapi.Vertex{Digest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(req.GetRef()))),
		Name: "[internal] fake build", Started: now, Completed: now}
	if err := stream.Send(&controlapi.StatusResponse{Vertexes: []*controlapi.Vertex{v}}); err != nil {
		return err
	}
	select {
	case <-s.finished(req.GetRef()):
	case <-stream.Context().Done():
	}
	return nil
}

func (s *Server) Solve(ctx context.Context, req *controlapi.SolveRequest) (*controlapi.SolveResponse, error) {
	defer close(s.finished(req.GetRef()))
	caller, err := s.sm.Get(ctx, req.GetSession(), false)
	if err != nil {
		return nil, err
	}
	seen := Solve{Frontend: req.GetFrontend(), FrontendAttrs: req.GetFrontendAttrs(), Files: map[string][]string{},
		Secrets: map[string]string{}, Logins: map[string]string{}}
	defer func() {
		s.mu.Lock()
		s.solves = append(s.solves, seen)
		s.mu.Unlock()
	}()
	attrs := req.GetFrontendAttrs()
	// The locals as the Dockerfile frontend asks for them (dockerui):
	// the Dockerfile and its ignore file, then the context and each named
	// local context whole (it applies .dockerignore itself).
	filename := attrs["filename"]
	if filename == "" {
		filename = "Dockerfile"
	}
	follow := []string{filename, filename + ".dockerignore"}
	if path.Base(filename) == "Dockerfile" {
		follow = append(follow, path.Join(path.Dir(filename), "dockerfile"))
	}
	locals := map[string][]string{"dockerfile": follow}
	if _, remote := attrs["context"]; !remote {
		locals["context"] = nil
	}
	for k, v := range attrs {
		if name, ok := strings.CutPrefix(v, "local:"); ok && strings.HasPrefix(k, "context:") {
			locals[name] = nil
		}
	}
	offers := func(service, method string) bool { return caller.Supports(session.MethodURL(service, method)) }
	if !offers(filesync.FileSync_ServiceDesc.ServiceName, "diffcopy") {
		locals = nil // a remote context, and no local Dockerfile
	}
	for name, follow := range locals {
		files, err := Sync(ctx, caller, name, follow, nil)
		if err != nil {
			seen.Errors = append(seen.Errors, name+": "+err.Error())
			continue
		}
		seen.Files[name] = files
	}
	for _, id := range s.SecretIDs {
		if !offers(secrets.Secrets_ServiceDesc.ServiceName, "GetSecret") {
			break
		}
		dt, err := secrets.GetSecret(ctx, caller, id)
		if err != nil {
			seen.Errors = append(seen.Errors, "secret "+id+": "+err.Error())
			continue
		}
		seen.Secrets[id] = string(dt)
	}
	for _, id := range s.SSHIDs {
		if !offers(sshforward.SSH_ServiceDesc.ServiceName, "CheckAgent") {
			break
		}
		if err := sshforward.CheckSSHID(ctx, caller, id); err != nil {
			seen.Errors = append(seen.Errors, "ssh "+id+": "+err.Error())
		}
	}
	for _, host := range s.Hosts {
		if !offers(auth.Auth_ServiceDesc.ServiceName, "Credentials") {
			break
		}
		res, err := auth.NewAuthClient(caller.Conn()).Credentials(ctx, &auth.CredentialsRequest{Host: host})
		if err != nil {
			seen.Errors = append(seen.Errors, "login "+host+": "+err.Error())
			continue
		}
		seen.Logins[host] = res.GetUsername()
	}
	if s.Probe != nil {
		if err := s.Probe(ctx, caller); err != nil {
			seen.Errors = append(seen.Errors, "probe: "+err.Error())
		}
	}
	resp := map[string]string{}
	for i, e := range req.GetExporters() {
		seen.Exporters = append(seen.Exporters, e.GetType())
		if name := e.GetAttrs()["name"]; name != "" && s.Loaded != nil && (e.GetType() == "moby" || e.GetType() == "image") {
			labels := map[string]string{}
			for k, v := range attrs {
				if l, ok := strings.CutPrefix(k, "label:"); ok {
					labels[l] = v
				}
			}
			s.Loaded(strings.Split(name, ","), labels)
		}
		if err := export(ctx, caller, i, e, resp); err != nil {
			seen.Errors = append(seen.Errors, "export "+e.GetType()+": "+err.Error())
			return nil, err
		}
	}
	return &controlapi.SolveResponse{ExporterResponse: resp}, nil
}

// export answers an exporter as BuildKit's does: a local or tar output
// travels back through the session, an image is named by digests.
func export(ctx context.Context, caller session.Caller, id int, e *controlapi.Exporter, resp map[string]string) error {
	switch e.GetType() {
	case "local":
		dir, err := os.MkdirTemp("", "fakebk")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if err := os.WriteFile(filepath.Join(dir, "built"), []byte("fake\n"), 0o644); err != nil {
			return err
		}
		out, err := fsutil.NewFS(dir)
		if err != nil {
			return err
		}
		return filesync.CopyToCaller(ctx, out, id, caller, func(int, bool) {})
	case "tar", "oci", "docker":
		w, err := filesync.CopyFileWriter(ctx, nil, id, caller)
		if err != nil {
			return err
		}
		tw := tar.NewWriter(w)
		data := []byte("fake\n")
		if err := tw.WriteHeader(&tar.Header{Name: "built", Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
		if err := tw.Close(); err != nil {
			return err
		}
		return w.Close()
	}
	sum := sha256.Sum256([]byte(e.GetType() + e.GetAttrs()["name"]))
	resp["containerimage.digest"] = fmt.Sprintf("sha256:%x", sum)
	resp["containerimage.config.digest"] = fmt.Sprintf("sha256:%x", sha256.Sum256(sum[:]))
	if name := e.GetAttrs()["name"]; name != "" {
		resp["image.name"] = name
	}
	return nil
}

// Sync is a file sync of the session's local name, as BuildKit's local
// source asks for it (follow: llb.FollowPaths; include: IncludePatterns):
// the paths the client sent.
func Sync(ctx context.Context, caller session.Caller, name string, follow, include []string) ([]string, error) {
	dir, err := os.MkdirTemp("", "fakebk")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err := filesync.FSSync(ctx, caller, filesync.FSSendRequestOpt{
		Name: name, FollowPaths: follow, IncludePatterns: include, DestDir: dir,
		// The client sends its files as root's (BuildKit runs as root);
		// received here, they are the test's.
		Filter: func(_ string, st *fstypes.Stat) bool {
			st.Uid, st.Gid = uint32(os.Getuid()), uint32(os.Getgid())
			return true
		},
	}); err != nil {
		return nil, err
	}
	var files []string
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	sort.Strings(files)
	return files, err
}
