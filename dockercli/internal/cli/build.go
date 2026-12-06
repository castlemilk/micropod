package cli

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/docker/go-units"
	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/archive"
	"github.com/castlemilk/micropod/dockercli/internal/build"
	"github.com/castlemilk/micropod/dockercli/internal/buildinfo"
	"github.com/castlemilk/micropod/dockercli/internal/credentials"
	"github.com/castlemilk/micropod/dockercli/internal/engine"
	"github.com/castlemilk/micropod/dockercli/internal/stream"
)

// `docker build` (buildx's `build`): a Dockerfile built by the engine's
// BuildKit, as buildx's docker driver builds it, through internal/build.

type buildOptions struct {
	file, target, iidfile, metadataFile, progress, network, shmSize string
	tags, buildArgs, labels, platforms, outputs, cacheFrom, cacheTo []string
	secrets, ssh, addHosts, contexts, allow, ulimits, noCacheFilter []string
	attest, annotations                                             []string
	sbom, provenance, call                                          string
	noCache, pull, quiet, load, push, check                         bool
}

func (c *CLI) buildCommand(name string) *cobra.Command {
	var o buildOptions
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] PATH | URL | -",
		Short: "Build an image from a Dockerfile",
		Args:  exactly(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return c.runBuild(cmd, o, args[0])
		},
		DisableFlagsInUseLine: true,
	}
	fl := cmd.Flags()
	list := func(p *[]string, name, short, usage string) {
		fl.VarP(listValue{list: p, typ: "stringArray"}, name, short, usage)
	}
	list(&o.addHosts, "add-host", "", `Add a custom host-to-IP mapping (format: "host:ip")`)
	list(&o.allow, "allow", "", `Allow extra privileged entitlement (e.g., "network.host", "security.insecure")`)
	list(&o.annotations, "annotation", "", "Add annotation to the image")
	list(&o.attest, "attest", "", `Attestation parameters (format: "type=sbom,generator=image")`)
	list(&o.buildArgs, "build-arg", "", "Set build-time variables")
	list(&o.contexts, "build-context", "", "Additional build contexts (e.g., name=path)")
	list(&o.cacheFrom, "cache-from", "", `External cache sources (e.g., "user/app:cache", "type=local,src=path/to/dir")`)
	list(&o.cacheTo, "cache-to", "", `Cache export destinations (e.g., "user/app:cache", "type=local,dest=path/to/dir")`)
	fl.StringVar(&o.call, "call", "build", `Set method for evaluating build ("check", "outline", "targets")`)
	fl.BoolVar(&o.check, "check", false, `Shorthand for "--call=check"`)
	fl.StringVarP(&o.file, "file", "f", "", `Name of the Dockerfile (default: "PATH/Dockerfile")`)
	fl.StringVar(&o.iidfile, "iidfile", "", "Write the image ID to a file")
	list(&o.labels, "label", "", "Set metadata for an image")
	fl.BoolVar(&o.load, "load", false, `Shorthand for "--output=type=docker"`)
	fl.StringVar(&o.metadataFile, "metadata-file", "", "Write build result metadata to a file")
	fl.StringVar(&o.network, "network", "default", "Set the networking mode for the \"RUN\" instructions during build")
	fl.BoolVar(&o.noCache, "no-cache", false, "Do not use cache when building the image")
	list(&o.noCacheFilter, "no-cache-filter", "", "Do not cache specified stages")
	list(&o.outputs, "output", "o", `Output destination (format: "type=local,dest=path")`)
	list(&o.platforms, "platform", "", "Set target platform for build")
	fl.StringVar(&o.progress, "progress", "auto", `Set type of progress output ("auto", "quiet", "plain", "tty", "rawjson"). Use plain to show container output`)
	fl.StringVar(&o.provenance, "provenance", "", `Shorthand for "--attest=type=provenance"`)
	fl.BoolVar(&o.pull, "pull", false, "Always attempt to pull all referenced images")
	fl.BoolVar(&o.push, "push", false, `Shorthand for "--output=type=registry"`)
	fl.BoolVarP(&o.quiet, "quiet", "q", false, "Suppress the build output and print image ID on success")
	fl.StringVar(&o.sbom, "sbom", "", `Shorthand for "--attest=type=sbom"`)
	list(&o.secrets, "secret", "", `Secret to expose to the build (format: "id=mysecret[,src=/local/secret]")`)
	fl.StringVar(&o.shmSize, "shm-size", "", "Shared memory size for build containers")
	list(&o.ssh, "ssh", "", `SSH agent socket or keys to expose to the build (format: "default|<id>[=<socket>|<key>[,<key>]]")`)
	list(&o.tags, "tag", "t", `Image identifier (format: "[registry/]repository[:tag]")`)
	fl.StringVar(&o.target, "target", "", "Set the target build stage to build")
	list(&o.ulimits, "ulimit", "", "Ulimit options")
	return cmd
}

// csvFieldsOf is a comma-separated key=value list, quoted as CSV.
func csvFieldsOf(value string) ([]string, error) {
	r := csv.NewReader(strings.NewReader(value))
	fields, err := r.Read()
	if errors.Is(err, io.EOF) {
		return nil, nil
	}
	return fields, err
}

// keyValues is a CSV of key=value fields.
func csvKeyValues(value string) (map[string]string, error) {
	fields, err := csvFieldsOf(value)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, f := range fields {
		k, v, _ := strings.Cut(f, "=")
		out[strings.ToLower(strings.TrimSpace(k))] = v
	}
	return out, nil
}

// buildContext is where the build's files come from.
type buildContext struct {
	dir, remote         string
	dockerfileDir, name string
	cleanup             func()
	excludes            []string
}

func isRemoteContext(arg string) bool {
	return strings.Contains(arg, "://") || strings.HasPrefix(arg, "git@") || strings.HasPrefix(arg, "github.com/")
}

// prepareContext reads the context argument and -f as buildx does.
func (c *CLI) prepareContext(arg, file string) (*buildContext, error) {
	bc := &buildContext{cleanup: func() {}}
	var stdinDockerfile []byte
	switch {
	case arg == "-":
		data, err := io.ReadAll(c.streams.In)
		if err != nil {
			return nil, err
		}
		tmp, err := os.MkdirTemp("", "micropod-build")
		if err != nil {
			return nil, err
		}
		bc.cleanup = func() { os.RemoveAll(tmp) }
		bc.dir = filepath.Join(tmp, "context")
		if err := os.Mkdir(bc.dir, 0o700); err != nil {
			return nil, err
		}
		if len(data) > 262 && string(data[257:262]) == "ustar" {
			if err := archive.Untar(bytes.NewReader(data), bc.dir); err != nil {
				return nil, fmt.Errorf("unable to prepare context: %w", err)
			}
		} else {
			if file == "-" {
				return nil, errors.New("invalid argument: can't use stdin for both build context and dockerfile")
			}
			stdinDockerfile = data
		}
	case isRemoteContext(arg):
		bc.remote = arg
	default:
		fi, err := os.Stat(arg)
		if err != nil {
			return nil, fmt.Errorf("unable to prepare context: path %q not found", arg)
		}
		if !fi.IsDir() {
			return nil, fmt.Errorf("unable to prepare context: path %q is not a directory", arg)
		}
		bc.dir = arg
	}
	if file == "-" {
		data, err := io.ReadAll(c.streams.In)
		if err != nil {
			return nil, err
		}
		stdinDockerfile = data
	}
	switch {
	case stdinDockerfile != nil:
		tmp, err := os.MkdirTemp("", "micropod-dockerfile")
		if err != nil {
			return nil, err
		}
		previous := bc.cleanup
		bc.cleanup = func() { previous(); os.RemoveAll(tmp) }
		if err := os.WriteFile(filepath.Join(tmp, "Dockerfile"), stdinDockerfile, 0o600); err != nil {
			return nil, err
		}
		bc.dockerfileDir, bc.name = tmp, "Dockerfile"
	case file != "":
		if bc.remote != "" && !filepath.IsAbs(file) {
			bc.name = file
			break
		}
		abs, err := filepath.Abs(file)
		if err != nil {
			return nil, err
		}
		bc.dockerfileDir, bc.name = filepath.Dir(abs), filepath.Base(abs)
	case bc.dir != "":
		bc.dockerfileDir, bc.name = bc.dir, "Dockerfile"
	}
	if bc.dir != "" {
		ignore := filepath.Join(bc.dir, ".dockerignore")
		if bc.dockerfileDir != "" {
			if p := filepath.Join(bc.dockerfileDir, bc.name+".dockerignore"); fileExists(p) {
				ignore = p
			}
		}
		excludes, err := build.Ignore(ignore)
		if err != nil {
			return nil, err
		}
		bc.excludes = excludes
	}
	return bc, nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// exportsOf is the build's outputs: -o, --load, --push, and by default the
// image into the engine's store (buildx's docker driver loads).
func exportsOf(o buildOptions, stdout io.Writer) ([]build.Export, error) {
	var exports []build.Export
	name := strings.Join(o.tags, ",")
	image := func(push bool) build.Export {
		attrs := map[string]string{}
		if name != "" {
			attrs["name"] = name
		}
		if push {
			attrs["push"] = "true"
		}
		return build.Export{Type: "moby", Attrs: attrs}
	}
	for _, out := range o.outputs {
		var attrs map[string]string
		switch {
		case out == "-":
			attrs = map[string]string{"type": "tar", "dest": "-"}
		case !strings.Contains(out, "="):
			attrs = map[string]string{"type": "local", "dest": out}
		default:
			var err error
			if attrs, err = csvKeyValues(out); err != nil {
				return nil, err
			}
		}
		typ := attrs["type"]
		dest := attrs["dest"]
		delete(attrs, "type")
		delete(attrs, "dest")
		switch typ {
		case "local":
			if dest == "" {
				return nil, errors.New("dest is required for local output")
			}
			exports = append(exports, build.Export{Type: "local", Dir: dest})
		case "tar", "oci":
			w, err := outputWriter(dest, stdout)
			if err != nil {
				return nil, err
			}
			exports = append(exports, build.Export{Type: typ, Attrs: attrs, Output: w})
		case "docker":
			if dest == "" {
				exports = append(exports, image(false))
				continue
			}
			w, err := outputWriter(dest, stdout)
			if err != nil {
				return nil, err
			}
			if name != "" {
				attrs["name"] = name
			}
			exports = append(exports, build.Export{Type: "docker", Attrs: attrs, Output: w})
		case "image", "registry":
			e := image(typ == "registry" || attrs["push"] == "true")
			for k, v := range attrs {
				e.Attrs[k] = v
			}
			exports = append(exports, e)
		case "cacheonly":
		default:
			return nil, fmt.Errorf("invalid output type %q", typ)
		}
	}
	if o.push {
		if name == "" {
			return nil, errors.New("tag is needed when pushing to registry")
		}
		exports = append(exports, image(true))
	}
	if o.load || len(exports) == 0 && len(o.outputs) == 0 {
		exports = append(exports, image(false))
	}
	return exports, nil
}

func outputWriter(dest string, stdout io.Writer) (io.WriteCloser, error) {
	if dest == "" || dest == "-" {
		if stream.IsTerminal(stdout) {
			return nil, errors.New("dest file is required if output is a terminal")
		}
		return nopCloser{stdout}, nil
	}
	return os.Create(dest)
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

func cachesOf(values []string, refKey string) ([]build.Cache, error) {
	var out []build.Cache
	for _, v := range values {
		if !strings.Contains(v, "=") {
			out = append(out, build.Cache{Type: "registry", Attrs: map[string]string{"ref": v}})
			continue
		}
		attrs, err := csvKeyValues(v)
		if err != nil {
			return nil, err
		}
		typ := attrs["type"]
		delete(attrs, "type")
		if typ == "" {
			typ = "registry"
		}
		out = append(out, build.Cache{Type: typ, Attrs: attrs})
	}
	return out, nil
}

func secretsOf(values []string) ([]build.Secret, error) {
	var out []build.Secret
	for _, v := range values {
		attrs, err := csvKeyValues(v)
		if err != nil {
			return nil, err
		}
		s := build.Secret{ID: attrs["id"], File: attrs["src"], Env: attrs["env"]}
		if s.File == "" {
			s.File = attrs["source"]
		}
		if attrs["type"] == "env" && s.Env == "" {
			s.Env = s.File
			s.File = ""
		}
		if s.ID == "" {
			if s.File != "" {
				s.ID = filepath.Base(s.File)
			} else {
				s.ID = s.Env
			}
		}
		if s.File == "" && s.Env == "" {
			s.Env = s.ID
			if _, ok := os.LookupEnv(s.ID); !ok {
				s.File, s.Env = s.ID, ""
			}
		}
		out = append(out, s)
	}
	return out, nil
}

func (c *CLI) sshOf(values []string) ([]build.SSH, error) {
	var out []build.SSH
	for _, v := range values {
		id, paths, _ := strings.Cut(v, "=")
		s := build.SSH{ID: id}
		if paths != "" {
			s.Paths = strings.Split(paths, ",")
		} else if sock := c.getenv("SSH_AUTH_SOCK"); sock != "" {
			s.Paths = []string{sock}
		}
		out = append(out, s)
	}
	return out, nil
}

// frontendAttrs are the Dockerfile frontend's options.
func (c *CLI) frontendAttrs(o buildOptions) (map[string]string, error) {
	attrs := map[string]string{}
	for _, a := range o.buildArgs {
		k, v, ok := strings.Cut(a, "=")
		if !ok {
			var set bool
			if v, set = os.LookupEnv(k); !set {
				continue
			}
		}
		attrs["build-arg:"+k] = v
	}
	for _, l := range o.labels {
		k, v, _ := strings.Cut(l, "=")
		attrs["label:"+k] = v
	}
	if o.target != "" {
		attrs["target"] = o.target
	}
	if len(o.platforms) > 0 {
		var ps []string
		for _, p := range o.platforms {
			ps = append(ps, strings.Split(p, ",")...)
		}
		attrs["platform"] = strings.Join(ps, ",")
	}
	if o.noCache {
		attrs["no-cache"] = ""
	}
	if len(o.noCacheFilter) > 0 {
		attrs["no-cache"] = strings.Join(o.noCacheFilter, ",")
	}
	if o.pull {
		attrs["image-resolve-mode"] = "pull"
	}
	if o.network != "" && o.network != "default" {
		attrs["force-network-mode"] = o.network
	}
	if len(o.addHosts) > 0 {
		var b bytes.Buffer
		w := csv.NewWriter(&b)
		_ = w.Write(o.addHosts)
		w.Flush()
		attrs["add-hosts"] = strings.TrimSpace(b.String())
	}
	if o.shmSize != "" {
		n, err := units.RAMInBytes(o.shmSize)
		if err != nil {
			return nil, err
		}
		attrs["shm-size"] = fmt.Sprint(n)
	}
	if len(o.ulimits) > 0 {
		attrs["ulimit"] = strings.Join(o.ulimits, ",")
	}
	for _, a := range o.annotations {
		k, v, _ := strings.Cut(a, "=")
		attrs["annotation."+k] = v
	}
	return attrs, nil
}

func (c *CLI) runBuild(cmd *cobra.Command, o buildOptions, arg string) error {
	if o.check || o.call != "build" {
		return &engine.UnsupportedError{What: "`docker build --call` and `--check`"}
	}
	attrs, err := c.frontendAttrs(o)
	if err != nil {
		return err
	}
	bc, err := c.prepareContext(arg, o.file)
	if err != nil {
		return err
	}
	defer bc.cleanup()
	exports, err := exportsOf(o, c.streams.Out)
	if err != nil {
		return err
	}
	cacheFrom, err := cachesOf(o.cacheFrom, "ref")
	if err != nil {
		return err
	}
	cacheTo, err := cachesOf(o.cacheTo, "ref")
	if err != nil {
		return err
	}
	secrets, err := secretsOf(o.secrets)
	if err != nil {
		return err
	}
	ssh, err := c.sshOf(o.ssh)
	if err != nil {
		return err
	}
	contexts := map[string]string{}
	for _, bcx := range o.contexts {
		k, v, ok := strings.Cut(bcx, "=")
		if !ok {
			return fmt.Errorf("invalid context value: %s, expected key=value", bcx)
		}
		contexts[k] = v
	}
	entitlements := append([]string(nil), o.allow...)
	if o.network == "host" {
		entitlements = append(entitlements, "network.host")
	}
	client, ctx, err := c.api(cmd)
	if err != nil {
		return err
	}
	d, _ := c.Decide(ctx)
	builder, session, err := c.connectBuilder(ctx, client)
	if err != nil {
		return err
	}
	defer builder.Close()
	// As buildx's docker driver: an engine whose BuildKit worker uses
	// containerd's snapshotter (the Micropod engine's) takes attestations
	// (a minimal provenance one by default) and names images by digest.
	info, err := builder.Info(ctx)
	if err != nil {
		return err
	}
	snapshotter := false
	for _, w := range info.Workers {
		if _, ok := w.Labels["org.mobyproject.buildkit.worker.snapshotter"]; ok {
			snapshotter = true
		}
	}
	attests, err := c.attestationsOf(o, snapshotter)
	if err != nil {
		return err
	}
	for k, v := range attests {
		attrs["attest:"+k] = v
	}
	if snapshotter {
		for i, e := range exports {
			if e.Type == "moby" {
				exports[i].Attrs["prefer-image-digest"] = "true"
			}
		}
	}
	req := build.Request{
		ContextDir: bc.dir, Excludes: bc.excludes, RemoteContext: bc.remote,
		DockerfileDir: bc.dockerfileDir, DockerfileName: bc.name, Contexts: contexts,
		FrontendAttrs: attrs, Exports: exports, CacheImports: cacheFrom, CacheExports: cacheTo,
		Secrets: secrets, SSH: ssh, Entitlements: entitlements, Auth: session.auth,
	}
	mode := o.progress
	if v := c.getenv("BUILDKIT_PROGRESS"); v != "" && !cmd.Flags().Changed("progress") {
		mode = v
	}
	if o.quiet {
		mode = "quiet"
	}
	contextName := d.Context
	if contextName == "" {
		contextName = "default"
	}
	res, err := builder.Solve(ctx, req, build.Progress{Out: c.streams.Err, Mode: mode,
		Desc:    fmt.Sprintf("building with %q instance using docker driver", contextName),
		Console: "docker:" + contextName})
	if err != nil {
		return err
	}
	if o.quiet && res.ImageID != "" {
		fmt.Fprintln(c.streams.Out, res.ImageID)
	}
	if o.iidfile != "" && res.ImageID != "" {
		if err := os.WriteFile(o.iidfile, []byte(res.ImageID), 0o644); err != nil {
			return err
		}
	}
	if o.metadataFile != "" {
		keys := make([]string, 0, len(res.Metadata))
		for k := range res.Metadata {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		meta := map[string]any{}
		for _, k := range keys {
			var v any
			if json.Unmarshal([]byte(res.Metadata[k]), &v) == nil {
				meta[k] = v
			} else {
				meta[k] = res.Metadata[k]
			}
		}
		data, _ := json.MarshalIndent(meta, "", "  ")
		if err := os.WriteFile(o.metadataFile, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// buildSession is what a build's session answers: registry logins, sent
// to BuildKit inside the engine only when the session's own connection was
// verified to be to Micropod's signed engine (as registryRequest's).
type buildSession struct {
	c       *CLI
	ctx     context.Context
	conn    *net.UnixConn
	machine bool
	host    string
}

func (s *buildSession) auth(host string) (string, string) {
	if a, ok := s.c.dockerLogin(host, true); ok {
		return authPair(a)
	}
	if s.machine && s.conn != nil {
		key, _ := credentials.Key(host)
		login, err := s.c.credentialStore().GetFor(s.ctx, key, s.conn)
		var refused *credentials.RefusedError
		switch {
		case login != nil && login.IdentityToken != "":
			return "", login.IdentityToken
		case login != nil:
			return login.Username, login.Password
		case errors.As(err, &refused):
			s.c.withhold(host, s.host, refused.Reason)
		}
	}
	if a, ok := s.c.dockerLogin(host, false); ok {
		return authPair(a)
	}
	return "", ""
}

func authPair(a credentials.AuthConfig) (string, string) {
	if a.IdentityToken != "" {
		return "", a.IdentityToken
	}
	return a.Username, a.Password
}

// connectBuilder reaches the engine's BuildKit through its /grpc and
// /session upgrades; the session's connection is kept to verify before a
// stored login is given to the build.
func (c *CLI) connectBuilder(ctx context.Context, client *engine.Client) (build.Builder, *buildSession, error) {
	if _, err := client.APIVersion(ctx); err != nil {
		return nil, nil, err
	}
	mine, host := c.machineEngine(ctx)
	session := &buildSession{c: c, ctx: ctx, machine: mine, host: host}
	builder, err := build.Connect(ctx, func(ctx context.Context, path, proto string, meta map[string][]string) (net.Conn, error) {
		conn, unix, err := client.DialHijack(ctx, path, proto, meta)
		if err == nil && path == "/session" {
			session.conn = unix
		}
		return conn, err
	})
	if err != nil {
		return nil, nil, err
	}
	return builder, session, nil
}

// buildxVersion is `docker buildx version`: this command's, never
// presented as Docker's buildx.
func (c *CLI) buildxVersion() string {
	return fmt.Sprintf("micropod-docker buildx %s %s (BuildKit client %s)", buildinfo.ClientVersion(),
		buildinfo.ShortRevision(), build.ClientVersion)
}

const attestationsUnsupported = "Attestation is not supported for the docker driver.\n" +
	"Switch to a different driver, or turn on the containerd image store, and try again.\n" +
	"Learn more at https://docs.docker.com/go/attestations/"

// attestationsOf is buildx's attestations: --attest, --sbom, --provenance,
// and by default a minimal provenance one (BUILDX_NO_DEFAULT_ATTESTATIONS
// turns it off) when the engine takes attestations.
func (c *CLI) attestationsOf(o buildOptions, supported bool) (map[string]string, error) {
	attests := map[string]string{}
	disabled := map[string]bool{}
	set := func(kind, value string) {
		switch strings.ToLower(value) {
		case "false", "0", "disabled=true":
			disabled[kind] = true
			delete(attests, kind)
		case "true", "1":
			attests[kind] = ""
		default:
			attests[kind] = value
		}
	}
	for _, a := range o.attest {
		fields, err := csvFieldsOf(a)
		if err != nil {
			return nil, err
		}
		kind := ""
		var rest []string
		for _, f := range fields {
			if k, v, ok := strings.Cut(f, "="); ok && k == "type" {
				kind = v
				continue
			}
			rest = append(rest, f)
		}
		if kind == "" {
			return nil, fmt.Errorf("attestation type not specified")
		}
		set(kind, strings.Join(rest, ","))
	}
	if o.sbom != "" {
		set("sbom", o.sbom)
	}
	if o.provenance != "" {
		set("provenance", o.provenance)
	}
	if len(attests) > 0 && !supported {
		return nil, errors.New(attestationsUnsupported)
	}
	if !supported {
		return nil, nil
	}
	if _, ok := attests["provenance"]; !ok && !disabled["provenance"] {
		if v := c.getenv("BUILDX_NO_DEFAULT_ATTESTATIONS"); v == "" || v == "0" || strings.EqualFold(v, "false") {
			attests["provenance"] = "mode=min,inline-only=true"
		}
	}
	return attests, nil
}
