package build

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/containerd/platforms"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/auth"
	"github.com/moby/buildkit/session/secrets/secretsprovider"
	"github.com/moby/buildkit/session/sshforward/sshprovider"
	"github.com/moby/buildkit/util/progress/progressui"
	"github.com/opencontainers/go-digest"
	"github.com/tonistiigi/fsutil"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
)

// BuildKit is a Builder on the engine's BuildKit, reached through the
// Docker socket's upgrades as buildx's docker driver reaches it.
type BuildKit struct {
	c *client.Client
}

// Connect returns the engine's BuildKit through dial.
func Connect(ctx context.Context, dial Dialer) (*BuildKit, error) {
	c, err := client.New(ctx, "",
		client.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return dial(ctx, "/grpc", "h2c", nil)
		}),
		client.WithSessionDialer(func(ctx context.Context, proto string, meta map[string][]string) (net.Conn, error) {
			return dial(ctx, "/session", proto, meta)
		}))
	if err != nil {
		return nil, err
	}
	return &BuildKit{c: c}, nil
}

// Close closes the connection.
func (b *BuildKit) Close() error { return b.c.Close() }

// Info is BuildKit's version and workers.
func (b *BuildKit) Info(ctx context.Context) (Info, error) {
	var out Info
	info, err := b.c.Info(ctx)
	if err != nil {
		return out, err
	}
	out.Version = info.BuildkitVersion.Version
	workers, err := b.c.ListWorkers(ctx)
	if err != nil {
		return out, err
	}
	for _, w := range workers {
		var plats []string
		for _, p := range w.Platforms {
			plats = append(plats, platforms.Format(p))
		}
		out.Workers = append(out.Workers, Worker{ID: w.ID, Platforms: plats, Labels: w.Labels})
	}
	return out, nil
}

// Solve runs req, showing its progress, and returns what it made.
func (b *BuildKit) Solve(ctx context.Context, req Request, progress Progress) (Result, error) {
	mounts := map[string]fsutil.FS{}
	if req.ContextDir != "" {
		fs, err := contextMount(req.ContextDir, req.Excludes)
		if err != nil {
			return Result{}, err
		}
		mounts["context"] = fs
	}
	if req.DockerfileDir != "" {
		fs, err := dockerfileMount(req.DockerfileDir, req.DockerfileName)
		if err != nil {
			return Result{}, err
		}
		mounts["dockerfile"] = fs
	}
	attrs := map[string]string{}
	for k, v := range req.FrontendAttrs {
		attrs[k] = v
	}
	if req.DockerfileName != "" {
		attrs["filename"] = req.DockerfileName
	}
	if req.RemoteContext != "" {
		attrs["context"] = req.RemoteContext
	}
	for name, value := range req.Contexts {
		if fi, err := os.Stat(value); err == nil && fi.IsDir() {
			// The frontend reads a named context's own .dockerignore
			// (dockerui namedcontext.go).
			excludes, err := Ignore(filepath.Join(value, ".dockerignore"))
			if err != nil {
				return Result{}, err
			}
			fs, err := contextMount(value, excludes)
			if err != nil {
				return Result{}, err
			}
			mounts["context:"+name] = fs
			attrs["context:"+name] = "local:context:" + name
			continue
		}
		attrs["context:"+name] = value
	}
	opt := client.SolveOpt{
		Frontend:            "dockerfile.v0",
		FrontendAttrs:       attrs,
		LocalMounts:         mounts,
		AllowedEntitlements: req.Entitlements,
	}
	for _, e := range req.Exports {
		entry := client.ExportEntry{Type: e.Type, Attrs: e.Attrs, OutputDir: e.Dir}
		if out := e.Output; out != nil {
			entry.Output = func(map[string]string) (io.WriteCloser, error) { return out, nil }
		}
		opt.Exports = append(opt.Exports, entry)
	}
	for _, c := range req.CacheImports {
		opt.CacheImports = append(opt.CacheImports, client.CacheOptionsEntry{Type: c.Type, Attrs: c.Attrs})
	}
	for _, c := range req.CacheExports {
		opt.CacheExports = append(opt.CacheExports, client.CacheOptionsEntry{Type: c.Type, Attrs: c.Attrs})
	}
	// What the build's session does shows in its progress as buildx shows
	// it ("[auth] sharing credentials for registry-1.docker.io").
	events := make(chan *client.SolveStatus, 16)
	if req.Auth != nil {
		opt.Session = append(opt.Session, &authProvider{lookup: req.Auth, events: events, shown: map[string]bool{}})
	}
	if len(req.Secrets) > 0 {
		var sources []secretsprovider.Source
		for _, s := range req.Secrets {
			sources = append(sources, secretsprovider.Source{ID: s.ID, FilePath: s.File, Env: s.Env})
		}
		store, err := secretsprovider.NewStore(sources)
		if err != nil {
			return Result{}, err
		}
		opt.Session = append(opt.Session, secretsprovider.NewSecretProvider(store))
	}
	if len(req.SSH) > 0 {
		var confs []sshprovider.AgentConfig
		for _, s := range req.SSH {
			confs = append(confs, sshprovider.AgentConfig{ID: s.ID, Paths: s.Paths})
		}
		agent, err := sshprovider.NewSSHAgentProvider(confs)
		if err != nil {
			return Result{}, err
		}
		opt.Session = append(opt.Session, agent)
	}
	mode := progressui.DisplayMode(progress.Mode)
	if mode == "" {
		mode = progressui.AutoMode
	}
	var opts []progressui.DisplayOpt
	if progress.Desc != "" {
		opts = append(opts, progressui.WithDesc(progress.Desc, progress.Console))
	}
	display, err := progressui.NewDisplay(progress.Out, mode, opts...)
	if err != nil {
		return Result{}, err
	}
	ch := make(chan *client.SolveStatus)
	shown := make(chan *client.SolveStatus)
	var resp *client.SolveResponse
	eg, ctx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		var err error
		resp, err = b.c.Solve(ctx, nil, opt, ch)
		return err
	})
	eg.Go(func() error {
		defer close(shown)
		for {
			select {
			case s, ok := <-ch:
				if !ok {
					return nil
				}
				shown <- s
			case s := <-events:
				shown <- s
			}
		}
	})
	eg.Go(func() error {
		_, err := display.UpdateFrom(context.WithoutCancel(ctx), shown)
		return err
	})
	if err := eg.Wait(); err != nil {
		return Result{}, err
	}
	res := Result{Metadata: resp.ExporterResponse}
	res.Digest = resp.ExporterResponse["containerimage.digest"]
	// As buildx names the image: its config digest, unless an export
	// prefers the image digest (an engine with containerd's image store).
	res.ImageID = resp.ExporterResponse["containerimage.config.digest"]
	for _, e := range req.Exports {
		if e.Attrs["prefer-image-digest"] == "true" {
			delete(res.Metadata, "containerimage.config.digest")
			res.ImageID = ""
		}
	}
	if res.ImageID == "" {
		res.ImageID = res.Digest
	}
	return res, nil
}

// authProvider answers BuildKit's registry login requests from the
// command's own lookup (Micropod's store for this Mac's engine, docker's
// own configuration otherwise). It leaves token fetching to BuildKit
// (Unimplemented), which then fetches with these credentials itself.
type authProvider struct {
	auth.UnimplementedAuthServer
	lookup func(host string) (string, string)
	events chan<- *client.SolveStatus

	mu    sync.Mutex
	shown map[string]bool
}

// show adds a step to the build's progress, once per host, as buildx's
// auth provider does.
func (a *authProvider) show(host string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.shown[host] {
		return
	}
	a.shown[host] = true
	now := time.Now()
	v := &client.Vertex{Digest: digest.FromString("micropod-auth " + host + now.String()),
		Name: "[auth] sharing credentials for " + host, Started: &now, Completed: &now}
	select {
	case a.events <- &client.SolveStatus{Vertexes: []*client.Vertex{v}}:
	default:
	}
}

func (a *authProvider) Register(server *grpc.Server) { auth.RegisterAuthServer(server, a) }

func (a *authProvider) Credentials(_ context.Context, req *auth.CredentialsRequest) (*auth.CredentialsResponse, error) {
	a.show(req.GetHost())
	host := req.GetHost()
	if host == "registry-1.docker.io" || host == "index.docker.io" {
		host = "docker.io"
	}
	user, secret := a.lookup(strings.ToLower(filepath.Clean(host)))
	return &auth.CredentialsResponse{Username: user, Secret: secret}, nil
}

var _ session.Attachable = (*authProvider)(nil)
