// Package build is the one place micropod-docker builds an image: the
// commands (`build`, `image build`, `buildx build`, `buildx ls|inspect`)
// describe a build with this package's types, and Builder runs it on the
// engine's BuildKit. The engine's builder speaks only BuildKit's protocol
// (its control API over the Docker socket's /grpc and /session upgrades, as
// buildx's docker driver reaches it), so the implementation (buildkit.go)
// links BuildKit's client library, github.com/moby/buildkit (Apache-2.0),
// and nothing else of Docker's or moby's. Replacing it means replacing that
// file alone: no command imports BuildKit.
package build

import (
	"context"
	"io"
	"net"
)

// Dialer opens an upgraded connection to the engine: path is "/grpc" (h2c,
// BuildKit's control API) or "/session" (a build's session), meta its
// headers.
type Dialer func(ctx context.Context, path, proto string, meta map[string][]string) (net.Conn, error)

// Export is one output of a build.
type Export struct {
	// Type is BuildKit's exporter: "moby" (into the engine's image store,
	// docker's --load), "local" (files into Dir), "tar", "docker" or "oci"
	// (an archive written to Output).
	Type  string
	Attrs map[string]string
	// Dir is a local export's destination.
	Dir string
	// Output is an archive's destination; nil for none.
	Output io.WriteCloser
}

// Cache is a cache import or export (type=registry,ref=…, local, inline, …).
type Cache struct {
	Type  string
	Attrs map[string]string
}

// Secret is a build secret: from a file or an environment variable.
type Secret struct{ ID, File, Env string }

// SSH is an SSH agent socket or keys forwarded to the build.
type SSH struct {
	ID    string
	Paths []string
}

// Request is one build of a Dockerfile.
type Request struct {
	// ContextDir is the local build context; "" with RemoteContext.
	ContextDir string
	// Excludes are the context's .dockerignore patterns.
	Excludes []string
	// RemoteContext is a git or HTTPS context the builder fetches itself.
	RemoteContext string
	// DockerfileDir and DockerfileName locate the Dockerfile.
	DockerfileDir, DockerfileName string
	// Contexts are named contexts (--build-context): a local directory, or
	// a value the frontend reads (docker-image://, https://, git).
	Contexts map[string]string
	// FrontendAttrs are the Dockerfile frontend's options (build-arg:X,
	// label:X, target, platform, no-cache, image-resolve-mode, add-hosts,
	// force-network-mode, shm-size, ulimit, …).
	FrontendAttrs map[string]string
	Exports       []Export
	CacheImports  []Cache
	CacheExports  []Cache
	Secrets       []Secret
	SSH           []SSH
	// Entitlements the build may use (network.host, security.insecure).
	Entitlements []string
	// Auth answers a registry login for host ("" "" when none).
	Auth func(host string) (username, secret string)
}

// Result is what a build made.
type Result struct {
	// ImageID is the image an image export made ("" for none).
	ImageID string
	// Digest is the image's manifest digest, when the exporter reports one.
	Digest string
	// Metadata is the exporter's response (--metadata-file).
	Metadata map[string]string
}

// Progress is where a build's progress goes: Mode is BuildKit's display
// mode ("auto", "tty", "plain", "quiet", "rawjson"); Desc and Console
// describe the builder as buildx does ("building with "default" instance
// using docker driver", "docker:default").
type Progress struct {
	Out           io.Writer
	Mode          string
	Desc, Console string
}

// ClientVersion is BuildKit's client library version this build links.
const ClientVersion = "v0.26.3"

// Worker is one of the builder's workers, as `buildx ls|inspect` show it.
type Worker struct {
	ID        string
	Platforms []string
	Labels    map[string]string
}

// Info is the builder: its BuildKit version and workers.
type Info struct {
	Version string
	Workers []Worker
}

// Builder runs builds.
type Builder interface {
	Solve(ctx context.Context, req Request, progress Progress) (Result, error)
	Info(ctx context.Context) (Info, error)
	Close() error
}
