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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/errdefs"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/distribution/reference"
	units "github.com/docker/go-units"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/castlemilk/micropod/dockercli/internal/compose"
	"github.com/castlemilk/micropod/dockercli/internal/engine"
)

// composeService is the compose orchestration on the command's engine, its
// progress on stderr as docker compose shows it.
func (c *CLI) composeService(cmd *cobra.Command, o *composeFlags) (*compose.Service, *engine.Client, error) {
	client, _, err := c.api(cmd)
	if err != nil {
		return nil, nil, err
	}
	var progress compose.Progress = &compose.Plain{W: c.composeStatus(o)}
	if o.progress == "quiet" {
		progress = compose.Quiet{}
	}
	s := &compose.Service{Engine: client, Progress: progress, Info: c.composeStatus(o),
		Warn: func(format string, args ...any) { c.composeWarn(format, args...) },
		Pull: func(ctx context.Context, image, platform string) error {
			return c.composePull(ctx, client, progress, image, platform)
		},
	}
	return s, client, nil
}

// composeStatus is where docker compose shows its progress and notes:
// stderr, or stdout with COMPOSE_STATUS_STDOUT.
func (c *CLI) composeStatus(o *composeFlags) io.Writer {
	if o.statusToStdout {
		return c.streams.Out
	}
	return c.streams.Err
}

// composeConfirm asks as docker compose asks: on a terminal "msg [y/N]: "
// until y or n (Enter is no); on a pipe msg alone, and one line read.
func (c *CLI) composeConfirm(msg string) bool {
	in := bufio.NewReader(c.streams.In)
	if f, ok := c.streams.In.(interface{ Fd() uintptr }); ok && term.IsTerminal(int(f.Fd())) {
		for {
			fmt.Fprint(c.streams.Out, msg+" [y/N]: ")
			line, err := in.ReadString('\n')
			switch strings.ToLower(strings.TrimSpace(line)) {
			case "y", "yes":
				return true
			case "", "n", "no":
				return false
			}
			if err != nil {
				return false
			}
		}
	}
	fmt.Fprint(c.streams.Out, msg)
	var answer string
	_, _ = fmt.Fscanln(in, &answer)
	switch strings.ToLower(answer) {
	case "1", "t", "true", "y", "yes":
		return true
	}
	return false
}

// composeWarn prints a warning as docker compose logs one: logrus's text
// form, with the time when stderr is no terminal.
func (c *CLI) composeWarn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if f, ok := c.streams.Err.(interface{ Fd() uintptr }); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprintf(c.streams.Err, "WARN[0000] %s \n", msg)
		return
	}
	fmt.Fprintf(c.streams.Err, "time=%q level=warning msg=%q\n", Now().Format(time.RFC3339), msg)
}

// composePull pulls image with the registry login rule of every pull.
func (c *CLI) composePull(ctx context.Context, client *engine.Client, progress compose.Progress, image, platform string) error {
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return err
	}
	q := url.Values{"fromImage": {named.Name()}, "tag": {apiTag(named)}}
	if platform != "" {
		q.Set("platform", platform)
	}
	progress.Event(compose.Event{ID: "Image " + image, Text: "Pulling"})
	resp, hint, err := c.registryRequest(ctx, client, domainOf(image), "POST", "/images/create", q, nil, nil)
	if err != nil {
		return withAuthHint(err, hint)
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var m struct {
			ID             string `json:"id"`
			Status         string `json:"status"`
			Error          string `json:"error"`
			ProgressDetail *struct {
				Current int64 `json:"current"`
			} `json:"progressDetail"`
		}
		if err := dec.Decode(&m); err == io.EOF {
			break
		} else if err != nil {
			return err
		}
		if m.Error != "" {
			return withAuthHint(errors.New(m.Error), hint)
		}
		// A layer's progress, as docker compose shows it.
		if m.ID != "" && m.ProgressDetail != nil {
			progress.Event(compose.Event{ID: m.ID, Text: m.Status, Details: units.HumanSize(float64(m.ProgressDetail.Current))})
		}
	}
	progress.Event(compose.Event{ID: "Image " + image, Text: "Pulled"})
	return nil
}

// projectOrName is the project a command addresses: loaded from its files,
// or (for commands that need only the name: down, ps, stop, …) just the
// name, from -p or COMPOSE_PROJECT_NAME, when there is no compose file.
// projectOrName is docker compose's projectOrName: the project its files
// describe, or (no file named, -p or COMPOSE_PROJECT_NAME given) only its
// name, for the commands that act on what the engine has (label mode).
func (o *composeFlags) projectOrName(cmd *cobra.Command, services []string) (*types.Project, error) {
	env := ""
	explicit := len(o.Files) > 0
	for _, kv := range Environ() {
		if v, ok := strings.CutPrefix(kv, "COMPOSE_PROJECT_NAME="); ok {
			env = v
		}
		if v, ok := strings.CutPrefix(kv, "COMPOSE_FILE="); ok && v != "" {
			explicit = true
		}
	}
	if o.ProjectName != "" && !explicit {
		return &types.Project{Name: o.ProjectName}, nil
	}
	p, err := o.load(cmd, services, cli.WithDiscardEnvFile, cli.WithoutEnvironmentResolution)
	if err == nil {
		return p, nil
	}
	// A file that loads and only fails the selection of a service is not
	// an unreadable file: stop can still reach the container of a service
	// removed from it.
	selection := strings.Contains(err.Error(), "no such service")
	if explicit && !selection {
		return nil, err
	}
	fallback := env
	if o.ProjectName != "" {
		if len(o.Files) > 0 {
			return nil, err
		}
		fallback = o.ProjectName
	}
	if fallback == "" {
		return nil, err
	}
	if !errdefs.IsNotFoundError(err) && !selection {
		o.warn("compose file found but could not be loaded (%s) — falling back to label-based mode for project %q", err, fallback)
	}
	return &types.Project{Name: fallback}, nil
}

// removeOrphansFromEnv is docker compose's: COMPOSE_REMOVE_ORPHANS when
// --remove-orphans is not given.
func removeOrphansFromEnv(cmd *cobra.Command, current bool) bool {
	if cmd.Flags().Changed("remove-orphans") {
		return current
	}
	for _, kv := range Environ() {
		if v, ok := strings.CutPrefix(kv, "COMPOSE_REMOVE_ORPHANS="); ok {
			return truthy(v)
		}
	}
	return false
}

// resolveIgnoreOrphans is docker compose's: COMPOSE_IGNORE_ORPHANS (from
// the project's environment) silences the orphan warning, and cannot go
// with --remove-orphans.
func resolveIgnoreOrphans(p *types.Project, removeOrphans bool) (bool, error) {
	ignore := truthy(p.Environment["COMPOSE_IGNORE_ORPHANS"])
	if ignore && removeOrphans {
		return false, errors.New("cannot combine COMPOSE_IGNORE_ORPHANS and --remove-orphans")
	}
	return ignore, nil
}

// truthy is strconv.ParseBool's true, as docker compose reads its
// variables.
func truthy(v string) bool {
	b, err := strconv.ParseBool(v)
	return err == nil && b
}

// composeQuietPull pulls with no progress (up and create --quiet-pull).
func (c *CLI) composeQuietPull(cmd *cobra.Command, o *composeFlags) func(ctx context.Context, image, platform string) error {
	return func(ctx context.Context, image, platform string) error {
		client, _, err := c.api(cmd)
		if err != nil {
			return err
		}
		return c.composePull(ctx, client, compose.Quiet{}, image, platform)
	}
}

func timeoutFlag(cmd *cobra.Command, v int) *int {
	if !cmd.Flags().Changed("timeout") {
		return nil
	}
	return &v
}

func (c *CLI) composeUpCommand(o *composeFlags) *cobra.Command {
	var detach, forceRecreate, noRecreate, removeOrphans, noStart, build, noBuild bool
	var abortOnExit, abortOnFailure, noLogPrefix, wait, noDeps, watch bool
	var recreateDeps, renewAnon, quietPull, quietBuild, menu bool
	var pull, exitCodeFrom string
	var timeout, waitTimeout int
	var scale []string
	cmd := &cobra.Command{
		Use:   "up [OPTIONS] [SERVICE...]",
		Short: "Create and start containers",
		RunE: func(cmd *cobra.Command, args []string) error {
			// docker compose's checks, in its order.
			if waitTimeout < 0 {
				return errors.New("--wait-timeout must be a non-negative integer")
			}
			if exitCodeFrom != "" && !abortOnFailure {
				abortOnExit = true
			}
			if abortOnExit && abortOnFailure {
				return errors.New("--abort-on-container-failure cannot be combined with --abort-on-container-exit")
			}
			if build && noBuild {
				return errors.New("--build and --no-build are incompatible")
			}
			if (detach || wait) && (abortOnExit || abortOnFailure || watch) {
				if wait {
					return errors.New("--wait cannot be combined with --abort-on-container-exit, --abort-on-container-failure, --attach, --attach-dependencies or --watch")
				}
				return errors.New("--detach cannot be combined with --abort-on-container-exit, --abort-on-container-failure, --attach, --attach-dependencies or --watch")
			}
			if renewAnon && noRecreate {
				return errors.New("--no-recreate and --renew-anon-volumes are incompatible")
			}
			if forceRecreate && noRecreate {
				return errors.New("--force-recreate and --no-recreate are incompatible")
			}
			if recreateDeps && noRecreate {
				return errors.New("--always-recreate-deps and --no-recreate are incompatible")
			}
			if menu {
				return errors.New("`docker compose up --menu` is not supported yet")
			}
			if wait {
				detach = true
			}
			removeOrphans = removeOrphansFromEnv(cmd, removeOrphans)
			p, err := o.load(cmd, nil)
			if err != nil {
				return err
			}
			ignoreOrphans, err := resolveIgnoreOrphans(p, removeOrphans)
			if err != nil {
				return err
			}
			if len(args) > 0 {
				if noDeps {
					p, err = p.WithSelectedServices(args, types.IgnoreDependencies)
				} else {
					p, err = p.WithSelectedServices(args)
				}
				if err != nil {
					return err
				}
			}
			if err := applyScale(p, scale); err != nil {
				return err
			}
			s, client, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			if quietPull {
				s.Pull = c.composeQuietPull(cmd, o)
			}
			s.Build = func(_ context.Context, service string) error {
				if noBuild {
					return fmt.Errorf("service %q has no image to run, and --no-build forbids building it", service)
				}
				return c.composeBuild(cmd, o, p, []string{service}, false, false, quietBuild)
			}
			if build && !noBuild {
				if err := c.composeBuild(cmd, o, p, args, false, false, quietBuild); err != nil {
					return err
				}
			}
			uo := compose.UpOptions{Services: args, ForceRecreate: forceRecreate, AlwaysRecreateDeps: recreateDeps,
				NoRecreate: noRecreate, RenewAnonVolumes: renewAnon, RemoveOrphans: removeOrphans,
				IgnoreOrphans: ignoreOrphans, NoStart: noStart, Timeout: timeoutFlag(cmd, timeout), Pull: pull}
			if noDeps {
				uo.Services = nil // the project holds only the named services
			}
			if detach || noStart {
				if err := s.Up(cmd.Context(), p, uo); err != nil || !wait || noStart {
					return err
				}
				names := args
				if len(names) == 0 || noDeps {
					names = p.ServiceNames()
				}
				return s.Wait(cmd.Context(), p, order(p, names), time.Duration(waitTimeout)*time.Second)
			}
			return c.composeAttached(context.WithoutCancel(cmd.Context()), s, client, p, uo,
				attachOptions{abortOnExit: abortOnExit, abortOnFailure: abortOnFailure, exitCodeFrom: exitCodeFrom,
					noPrefix: noLogPrefix, timeout: timeoutFlag(cmd, timeout)})
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&detach, "detach", "d", false, "Detached mode: Run containers in the background")
	f.BoolVar(&forceRecreate, "force-recreate", false, "Recreate containers even if their configuration and image haven't changed")
	f.BoolVar(&noRecreate, "no-recreate", false, "If containers already exist, don't recreate them. Incompatible with --force-recreate.")
	f.BoolVar(&removeOrphans, "remove-orphans", false, "Remove containers for services not defined in the Compose file")
	f.BoolVar(&noStart, "no-start", false, "Don't start the services after creating them")
	f.BoolVar(&build, "build", false, "Build images before starting containers")
	f.BoolVar(&noBuild, "no-build", false, "Don't build an image, even if it's policy")
	f.StringVar(&pull, "pull", "policy", `Pull image before running ("always"|"missing"|"never")`)
	f.IntVarP(&timeout, "timeout", "t", 0, "Use this timeout in seconds for container shutdown when attached or when containers are already running")
	f.BoolVar(&abortOnExit, "abort-on-container-exit", false, "Stops all containers if any container was stopped. Incompatible with -d")
	f.BoolVar(&abortOnFailure, "abort-on-container-failure", false, "Stops all containers if any container exited with failure. Incompatible with -d")
	f.StringVar(&exitCodeFrom, "exit-code-from", "", "Return the exit code of the selected service container. Implies --abort-on-container-exit")
	f.BoolVar(&noLogPrefix, "no-log-prefix", false, "Don't print prefix in logs")
	f.BoolVar(&wait, "wait", false, "Wait for services to be running|healthy. Implies detached mode.")
	f.IntVar(&waitTimeout, "wait-timeout", 0, "Maximum duration in seconds to wait for the project to be running|healthy")
	f.BoolVar(&noDeps, "no-deps", false, "Don't start linked services")
	f.StringArrayVar(&scale, "scale", nil, "Scale SERVICE to NUM instances. Overrides the `scale` setting in the Compose file if present.")
	f.BoolVarP(&watch, "watch", "w", false, "Watch source code and rebuild/refresh containers when files are updated.")
	f.BoolVar(&quietPull, "quiet-pull", false, "Pull without printing progress information")
	f.BoolVar(&quietBuild, "quiet-build", false, "Suppress the build output")
	f.StringArray("attach", nil, "Restrict attaching to the specified services. Incompatible with --attach-dependencies.")
	f.StringArray("no-attach", nil, "Do not attach (stream logs) to the specified services")
	f.Bool("attach-dependencies", false, "Automatically attach to log output of dependent services")
	f.BoolVar(&recreateDeps, "always-recreate-deps", false, "Recreate dependent containers. Incompatible with --no-recreate.")
	f.BoolVarP(&renewAnon, "renew-anon-volumes", "V", false, "Recreate anonymous volumes instead of retrieving data from the previous containers")
	f.Bool("timestamps", false, "Show timestamps")
	f.Bool("no-color", false, "Produce monochrome output")
	f.BoolP("yes", "y", false, `Assume "yes" as answer to all prompts and run non-interactively`)
	f.BoolVar(&menu, "menu", false, "Enable interactive shortcuts when running attached. Incompatible with --detach.")
	return cmd
}

// order is the services, each after what it depends on.
func order(p *types.Project, names []string) []string {
	var out []string
	var visit func(string)
	visit = func(name string) {
		if slices.Contains(out, name) {
			return
		}
		if svc, ok := p.Services[name]; ok {
			for _, dep := range slices.Sorted(maps.Keys(svc.DependsOn)) {
				visit(dep)
			}
			out = append(out, name)
		}
	}
	for _, name := range names {
		visit(name)
	}
	return out
}

func (c *CLI) composeDownCommand(o *composeFlags) *cobra.Command {
	var removeOrphans, volumes bool
	var rmi string
	var timeout int
	cmd := &cobra.Command{
		Use:   "down [OPTIONS] [SERVICES]",
		Short: "Stop and remove containers, networks",
		RunE: func(cmd *cobra.Command, args []string) error {
			if rmi != "" && rmi != "local" && rmi != "all" {
				return fmt.Errorf("invalid value for --rmi: %q", rmi)
			}
			p, err := o.projectOrName(cmd, args)
			if err != nil {
				return err
			}
			s, _, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			removeOrphans = removeOrphansFromEnv(cmd, removeOrphans)
			return s.Down(cmd.Context(), p, compose.DownOptions{RemoveOrphans: removeOrphans, Volumes: volumes,
				Timeout: timeoutFlag(cmd, timeout), Images: rmi, Services: args})
		},
	}
	f := cmd.Flags()
	f.BoolVar(&removeOrphans, "remove-orphans", false, "Remove containers for services not defined in the Compose file")
	f.BoolVarP(&volumes, "volumes", "v", false, "Remove named volumes declared in the \"volumes\" section of the Compose file and anonymous volumes attached to containers")
	f.StringVar(&rmi, "rmi", "", `Remove images used by services. "local" remove only images that don't have a custom tag ("local"|"all")`)
	f.IntVarP(&timeout, "timeout", "t", 0, "Specify a shutdown timeout in seconds")
	return cmd
}

// composeLifecycleCommand is start, stop, restart, kill, pause, unpause.
func (c *CLI) composeLifecycleCommand(o *composeFlags, name, short string) *cobra.Command {
	var timeout, waitTimeout int
	var signal string
	var noDeps, wait, removeOrphans bool
	cmd := &cobra.Command{
		Use:   name + " [SERVICE...]",
		Short: short,
		RunE: func(cmd *cobra.Command, args []string) error {
			// restart loads the whole project (it restarts what depends
			// on the services too); the others, the services and what
			// they depend on, as docker compose does.
			load := args
			if name == "restart" {
				load = nil
			}
			p, err := o.projectOrName(cmd, load)
			if err != nil {
				return err
			}
			if name == "restart" && len(p.Services) > 0 && len(args) > 0 {
				for _, svc := range args {
					_, enabled := p.Services[svc]
					_, disabled := p.DisabledServices[svc]
					if !enabled && !disabled && !strings.ContainsAny(svc, "*?[") {
						if _, job := p.AllJobs()[svc]; job {
							return fmt.Errorf("job %q can only be triggered with \"docker compose run\"", svc)
						}
						return fmt.Errorf("no such service: %s", svc)
					}
				}
				if p, err = p.WithServicesEnabled(args...); err != nil {
					return err
				}
			}
			s, _, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			if name == "start" && len(p.Services) > 0 {
				if err := s.Start(cmd.Context(), p); err != nil {
					return err
				}
				if !wait {
					return nil
				}
				return s.Wait(cmd.Context(), p, order(p, p.ServiceNames()), time.Duration(waitTimeout)*time.Second)
			}
			q := url.Values{}
			if t := timeoutFlag(cmd, timeout); t != nil {
				q.Set("t", strconv.Itoa(*t))
			}
			if signal != "" {
				q.Set("signal", signal)
			}
			if name == "kill" {
				removeOrphans = removeOrphansFromEnv(cmd, removeOrphans)
			}
			return s.Lifecycle(cmd.Context(), p, args, name, q, compose.LifecycleOptions{NoDeps: noDeps,
				RemoveOrphans: removeOrphans})
		},
	}
	switch name {
	case "start":
		cmd.Flags().BoolVar(&wait, "wait", false, "Wait for services to be running|healthy. Implies detached mode.")
		cmd.Flags().IntVar(&waitTimeout, "wait-timeout", 0, "Maximum duration in seconds to wait for the project to be running|healthy")
	case "stop":
		cmd.Flags().IntVarP(&timeout, "timeout", "t", 0, "Specify a shutdown timeout in seconds")
	case "restart":
		cmd.Flags().IntVarP(&timeout, "timeout", "t", 0, "Specify a shutdown timeout in seconds")
		cmd.Flags().BoolVar(&noDeps, "no-deps", false, "Don't restart dependent services")
	case "kill":
		cmd.Flags().StringVarP(&signal, "signal", "s", "SIGKILL", "SIGNAL to send to the container")
		cmd.Flags().BoolVar(&removeOrphans, "remove-orphans", false, "Remove containers for services not defined in the Compose file")
	}
	return cmd
}

func (c *CLI) composeRmCommand(o *composeFlags) *cobra.Command {
	var force, stop, volumes bool
	cmd := &cobra.Command{
		Use:   "rm [OPTIONS] [SERVICE...]",
		Short: "Removes stopped service containers",
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := o.projectOrName(cmd, args)
			if err != nil {
				return err
			}
			s, _, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			gone, err := s.Removal(cmd.Context(), p.Name, args, stop)
			if err != nil {
				return err
			}
			if len(gone) == 0 {
				fmt.Fprintln(c.streams.Err, "No stopped containers")
				return nil
			}
			var names []string
			for _, ct := range gone {
				names = append(names, ct.Name())
			}
			msg := "Going to remove " + strings.Join(names, ", ")
			if force {
				fmt.Fprintln(c.streams.Out, msg)
			} else if !c.composeConfirm(msg) {
				return nil
			}
			return s.Remove(cmd.Context(), gone, volumes, force, nil)
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Don't ask to confirm removal")
	cmd.Flags().BoolVarP(&stop, "stop", "s", false, "Stop the containers, if required, before removing")
	cmd.Flags().BoolVarP(&volumes, "volumes", "v", false, "Remove any anonymous volumes attached to containers")
	return cmd
}

func (c *CLI) composePsCommand(o *composeFlags) *cobra.Command {
	var all, quiet, services, orphans bool
	var format string
	var status []string
	cmd := &cobra.Command{
		Use:   "ps [OPTIONS] [SERVICE...]",
		Short: "List containers",
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := o.projectOrName(cmd, nil)
			if err != nil {
				return err
			}
			s, client, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			every := all || len(status) > 0
			// --orphans=false: only the services the file declares.
			names := args
			if len(p.Services) > 0 && len(names) == 0 && !orphans {
				names = p.ServiceNames()
			}
			list, err := s.List(cmd.Context(), p.Name, every, !every, names...)
			if err != nil {
				return err
			}
			slices.SortStableFunc(list, func(a, b compose.Container) int { return strings.Compare(a.Name(), b.Name()) })
			var rows []composePsRow
			for _, ct := range list {
				if len(args) > 0 && !slices.Contains(args, ct.Service()) {
					continue
				}
				if len(status) > 0 && !slices.Contains(status, ct.State) {
					continue
				}
				var inspect struct {
					State struct {
						ExitCode int
						Health   *struct{ Status string }
					}
				}
				if err := client.GetJSON(cmd.Context(), "/containers/"+ct.ID+"/json", nil, &inspect); err != nil {
					return err
				}
				health := ""
				if inspect.State.Health != nil {
					health = inspect.State.Health.Status
				}
				rows = append(rows, composePsRow{c: ct, exitCode: inspect.State.ExitCode, health: health})
			}
			out := c.streams.Out
			switch {
			case quiet:
				for _, r := range rows {
					fmt.Fprintln(out, r.c.ID)
				}
				return nil
			case services:
				seen := map[string]bool{}
				for _, r := range rows {
					if !seen[r.c.Service()] {
						seen[r.c.Service()] = true
						fmt.Fprintln(out, r.c.Service())
					}
				}
				return nil
			case format == "json":
				for _, r := range rows {
					data, _ := json.Marshal(r.json(p.Name))
					fmt.Fprintln(out, string(data))
				}
				return nil
			case format != "" && format != "table":
				return fmt.Errorf("`docker compose ps --format %s` is not supported yet", format)
			}
			w := tabwriter.NewWriter(out, 10, 1, 3, ' ', 0)
			fmt.Fprintln(w, "NAME\tIMAGE\tCOMMAND\tSERVICE\tCREATED\tSTATUS\tPORTS")
			for _, r := range rows {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.c.Name(), r.c.Image, strconv.Quote(ellipsis(r.c.Command, 20)),
					r.c.Service(), since(time.Unix(r.c.Created, 0)), r.c.Status, r.ports())
			}
			return w.Flush()
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&all, "all", "a", false, "Show all stopped containers (including those created by the run command)")
	f.BoolVarP(&quiet, "quiet", "q", false, "Only display IDs")
	f.BoolVar(&services, "services", false, "Display services")
	f.BoolVar(&orphans, "orphans", true, "Include orphaned services (not declared by project)")
	f.StringVar(&format, "format", "table", "Format output using a custom template")
	f.StringArrayVar(&status, "status", nil, "Filter services by status. Values: [paused | restarting | removing | running | dead | created | exited]")
	return cmd
}

type composePsRow struct {
	c        compose.Container
	exitCode int
	health   string
}

func (r composePsRow) ports() string {
	var ports []portSummary
	for _, p := range r.c.Ports {
		ports = append(ports, portSummary{IP: p.IP, PrivatePort: uint16(p.PrivatePort), PublicPort: uint16(p.PublicPort), Type: p.Type})
	}
	return displayablePorts(ports)
}

// json is docker compose's ps --format json row (its formatter's fields).
func (r composePsRow) json(project string) map[string]any {
	pubs := []map[string]any{}
	for _, p := range r.c.Ports {
		pubs = append(pubs, map[string]any{"URL": p.IP, "TargetPort": p.PrivatePort, "PublishedPort": p.PublicPort, "Protocol": p.Type})
	}
	var labels []string
	for _, k := range slices.Sorted(maps.Keys(r.c.Labels)) {
		labels = append(labels, k+"="+r.c.Labels[k])
	}
	var mounts []string
	volumes := 0
	for _, m := range r.c.Mounts {
		if m.Type == "volume" {
			volumes++
			mounts = append(mounts, ellipsis(m.Name, 15))
		} else {
			mounts = append(mounts, ellipsis(m.Source, 15))
		}
	}
	created := time.Unix(r.c.Created, 0).UTC()
	// Truncated as docker compose's formatter truncates them (no
	// --no-trunc).
	return map[string]any{"Command": strconv.Quote(ellipsis(r.c.Command, 20)), "CreatedAt": created.Format("2006-01-02 15:04:05 -0700 MST"),
		"Engine": "", "ExitCode": r.exitCode, "Health": r.health, "ID": r.c.ID[:min(12, len(r.c.ID))], "Image": r.c.Image,
		"Labels": strings.Join(labels, ","), "LocalVolumes": strconv.Itoa(volumes), "Mounts": strings.Join(mounts, ","),
		"Name": r.c.Name(), "Names": r.c.Name(),
		"Networks": strings.Join(slices.Sorted(maps.Keys(r.c.NetworkSettings.Networks)), ","), "Ports": r.ports(),
		"Project": project, "Publishers": pubs, "RunningFor": since(created), "Service": r.c.Service(), "Size": "0B",
		"State": r.c.State, "Status": r.c.Status}
}

func (c *CLI) composeLsCommand() *cobra.Command {
	var all, quiet bool
	var format string
	var filters []string
	cmd := &cobra.Command{
		Use:   "ls [OPTIONS]",
		Short: "List running compose projects",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, _, err := c.api(cmd)
			if err != nil {
				return err
			}
			s := &compose.Service{Engine: client}
			// --filter name=REGEXP, the one filter docker compose's ls takes.
			var names []string
			for _, f := range filters {
				k, v, _ := strings.Cut(f, "=")
				if k != "name" {
					return errors.New("invalid filter '" + k + "'")
				}
				names = append(names, v)
			}
			projects, err := s.Projects(cmd.Context(), all)
			if len(names) > 0 && err == nil {
				projects = slices.DeleteFunc(projects, func(pr compose.ProjectSummary) bool {
					for _, n := range names {
						if n == pr.Name {
							return false
						}
						if ok, err := regexp.MatchString(n, pr.Name); err == nil && ok {
							return false
						}
					}
					return true
				})
			}
			if err != nil {
				return err
			}
			out := c.streams.Out
			switch {
			case quiet:
				for _, p := range projects {
					fmt.Fprintln(out, p.Name)
				}
				return nil
			case format == "json":
				type row struct{ Name, Status, ConfigFiles string }
				list := make([]row, 0, len(projects))
				for _, p := range projects {
					list = append(list, row{p.Name, p.Status, p.ConfigFiles})
				}
				data, _ := json.Marshal(list)
				fmt.Fprintln(out, string(data))
				return nil
			}
			w := tabwriter.NewWriter(out, 20, 1, 3, ' ', 0)
			fmt.Fprintln(w, "NAME\tSTATUS\tCONFIG FILES")
			for _, p := range projects {
				fmt.Fprintf(w, "%s\t%s\t%s\n", p.Name, p.Status, p.ConfigFiles)
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVarP(&all, "all", "a", false, "Show all stopped Compose projects")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "Only display project names")
	cmd.Flags().StringVar(&format, "format", "table", `Format the output. Values: [table | json]`)
	cmd.Flags().StringArrayVar(&filters, "filter", nil, "Filter output based on conditions provided")
	return cmd
}
