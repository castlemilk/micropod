package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/compose-spec/compose-go/v2/format"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/mattn/go-shellwords"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/castlemilk/micropod/dockercli/internal/compose"
	"github.com/castlemilk/micropod/dockercli/internal/stream"
)

// shortName is a service container's name without its project:
// web-1 for demo-web-1 (a container_name stays as it is).
func shortName(c compose.Container) string {
	project := c.Labels[compose.ProjectLabel]
	if want := project + compose.Separator + c.Service() + compose.Separator + c.Number(); c.Name() == want {
		return c.Name()[len(project)+1:]
	}
	return c.Name()
}

// prefixWriter writes each line with prefix, under one lock for every
// container's writer.
type prefixWriter struct {
	mu     *sync.Mutex
	out    io.Writer
	prefix string
	buf    []byte
}

func (w *prefixWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := strings.IndexByte(string(w.buf), '\n')
		if i < 0 {
			return len(p), nil
		}
		w.mu.Lock()
		fmt.Fprintf(w.out, "%s%s\n", w.prefix, w.buf[:i])
		w.mu.Unlock()
		w.buf = w.buf[i+1:]
	}
}

func (w *prefixWriter) flush() {
	if len(w.buf) > 0 {
		w.mu.Lock()
		fmt.Fprintf(w.out, "%s%s\n", w.prefix, w.buf)
		w.mu.Unlock()
		w.buf = nil
	}
}

func (c *CLI) composeLogsCommand(o *composeFlags) *cobra.Command {
	var follow, timestamps, noPrefix, noColor bool
	var tail, since, until string
	var index int
	cmd := &cobra.Command{
		Use:   "logs [OPTIONS] [SERVICE...]",
		Short: "View output from containers",
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := o.projectOrName(cmd, nil)
			if err != nil {
				return err
			}
			s, client, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			// As docker compose's logs: one container with --index; else the
			// services' (with a compose file and none named, only those it
			// declares).
			var list []compose.Container
			if index > 0 {
				if len(args) == 0 {
					return errors.New("--index requires a service")
				}
				ct, err := s.Specified(cmd.Context(), p.Name, args[0], false, true, index)
				if err != nil {
					return err
				}
				list = []compose.Container{ct}
			} else {
				if list, err = s.List(cmd.Context(), p.Name, true, true, args...); err != nil {
					return err
				}
				if len(args) == 0 && len(p.Services) > 0 {
					list = slices.DeleteFunc(list, func(ct compose.Container) bool {
						_, ok := p.Services[ct.Service()]
						return !ok
					})
				}
			}
			width := 0
			for _, ct := range list {
				var inspect json.RawMessage
				if err := client.GetJSON(cmd.Context(), "/containers/"+ct.ID+"/json", nil, &inspect); err != nil {
					return err
				}
				width = max(width, len(shortName(ct)))
			}
			q := url.Values{"stdout": {"1"}, "stderr": {"1"}}
			if follow {
				q.Set("follow", "1")
			}
			if timestamps {
				q.Set("timestamps", "1")
			}
			if tail != "" && tail != "all" {
				q.Set("tail", tail)
			}
			now := time.Now()
			for key, value := range map[string]string{"since": since, "until": until} {
				if value == "" {
					continue
				}
				ts, err := timestamp(value, now)
				if err != nil {
					return err
				}
				q.Set(key, ts)
			}
			var mu sync.Mutex
			var wg sync.WaitGroup
			errs := make([]error, len(list))
			for i, ct := range list {
				wg.Add(1)
				go func() {
					defer wg.Done()
					prefix := ""
					if !noPrefix {
						prefix = fmt.Sprintf("%-*s| ", width+2, shortName(ct))
					}
					out := &prefixWriter{mu: &mu, out: c.streams.Out, prefix: prefix}
					errW := &prefixWriter{mu: &mu, out: c.streams.Err, prefix: prefix}
					resp, err := client.Get(cmd.Context(), "/containers/"+ct.ID+"/logs", q)
					if err != nil {
						errs[i] = err
						return
					}
					defer resp.Body.Close()
					errs[i] = stream.Demux(out, errW, bufio.NewReader(resp.Body))
					out.flush()
					errW.flush()
				}()
			}
			wg.Wait()
			return errors.Join(errs...)
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&follow, "follow", "f", false, "Follow log output")
	f.BoolVarP(&timestamps, "timestamps", "t", false, "Show timestamps")
	f.BoolVar(&noPrefix, "no-log-prefix", false, "Don't print prefix in logs")
	f.BoolVar(&noColor, "no-color", false, "Produce monochrome output")
	f.StringVarP(&tail, "tail", "n", "all", "Number of lines to show from the end of the logs for each container")
	f.StringVar(&since, "since", "", "Show logs since timestamp (e.g. 2013-01-02T13:23:37Z) or relative (e.g. 42m for 42 minutes)")
	f.StringVar(&until, "until", "", "Show logs before a timestamp (e.g. 2013-01-02T13:23:37Z) or relative (e.g. 42m for 42 minutes)")
	f.IntVar(&index, "index", 0, "index of the container if service has multiple replicas")
	return cmd
}

func (c *CLI) composeExecCommand(o *composeFlags) *cobra.Command {
	var detach, noTTY, privileged, interactive bool
	var env []string
	var user, workdir string
	var index int
	cmd := &cobra.Command{
		Use:   "exec [OPTIONS] SERVICE COMMAND [ARGS...]",
		Short: "Execute a command in a running container",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := o.projectOrName(cmd, nil)
			if err != nil {
				return err
			}
			s, client, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			ctx := context.WithoutCancel(cmd.Context())
			target, err := s.Specified(ctx, p.Name, args[0], true, false, index)
			if err != nil {
				return err
			}
			var inspect json.RawMessage
			if err := client.GetJSON(ctx, "/containers/"+target.ID+"/json", nil, &inspect); err != nil {
				return err
			}
			tty := !noTTY && stream.IsTerminal(c.streams.In)
			var envs []string
			for _, e := range env {
				envs = append(envs, e)
			}
			create := map[string]any{"User": user, "Privileged": privileged, "Tty": tty, "AttachStdin": interactive && !detach,
				"AttachStderr": !detach, "AttachStdout": !detach, "DetachKeys": "", "Env": envs, "WorkingDir": workdir,
				"Cmd": args[1:]}
			var created struct {
				ID string `json:"Id"`
			}
			if err := client.JSON(ctx, "POST", "/containers/"+target.ID+"/exec", nil, create, &created); err != nil {
				return err
			}
			start := map[string]any{"Detach": detach, "Tty": tty}
			if detach {
				return client.JSON(ctx, "POST", "/exec/"+created.ID+"/start", nil, start, nil)
			}
			conn, br, err := client.Hijack(ctx, "POST", "/exec/"+created.ID+"/start", nil, start)
			if err != nil {
				return err
			}
			defer conn.Close()
			st := streamer{conn: conn, br: br, tty: tty, out: c.streams.Out, errW: c.streams.Err}
			if tty {
				st.errW = c.streams.Out
			}
			if interactive {
				st.in = c.streams.In
			}
			if err := c.streamHijacked(ctx, st); err != nil {
				return err
			}
			var exited struct{ ExitCode int }
			if err := client.GetJSON(ctx, "/exec/"+created.ID+"/json", nil, &exited); err != nil {
				return err
			}
			if exited.ExitCode != 0 {
				return &StatusError{Code: exited.ExitCode}
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.SetInterspersed(false)
	f.BoolVarP(&detach, "detach", "d", false, "Detached mode: Run command in the background")
	f.BoolVarP(&noTTY, "no-tty", "T", false, "Disable pseudo-TTY allocation. By default 'docker compose exec' allocates a TTY.")
	f.BoolVarP(&interactive, "interactive", "i", true, "Keep STDIN open even if not attached")
	f.BoolVar(&privileged, "privileged", false, "Give extended privileges to the process")
	f.StringArrayVarP(&env, "env", "e", nil, "Set environment variables")
	f.StringVarP(&user, "user", "u", "", "Run the command as this user")
	f.StringVarP(&workdir, "workdir", "w", "", "Path to workdir directory for this command")
	f.IntVar(&index, "index", 0, "Index of the container if service has multiple replicas")
	return cmd
}

func (c *CLI) composePullCommand(o *composeFlags) *cobra.Command {
	var quiet, ignoreFailures, ignoreBuildable, includeDeps bool
	var policy string
	cmd := &cobra.Command{
		Use:   "pull [OPTIONS] [SERVICE...]",
		Short: "Pull service images",
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := o.load(cmd, args)
			if err != nil {
				return err
			}
			_, client, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			var progress compose.Progress = &compose.Plain{W: c.composeStatus(o)}
			if quiet || o.progress == "quiet" {
				progress = compose.Quiet{}
			}
			pulled := map[string]bool{}
			var errs []error
			for _, name := range p.ServiceNames() {
				svc := p.Services[name]
				if !selected(p, args, includeDeps, name) {
					continue
				}
				if svc.Image == "" || pulled[svc.Image] {
					continue
				}
				if svc.Build != nil && ignoreBuildable {
					continue
				}
				pulled[svc.Image] = true
				var inspect json.RawMessage
				if err := client.GetJSON(cmd.Context(), "/images/"+svc.Image+"/json", nil, &inspect); err == nil && policy == "missing" {
					continue
				}
				if err := c.composePull(cmd.Context(), client, progress, svc.Image, svc.Platform); err != nil {
					if ignoreFailures {
						continue
					}
					errs = append(errs, err)
				}
			}
			return errors.Join(errs...)
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&quiet, "quiet", "q", false, "Pull without printing progress information")
	f.BoolVar(&ignoreFailures, "ignore-pull-failures", false, "Pull what it can and ignores images with pull failures")
	f.BoolVar(&ignoreBuildable, "ignore-buildable", false, "Ignore images that can be built")
	f.StringVar(&policy, "policy", "", `Apply pull policy ("missing"|"always")`)
	f.BoolVar(&includeDeps, "include-deps", false, "Also pull services declared as dependencies")
	return cmd
}

func (c *CLI) composeRunCommand(o *composeFlags) *cobra.Command {
	var rm, detach, noTTY, tty, interactive, noDeps, servicePorts, useAliases, build bool
	var quiet, quietPull, quietBuild, noRecreate, removeOrphans bool
	var pull string
	var env, publish, volumes, labels, capAdd, capDrop []string
	var entrypoint, user, workdir, name string
	cmd := &cobra.Command{
		Use:   "run [OPTIONS] SERVICE [COMMAND] [ARGS...]",
		Short: "Run a one-off command on a service",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(publish) > 0 && servicePorts {
				return errors.New("--service-ports and --publish are incompatible")
			}
			var entrypointCmd []string
			if cmd.Flags().Changed("entrypoint") {
				// As docker compose: split as a shell would, with nothing run.
				var err error
				if entrypointCmd, err = shellwords.Parse(entrypoint); err != nil {
					return err
				}
			}
			if cmd.Flags().Changed("tty") {
				if cmd.Flags().Changed("no-tty") {
					return errors.New("--tty and --no-tty can't be used together")
				}
				noTTY = !tty
			}
			p, err := o.load(cmd, nil)
			if err != nil {
				return err
			}
			if noDeps {
				p, err = p.WithSelectedServices(args[:1], types.IgnoreDependencies)
			} else {
				p, err = p.WithSelectedServices(args[:1])
			}
			if err != nil {
				return err
			}
			svc, err := p.GetService(args[0])
			if err != nil {
				return err
			}
			if len(args) > 1 {
				svc.Command = args[1:]
			}
			if entrypointCmd != nil {
				// A new entrypoint drops the service's command unless run
				// gives one, as docker compose's run does.
				svc.Entrypoint = types.ShellCommand(entrypointCmd)
				if len(args) == 1 {
					svc.Command = types.ShellCommand{}
				}
			}
			if len(capAdd) > 0 {
				svc.CapAdd = append(svc.CapAdd, capAdd...)
			}
			if len(capDrop) > 0 {
				svc.CapDrop = append(svc.CapDrop, capDrop...)
				svc.CapAdd = slices.DeleteFunc(svc.CapAdd, func(c string) bool { return slices.Contains(capDrop, c) })
			}
			if user != "" {
				svc.User = user
			}
			if workdir != "" {
				svc.WorkingDir = workdir
			}
			if len(env) > 0 {
				if svc.Environment == nil {
					svc.Environment = types.MappingWithEquals{}
				}
				for _, kv := range env {
					k, v, ok := strings.Cut(kv, "=")
					if !ok {
						for _, e := range Environ() {
							if ek, ev, _ := strings.Cut(e, "="); ek == k {
								v, ok = ev, true
							}
						}
					}
					if ok {
						svc.Environment[k] = &v
					} else {
						svc.Environment[k] = nil
					}
				}
			}
			if !servicePorts {
				svc.Ports = nil
			}
			for _, spec := range publish {
				ports, err := types.ParsePortConfig(spec)
				if err != nil {
					return err
				}
				svc.Ports = append(svc.Ports, ports...)
			}
			for _, spec := range volumes {
				v, err := format.ParseVolume(spec)
				if err != nil {
					return err
				}
				if v.Type == types.VolumeTypeBind && !filepath.IsAbs(v.Source) {
					if v.Source, err = filepath.Abs(v.Source); err != nil {
						return err
					}
				}
				svc.Volumes = append(svc.Volumes, v)
			}
			svc.Tty = !noTTY && stream.IsTerminal(c.streams.In)
			svc.StdinOpen = interactive
			// A one-off runs once: no scale, no restart policy.
			one := 1
			svc.Scale = &one
			svc.Restart = ""
			if svc.Deploy != nil {
				deploy := *svc.Deploy
				deploy.RestartPolicy = nil
				svc.Deploy = &deploy
			}
			extra := map[string]string{}
			for _, l := range labels {
				k, v, _ := strings.Cut(l, "=")
				extra[k] = v
			}
			s, client, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			ctx := context.WithoutCancel(cmd.Context())
			s.Build = func(_ context.Context, service string) error {
				return c.composeBuild(cmd, o, p, []string{service}, false, false, quietBuild)
			}
			if quiet {
				s.Progress = compose.Quiet{}
			}
			if quietPull {
				s.Pull = c.composeQuietPull(cmd, o)
			}
			removeOrphans = removeOrphansFromEnv(cmd, removeOrphans)
			ignoreOrphans, err := resolveIgnoreOrphans(p, removeOrphans)
			if err != nil {
				return err
			}
			if err := s.StartDependencies(ctx, p, args[0], noDeps, compose.UpOptions{NoRecreate: noRecreate,
				RemoveOrphans: removeOrphans, IgnoreOrphans: ignoreOrphans, Pull: pull}); err != nil {
				return err
			}
			if build && svc.Build != nil {
				if err := c.composeBuild(cmd, o, p, args[:1], false, false, quietBuild); err != nil {
					return err
				}
			}
			id, _, err := s.CreateOneOff(ctx, p, svc, compose.RunOptions{Name: name, Remove: rm,
				AttachStdin: interactive, UseAliases: useAliases, Labels: extra, Pull: pull})
			if err != nil {
				return err
			}
			// docker compose inspects the new container once more before
			// it starts it, and docker start -a once again.
			var inspect json.RawMessage
			if err := client.GetJSON(ctx, "/containers/"+id+"/json", nil, &inspect); err != nil {
				return err
			}
			if detach {
				if err := client.JSON(ctx, "POST", "/containers/"+id+"/start", nil, nil, nil); err != nil {
					return err
				}
				// docker compose starts it as docker start does: printing
				// the container it was given, the ID.
				fmt.Fprintln(c.streams.Out, id)
				return nil
			}
			if err := client.GetJSON(ctx, "/containers/"+id+"/json", nil, &inspect); err != nil {
				return err
			}
			q := url.Values{"stream": {"1"}, "stdout": {"1"}, "stderr": {"1"}}
			if interactive {
				q.Set("stdin", "1")
			}
			conn, br, err := client.Hijack(ctx, "POST", "/containers/"+id+"/attach", q, nil)
			if err != nil {
				return err
			}
			defer conn.Close()
			st := streamer{conn: conn, br: br, tty: svc.Tty, out: c.streams.Out, errW: c.streams.Err}
			if svc.Tty {
				st.errW = c.streams.Out
			}
			if interactive {
				st.in = c.streams.In
			}
			streamDone := make(chan error, 1)
			go func() { streamDone <- c.streamHijacked(ctx, st) }()
			condition := "next-exit"
			if rm {
				condition = "removed"
			}
			status := c.waitStatus(ctx, client, id, condition)
			if err := client.JSON(ctx, "POST", "/containers/"+id+"/start", nil, nil, nil); err != nil {
				// docker compose reports it as it is (not docker run's
				// way, with its exit status).
				return err
			}
			if err := <-streamDone; err != nil && !errors.Is(err, errDetached) {
				return err
			}
			if code := <-status; code != 0 {
				return &StatusError{Code: code}
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.SetInterspersed(false)
	f.BoolVar(&rm, "rm", false, "Automatically remove the container when it exits")
	f.BoolVarP(&detach, "detach", "d", false, "Run container in background and print container ID")
	f.BoolVarP(&noTTY, "no-tty", "T", false, "Disable pseudo-TTY allocation (default: auto-detected)")
	f.BoolVarP(&tty, "tty", "t", true, "Allocate a pseudo-TTY")
	_ = f.MarkHidden("tty")
	f.StringArrayVar(&capAdd, "cap-add", nil, "Add Linux capabilities")
	f.StringArrayVar(&capDrop, "cap-drop", nil, "Drop Linux capabilities")
	f.StringArray("env-from-file", nil, "Set environment variables from file")
	f.StringVar(&pull, "pull", "policy", `Pull image before running ("always"|"missing"|"never")`)
	f.BoolVarP(&quiet, "quiet", "q", false, "Don't print anything to STDOUT")
	f.BoolVar(&quietBuild, "quiet-build", false, "Suppress progress output from the build process")
	f.BoolVar(&quietPull, "quiet-pull", false, "Pull without printing progress information")
	f.BoolVar(&noRecreate, "no-recreate", false, "If dependent containers already exist, don't recreate them, even if their configuration diverged")
	f.BoolVar(&removeOrphans, "remove-orphans", false, "Remove containers for services not defined in the Compose file")
	// As docker compose: --volumes, --labels and --no-TTY are spellings of
	// --volume, --label and --no-tty.
	f.SetNormalizeFunc(func(_ *pflag.FlagSet, name string) pflag.NormalizedName {
		switch name {
		case "volumes":
			name = "volume"
		case "labels":
			name = "label"
		case "no-TTY":
			name = "no-tty"
		}
		return pflag.NormalizedName(name)
	})
	f.BoolVarP(&interactive, "interactive", "i", true, "Keep STDIN open even if not attached")
	f.BoolVar(&noDeps, "no-deps", false, "Don't start linked services")
	f.BoolVarP(&servicePorts, "service-ports", "P", false, "Run command with all service's ports enabled and mapped to the host")
	f.BoolVar(&useAliases, "use-aliases", false, "Use the service's network useAliases in the network(s) the container connects to")
	f.BoolVar(&build, "build", false, "Build image before starting container")
	f.StringArrayVarP(&env, "env", "e", nil, "Set environment variables")
	f.StringArrayVarP(&publish, "publish", "p", nil, "Publish a container's port(s) to the host")
	f.StringArrayVarP(&volumes, "volume", "v", nil, "Bind mount a volume")
	f.StringArrayVarP(&labels, "label", "l", nil, "Add or override a label")
	f.StringVar(&entrypoint, "entrypoint", "", "Override the entrypoint of the image")
	f.StringVarP(&user, "user", "u", "", "Run as specified username or uid")
	f.StringVarP(&workdir, "workdir", "w", "", "Working directory inside the container")
	f.StringVar(&name, "name", "", "Assign a name to the container")
	return cmd
}

// composeBuild builds the project's services that have a build section
// (of services, all when empty), each through the engine's BuildKit as
// `docker build` does, tagged <project>-<service> (and its build tags) and
// labelled as docker compose labels its images.
func (c *CLI) composeBuild(cmd *cobra.Command, o *composeFlags, p *types.Project, services []string, noCache, pull, quiet bool) error {
	progress := &compose.Plain{W: c.composeStatus(o)}
	for _, name := range p.ServiceNames() {
		svc := p.Services[name]
		if svc.Build == nil || len(services) > 0 && !slices.Contains(services, name) {
			continue
		}
		b := svc.Build
		image := compose.ImageName(svc, p.Name)
		bo := buildOptions{network: "default", call: "build", progress: o.progress, quiet: quiet}
		if b.DockerfileInline != "" {
			// The inline Dockerfile is a file of its own for the build.
			dir, err := os.MkdirTemp("", "compose-inline")
			if err != nil {
				return err
			}
			defer os.RemoveAll(dir)
			bo.file = filepath.Join(dir, "Dockerfile")
			if err := os.WriteFile(bo.file, []byte(b.DockerfileInline), 0o600); err != nil {
				return err
			}
		}
		if bo.progress == "" || bo.progress == "tty" {
			bo.progress = "auto"
		}
		if b.Dockerfile != "" && b.DockerfileInline == "" {
			bo.file = b.Dockerfile
			if !strings.HasPrefix(b.Dockerfile, "/") {
				bo.file = b.Context + "/" + b.Dockerfile
			}
		}
		bo.tags = append(append([]string(nil), b.Tags...), image)
		for _, k := range slices.Sorted(maps.Keys(b.Args)) {
			if v := b.Args[k]; v != nil {
				bo.buildArgs = append(bo.buildArgs, k+"="+*v)
			} else {
				bo.buildArgs = append(bo.buildArgs, k)
			}
		}
		labels := map[string]string{}
		for k, v := range b.Labels {
			labels[k] = v
		}
		labels[compose.VersionLabel] = compose.Version
		labels[compose.ProjectLabel] = p.Name
		labels[compose.ServiceLabel] = name
		for _, k := range slices.Sorted(maps.Keys(labels)) {
			bo.labels = append(bo.labels, k+"="+labels[k])
		}
		bo.target = b.Target
		if b.Network != "" {
			bo.network = b.Network
		}
		if b.ShmSize != 0 {
			bo.shmSize = strconv.FormatInt(int64(b.ShmSize), 10)
		}
		bo.platforms = b.Platforms
		bo.cacheFrom, bo.cacheTo = b.CacheFrom, b.CacheTo
		for _, sec := range b.Secrets {
			def, ok := p.Secrets[sec.Source]
			switch {
			case !ok:
				return fmt.Errorf("service %q: secret %q is not defined", name, sec.Source)
			case def.Environment != "":
				bo.secrets = append(bo.secrets, "id="+sec.Source+",env="+def.Environment)
			default:
				bo.secrets = append(bo.secrets, "id="+sec.Source+",src="+def.File)
			}
		}
		for _, k := range b.SSH {
			if k.Path == "" {
				bo.ssh = append(bo.ssh, k.ID)
			} else {
				bo.ssh = append(bo.ssh, k.ID+"="+k.Path)
			}
		}
		for host, ips := range b.ExtraHosts {
			for _, ip := range ips {
				bo.addHosts = append(bo.addHosts, host+"="+ip)
			}
		}
		bo.noCache = noCache || b.NoCache
		bo.pull = pull || b.Pull
		progress.Event(compose.Event{ID: "Image " + image, Text: "Building"})
		if err := c.runBuild(cmd, bo, b.Context); err != nil {
			return err
		}
		progress.Event(compose.Event{ID: "Image " + image, Text: "Built"})
	}
	return nil
}

func (c *CLI) composeBuildCommand(o *composeFlags) *cobra.Command {
	var noCache, pull, quiet bool
	var buildArgs []string
	cmd := &cobra.Command{
		Use:   "build [OPTIONS] [SERVICE...]",
		Short: "Build or rebuild services",
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := o.load(cmd, args)
			if err != nil {
				return err
			}
			// --build-arg overrides each service's args, a name alone
			// taking its value from the project's environment, as docker
			// compose's build does.
			if len(buildArgs) > 0 {
				for name, svc := range p.Services {
					if svc.Build == nil {
						continue
					}
					b := *svc.Build
					b.Args = maps.Clone(b.Args)
					if b.Args == nil {
						b.Args = types.MappingWithEquals{}
					}
					for _, arg := range buildArgs {
						k, v, ok := strings.Cut(arg, "=")
						if !ok {
							if env, found := p.Environment[k]; found {
								v, ok = env, true
							}
						}
						if ok {
							b.Args[k] = &v
						} else {
							b.Args[k] = nil
						}
					}
					svc.Build = &b
					p.Services[name] = svc
				}
			}
			return c.composeBuild(cmd, o, p, args, noCache, pull, quiet)
		},
	}
	f := cmd.Flags()
	f.BoolVar(&noCache, "no-cache", false, "Do not use cache when building the image")
	f.BoolVar(&pull, "pull", false, "Always attempt to pull a newer version of the image")
	f.BoolVarP(&quiet, "quiet", "q", false, "Suppress the build output")
	f.StringArrayVar(&buildArgs, "build-arg", nil, "Set build-time variables for services")
	f.String("builder", "", "Set builder to use")
	f.Bool("check", false, "Check build configuration")
	f.StringP("memory", "m", "", "Set memory limit for the build container. Not supported by BuildKit.")
	f.Bool("print", false, "Print equivalent bake file")
	f.String("provenance", "", `Add a provenance attestation`)
	f.Bool("push", false, "Push service images")
	f.String("sbom", "", `Add a SBOM attestation`)
	f.String("ssh", "", "Set SSH authentications used when building service images. (use 'default' for using your default SSH Agent)")
	f.Bool("with-dependencies", false, "Also build dependencies (transitively)")
	return cmd
}
