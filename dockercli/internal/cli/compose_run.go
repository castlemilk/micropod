package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/distribution/reference"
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
	var progress compose.Progress = &compose.Plain{W: c.streams.Err}
	if o.progress == "quiet" {
		progress = compose.Quiet{}
	}
	s := &compose.Service{Engine: client, Progress: progress,
		Warn: func(format string, args ...any) { c.composeWarn(format, args...) },
		Pull: func(ctx context.Context, image, platform string) error {
			return c.composePull(ctx, client, progress, image, platform)
		},
	}
	return s, client, nil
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
			Error string `json:"error"`
		}
		if err := dec.Decode(&m); err == io.EOF {
			break
		} else if err != nil {
			return err
		}
		if m.Error != "" {
			return withAuthHint(errors.New(m.Error), hint)
		}
	}
	progress.Event(compose.Event{ID: "Image " + image, Text: "Pulled"})
	return nil
}

// projectOrName is the project a command addresses: loaded from its files,
// or (for commands that need only the name: down, ps, stop, …) just the
// name, from -p or COMPOSE_PROJECT_NAME, when there is no compose file.
func (o *composeFlags) projectOrName(cmd *cobra.Command, services []string) (*types.Project, error) {
	p, err := o.load(cmd, services, cli.WithDiscardEnvFile, cli.WithoutEnvironmentResolution)
	if err == nil {
		return p, nil
	}
	name := o.ProjectName
	if name == "" {
		for _, kv := range Environ() {
			if v, ok := strings.CutPrefix(kv, "COMPOSE_PROJECT_NAME="); ok {
				name = v
			}
		}
	}
	if name != "" && len(o.Files) == 0 {
		return &types.Project{Name: name}, nil
	}
	return nil, err
}

func timeoutFlag(cmd *cobra.Command, v int) *int {
	if !cmd.Flags().Changed("timeout") {
		return nil
	}
	return &v
}

func (c *CLI) composeUpCommand(o *composeFlags) *cobra.Command {
	var detach, forceRecreate, noRecreate, removeOrphans, noStart, build, noBuild bool
	var abortOnExit, noLogPrefix bool
	var pull, exitCodeFrom string
	var timeout int
	cmd := &cobra.Command{
		Use:   "up [OPTIONS] [SERVICE...]",
		Short: "Create and start containers",
		RunE: func(cmd *cobra.Command, args []string) error {
			if exitCodeFrom != "" {
				abortOnExit = true
			}
			if detach && abortOnExit {
				return errors.New("--abort-on-container-exit and --detach are incompatible")
			}
			if forceRecreate && noRecreate {
				return errors.New("--force-recreate and --no-recreate are incompatible")
			}
			p, err := o.load(cmd, args)
			if err != nil {
				return err
			}
			s, client, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			s.Build = func(_ context.Context, service string) error {
				if noBuild {
					return fmt.Errorf("service %q has no image to run, and --no-build forbids building it", service)
				}
				return c.composeBuild(cmd, o, p, []string{service}, false, false, false)
			}
			if build && !noBuild {
				if err := c.composeBuild(cmd, o, p, args, false, false, false); err != nil {
					return err
				}
			}
			uo := compose.UpOptions{Services: args, ForceRecreate: forceRecreate,
				NoRecreate: noRecreate, RemoveOrphans: removeOrphans, NoStart: noStart,
				Timeout: timeoutFlag(cmd, timeout), Pull: pull}
			if detach || noStart {
				return s.Up(cmd.Context(), p, uo)
			}
			return c.composeAttached(context.WithoutCancel(cmd.Context()), s, client, p, uo,
				attachOptions{abortOnExit: abortOnExit, exitCodeFrom: exitCodeFrom, noPrefix: noLogPrefix,
					timeout: timeoutFlag(cmd, timeout)})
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
	f.StringVar(&exitCodeFrom, "exit-code-from", "", "Return the exit code of the selected service container. Implies --abort-on-container-exit")
	f.BoolVar(&noLogPrefix, "no-log-prefix", false, "Don't print prefix in logs")
	return cmd
}

func (c *CLI) composeDownCommand(o *composeFlags) *cobra.Command {
	var removeOrphans, volumes bool
	var rmi string
	var timeout int
	cmd := &cobra.Command{
		Use:   "down [OPTIONS] [SERVICES]",
		Short: "Stop and remove containers, networks",
		RunE: func(cmd *cobra.Command, args []string) error {
			if rmi != "" {
				return fmt.Errorf("`docker compose down --rmi` is not supported yet")
			}
			p, err := o.projectOrName(cmd, nil)
			if err != nil {
				return err
			}
			s, _, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			return s.Down(cmd.Context(), p, compose.DownOptions{RemoveOrphans: removeOrphans, Volumes: volumes,
				Timeout: timeoutFlag(cmd, timeout)})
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
	var timeout int
	var signal string
	cmd := &cobra.Command{
		Use:   name + " [SERVICE...]",
		Short: short,
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := o.projectOrName(cmd, args)
			if err != nil {
				return err
			}
			s, _, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			q := url.Values{}
			if t := timeoutFlag(cmd, timeout); t != nil {
				q.Set("t", strconv.Itoa(*t))
			}
			if signal != "" {
				q.Set("signal", signal)
			}
			return s.Lifecycle(cmd.Context(), p, args, name, q)
		},
	}
	switch name {
	case "stop", "restart":
		cmd.Flags().IntVarP(&timeout, "timeout", "t", 0, "Specify a shutdown timeout in seconds")
	case "kill":
		cmd.Flags().StringVarP(&signal, "signal", "s", "SIGKILL", "SIGNAL to send to the container")
		cmd.Flags().Bool("remove-orphans", false, "Remove containers for services not defined in the Compose file")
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
			if !force {
				return fmt.Errorf("`docker compose rm` without -f (its confirmation) is not supported yet")
			}
			fmt.Fprintf(c.streams.Out, "Going to remove %s\n", strings.Join(names, ", "))
			return s.Remove(cmd.Context(), gone, volumes, nil)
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
			list, err := s.Containers(cmd.Context(), p.Name, all || len(status) > 0)
			if err != nil {
				return err
			}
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
				rows = append(rows, composePsRow{c: ct, exitCode: inspect.State.ExitCode})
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
}

func (r composePsRow) ports() string {
	var ports []portSummary
	for _, p := range r.c.Ports {
		ports = append(ports, portSummary{IP: p.IP, PrivatePort: uint16(p.PrivatePort), PublicPort: uint16(p.PublicPort), Type: p.Type})
	}
	return displayablePorts(ports)
}

func (r composePsRow) json(project string) map[string]any {
	var pubs []map[string]any
	for _, p := range r.c.Ports {
		pubs = append(pubs, map[string]any{"URL": p.IP, "TargetPort": p.PrivatePort, "PublishedPort": p.PublicPort, "Protocol": p.Type})
	}
	if pubs == nil {
		pubs = []map[string]any{}
	}
	return map[string]any{"ID": r.c.ID, "Name": r.c.Name(), "Image": r.c.Image, "Command": strconv.Quote(r.c.Command),
		"Project": project, "Service": r.c.Service(), "Created": r.c.Created, "State": r.c.State, "Status": r.c.Status,
		"ExitCode": r.exitCode, "Publishers": pubs, "Labels": r.c.Labels}
}

func (c *CLI) composeLsCommand() *cobra.Command {
	var all, quiet bool
	var format string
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
			projects, err := s.Projects(cmd.Context(), all)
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
	cmd.Flags().StringArray("filter", nil, "Filter output based on conditions provided")
	return cmd
}
