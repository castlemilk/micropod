package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/distribution/reference"
	units "github.com/docker/go-units"
	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/compose"
	"github.com/castlemilk/micropod/dockercli/internal/engine"
)

// composeCreateCommand is `compose create`: up without starting.
func (c *CLI) composeCreateCommand(o *composeFlags) *cobra.Command {
	var forceRecreate, noRecreate, removeOrphans, build, noBuild, quietPull bool
	var pull string
	var scale []string
	cmd := &cobra.Command{
		Use:   "create [OPTIONS] [SERVICE...]",
		Short: "Creates containers for a service",
		RunE: func(cmd *cobra.Command, args []string) error {
			if build && noBuild {
				return errors.New("--build and --no-build are incompatible")
			}
			if forceRecreate && noRecreate {
				return errors.New("--force-recreate and --no-recreate are incompatible")
			}
			removeOrphans = removeOrphansFromEnv(cmd, removeOrphans)
			p, err := o.load(cmd, args)
			if err != nil {
				return err
			}
			ignoreOrphans, err := resolveIgnoreOrphans(p, removeOrphans)
			if err != nil {
				return err
			}
			if err := applyScale(p, scale); err != nil {
				return err
			}
			s, _, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			if quietPull {
				s.Pull = c.composeQuietPull(cmd, o)
			}
			s.Build = func(_ context.Context, service string) error {
				return c.composeBuild(cmd, o, p, []string{service}, false, false, false)
			}
			if build && !noBuild {
				if err := c.composeBuild(cmd, o, p, args, false, false, false); err != nil {
					return err
				}
			}
			return s.Up(cmd.Context(), p, compose.UpOptions{Services: args, ForceRecreate: forceRecreate,
				NoRecreate: noRecreate, RemoveOrphans: removeOrphans, IgnoreOrphans: ignoreOrphans, NoStart: true, Pull: pull})
		},
	}
	f := cmd.Flags()
	f.BoolVar(&forceRecreate, "force-recreate", false, "Recreate containers even if their configuration and image haven't changed")
	f.BoolVar(&noRecreate, "no-recreate", false, "If containers already exist, don't recreate them. Incompatible with --force-recreate.")
	f.BoolVar(&removeOrphans, "remove-orphans", false, "Remove containers for services not defined in the Compose file")
	f.BoolVar(&build, "build", false, "Build images before starting containers")
	f.BoolVar(&noBuild, "no-build", false, "Don't build an image, even if it's policy")
	f.StringVar(&pull, "pull", "policy", `Pull image before running ("always"|"missing"|"never"|"build")`)
	f.StringArrayVar(&scale, "scale", nil, "Scale SERVICE to NUM instances. Overrides the `scale` setting in the Compose file if present.")
	f.BoolP("yes", "y", false, `Assume "yes" as answer to all prompts and run non-interactively`)
	f.BoolVar(&quietPull, "quiet-pull", false, "Pull without printing progress information")
	return cmd
}

// applyScale applies --scale service=n.
func applyScale(p *types.Project, scale []string) error {
	for _, s := range scale {
		name, n, ok := strings.Cut(s, "=")
		count, err := strconv.Atoi(n)
		if !ok || err != nil {
			return fmt.Errorf("invalid scale specifier: %s", s)
		}
		svc, ok := p.Services[name]
		if !ok {
			return fmt.Errorf("no such service: %s", name)
		}
		svc.Scale = &count
		if svc.Deploy != nil {
			deploy := *svc.Deploy
			deploy.Replicas = &count
			svc.Deploy = &deploy
		}
		p.Services[name] = svc
	}
	return nil
}

func (c *CLI) composeImagesCommand(o *composeFlags) *cobra.Command {
	var quiet bool
	var format string
	cmd := &cobra.Command{
		Use:   "images [OPTIONS] [SERVICE...]",
		Short: "List images used by the created containers",
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := o.projectOrName(cmd, nil)
			if err != nil {
				return err
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			var list []compose.Container
			if err := client.GetJSON(ctx, "/containers/json", composeLabels(true, compose.ProjectLabel+"="+p.Name), &list); err != nil {
				return err
			}
			type image struct {
				ID       string `json:"Id"`
				RepoTags []string
				Created  string
				Size     int64
				Os       string
				Arch     string `json:"Architecture"`
				Variant  string
			}
			images := map[string]image{}
			rows := map[string]string{} // container -> image name
			for _, ct := range list {
				if len(args) > 0 && !slices.Contains(args, ct.Service()) {
					continue
				}
				rows[ct.Name()] = ct.Image
				var img image
				if err := client.GetJSON(ctx, "/images/"+ct.Image+"/json", nil, &img); err != nil {
					// An image gone from under its container: the ID the
					// container keeps, as docker compose shows it.
					if !isNotFound(err) {
						return err
					}
					img = image{ID: ct.ImageID}
				}
				images[ct.Image] = img
			}
			out := c.streams.Out
			if quiet {
				var seen []string
				for _, name := range slices.Sorted(maps.Keys(rows)) {
					id := strings.TrimPrefix(images[rows[name]].ID, "sha256:")
					if !slices.Contains(seen, id) {
						seen = append(seen, id)
						fmt.Fprintln(out, id)
					}
				}
				return nil
			}
			platform := func(img image) string {
				if img.Os == "" {
					return "unknown"
				}
				p := img.Os + "/" + img.Arch
				if img.Variant != "" {
					p += "/" + img.Variant
				}
				return p
			}
			repoTag := func(name string) (string, string) {
				ref, err := reference.ParseNormalizedNamed(name)
				if err != nil {
					return "<none>", "<none>"
				}
				tag := "latest"
				if t, ok := ref.(reference.Tagged); ok {
					tag = t.Tag()
				}
				return reference.FamiliarName(ref), tag
			}
			if format == "json" {
				type row struct {
					ID            string  `json:"ID"`
					ContainerName string  `json:"ContainerName"`
					Repository    string  `json:"Repository"`
					Tag           string  `json:"Tag"`
					Platform      string  `json:"Platform"`
					Size          int64   `json:"Size"`
					Created       *string `json:"Created,omitempty"`
				}
				var list []row
				for _, name := range slices.Sorted(maps.Keys(rows)) {
					img := images[rows[name]]
					repo, tag := repoTag(rows[name])
					created := img.Created
					list = append(list, row{img.ID, name, repo, tag, platform(img), img.Size, &created})
				}
				data, _ := json.Marshal(list)
				fmt.Fprintln(out, string(data))
				return nil
			}
			w := tabwriter.NewWriter(out, 20, 1, 3, ' ', 0)
			fmt.Fprintln(w, "CONTAINER\tREPOSITORY\tTAG\tPLATFORM\tIMAGE ID\tSIZE\tCREATED")
			for _, name := range slices.Sorted(maps.Keys(rows)) {
				img := images[rows[name]]
				repo, tag := repoTag(rows[name])
				id := strings.TrimPrefix(img.ID, "sha256:")
				created := "N/A"
				if t, err := time.Parse(time.RFC3339Nano, img.Created); err == nil {
					created = since(t)
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", name, repo, tag, platform(img), id[:min(12, len(id))],
					units.HumanSizeWithPrecision(float64(img.Size), 3), created)
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "Only display IDs")
	cmd.Flags().StringVar(&format, "format", "table", "Format the output. Values: [table | json]")
	return cmd
}

// selected says whether a command given services (and --include-deps)
// acts on service name: every service when none is given; those given, and
// with deps what they depend on.
func selected(p *types.Project, services []string, deps bool, name string) bool {
	if len(services) == 0 {
		return true
	}
	if deps {
		return slices.Contains(order(p, services), name)
	}
	return slices.Contains(services, name)
}

// composeLabels is a list query of containers with labels.
func composeLabels(all bool, labels ...string) url.Values {
	set := map[string]bool{}
	for _, l := range labels {
		set[l] = true
	}
	data, _ := json.Marshal(map[string]map[string]bool{"label": set})
	q := url.Values{"filters": {string(data)}}
	if all {
		q.Set("all", "1")
	}
	return q
}

func (c *CLI) composeTopCommand(o *composeFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "top [SERVICES...]",
		Short: "Display the running processes",
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := o.projectOrName(cmd, nil)
			if err != nil {
				return err
			}
			s, client, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			list, err := s.List(cmd.Context(), p.Name, false, false)
			if err != nil {
				return err
			}
			list = slices.DeleteFunc(list, func(ct compose.Container) bool {
				return len(args) > 0 && !slices.Contains(args, ct.Service())
			})
			slices.SortStableFunc(list, func(a, b compose.Container) int { return strings.Compare(a.Name(), b.Name()) })
			header := []string{"SERVICE", "#"}
			var rows []map[string]string
			for _, ct := range list {
				var top struct {
					Titles    []string
					Processes [][]string
				}
				if err := client.GetJSON(cmd.Context(), "/containers/"+ct.ID+"/top", nil, &top); err != nil {
					return err
				}
				for _, proc := range top.Processes {
					row := map[string]string{"SERVICE": ct.Service(), "#": ct.Number()}
					for i, title := range top.Titles {
						if !slices.Contains(header, title) {
							header = append(header, title)
						}
						if i < len(proc) {
							row[title] = proc[i]
						}
					}
					rows = append(rows, row)
				}
			}
			if len(rows) == 0 {
				return nil
			}
			if i := slices.Index(header, "CMD"); i >= 0 {
				header = append(slices.Delete(header, i, i+1), "CMD")
			}
			w := tabwriter.NewWriter(c.streams.Out, 4, 1, 2, ' ', 0)
			fmt.Fprintln(w, strings.Join(header, "\t"))
			for _, row := range rows {
				cells := make([]string, len(header))
				for i, h := range header {
					if v, ok := row[h]; ok {
						cells[i] = v
					} else {
						cells[i] = "-"
					}
				}
				fmt.Fprintln(w, strings.Join(cells, "\t"))
			}
			return w.Flush()
		},
	}
}

func (c *CLI) composePortCommand(o *composeFlags) *cobra.Command {
	var protocol string
	var index int
	cmd := &cobra.Command{
		Use:   "port [OPTIONS] SERVICE PRIVATE_PORT",
		Short: "List port mappings or print the public port for a specific mapping for the service",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			port, err := strconv.Atoi(args[1])
			if err != nil {
				return err
			}
			p, err := o.projectOrName(cmd, nil)
			if err != nil {
				return err
			}
			s, _, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			ct, err := s.Specified(cmd.Context(), p.Name, args[0], true, false, index)
			if err != nil {
				return err
			}
			for _, pp := range ct.Ports {
				if pp.PrivatePort == port && pp.Type == protocol && pp.PublicPort != 0 {
					fmt.Fprintf(c.streams.Out, "%s:%d\n", pp.IP, pp.PublicPort)
					return nil
				}
			}
			var ports []string
			for _, pp := range ct.Ports {
				if spec := fmt.Sprintf("%d/%s", pp.PrivatePort, pp.Type); !slices.Contains(ports, spec) {
					ports = append(ports, spec)
				}
			}
			return fmt.Errorf("no port %d/%s for container %s: %s", port, protocol, ct.Name(), strings.Join(ports, ", "))
		},
	}
	cmd.Flags().StringVar(&protocol, "protocol", "tcp", "tcp or udp")
	cmd.Flags().IntVar(&index, "index", 0, "Index of the container if service has multiple replicas")
	return cmd
}

func (c *CLI) composeWaitCommand(o *composeFlags) *cobra.Command {
	var downProject bool
	cmd := &cobra.Command{
		Use:   "wait SERVICE [SERVICE...] [OPTIONS]",
		Short: "Block until containers of all (or specified) services stop.",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := o.projectOrName(cmd, nil)
			if err != nil {
				return err
			}
			s, client, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if _, err := s.List(ctx, p.Name, false, false, args...); err != nil {
				return err
			}
			list, err := s.List(ctx, p.Name, true, false, args...)
			if err != nil {
				return err
			}
			if len(list) == 0 {
				return fmt.Errorf("no containers for project %q", p.Name)
			}
			code := 0
			for _, ct := range list {
				var res struct{ StatusCode int }
				if err := client.JSON(ctx, "POST", "/containers/"+ct.ID+"/wait", nil, nil, &res); err != nil {
					return err
				}
				fmt.Fprintf(c.streams.Out, "container %q exited with status code %d\n", ct.ID, res.StatusCode)
				if res.StatusCode != 0 {
					code = res.StatusCode
				}
			}
			if downProject {
				if err := s.Down(ctx, p, compose.DownOptions{}); err != nil {
					return err
				}
			}
			if code != 0 {
				return &StatusError{Code: code}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&downProject, "down-project", false, "Drops project when the first container stops")
	return cmd
}

func (c *CLI) composePushCommand(o *composeFlags) *cobra.Command {
	var quiet, includeDeps bool
	cmd := &cobra.Command{
		Use:   "push [OPTIONS] [SERVICE...]",
		Short: "Push service images",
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
			var errs []error
			for _, name := range slices.Sorted(maps.Keys(p.Services)) {
				svc := p.Services[name]
				if !selected(p, args, includeDeps, name) {
					continue
				}
				if svc.Build == nil || svc.Image == "" {
					progress.Event(compose.Event{ID: name, Text: "Skipped"})
					continue
				}
				for _, tag := range append([]string{svc.Image}, svc.Build.Tags...) {
					progress.Event(compose.Event{ID: tag, Text: "Pushing"})
					if err := c.composePushImage(cmd, client, tag); err != nil {
						progress.Event(compose.Event{ID: tag, Text: err.Error()})
						errs = append(errs, err)
						continue
					}
					progress.Event(compose.Event{ID: tag, Text: "Pushed"})
				}
			}
			return errors.Join(errs...)
		},
	}
	cmd.Flags().Bool("ignore-missing", false, "Skip images that are not available locally instead of failing to push them")
	cmd.Flags().BoolVar(&includeDeps, "include-deps", false, "Also push images of services declared as dependencies")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "Push without printing progress information")
	return cmd
}

// composePushImage pushes tag with the registry login rule of every push.
func (c *CLI) composePushImage(cmd *cobra.Command, client *engine.Client, tag string) error {
	ref, err := reference.ParseNormalizedNamed(tag)
	if err != nil {
		return err
	}
	ref = reference.TagNameOnly(ref)
	q := url.Values{}
	if t, ok := ref.(reference.Tagged); ok {
		q.Set("tag", t.Tag())
	}
	resp, hint, err := c.registryRequest(cmd.Context(), client, reference.Domain(ref), http.MethodPost,
		"/images/"+ref.Name()+"/push", q, http.NoBody, nil)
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
			return nil
		} else if err != nil {
			return err
		}
		if m.Error != "" {
			return withAuthHint(errors.New(m.Error), hint)
		}
	}
}

func (c *CLI) composeCpCommand(o *composeFlags) *cobra.Command {
	var followLink, archive, all bool
	var index int
	cmd := &cobra.Command{
		Use: `cp [OPTIONS] SERVICE:SRC_PATH DEST_PATH|-
	docker compose cp [OPTIONS] SRC_PATH|- SERVICE:DEST_PATH`,
		Short: "Copy files/folders between a service container and the local filesystem",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := o.projectOrName(cmd, nil)
			if err != nil {
				return err
			}
			s, client, err := c.composeService(cmd, o)
			if err != nil {
				return err
			}
			srcSvc, srcPath := splitCpArg(args[0])
			dstSvc, dstPath := splitCpArg(args[1])
			service := srcSvc
			if service == "" {
				service = dstSvc
			}
			if srcSvc != "" && dstSvc != "" {
				return errors.New("copying between services is not supported")
			}
			if service == "" {
				return errors.New("unknown copy direction")
			}
			// As docker compose's cp: with --index that container; else
			// every container of the service (one-offs too with --all),
			// the first of them to copy from.
			var targets []compose.Container
			if index > 0 {
				ct, err := s.Specified(cmd.Context(), p.Name, service, false, true, index)
				if err != nil {
					return err
				}
				targets = []compose.Container{ct}
			} else {
				list, err := s.List(cmd.Context(), p.Name, true, !all, service)
				if err != nil {
					return err
				}
				if len(list) == 0 {
					return fmt.Errorf("no container found for service %q", service)
				}
				targets = list
				if srcSvc != "" {
					targets = list[:1]
				}
			}
			ctx := cmd.Context()
			for _, ct := range targets {
				if srcSvc != "" {
					c.composeEvent(o, compose.Event{ID: ct.Name(), Text: "Copying",
						Details: fmt.Sprintf("%s:%s to %s", ct.Name(), srcPath, dstPath)})
					if err := c.copyFrom(ctx, client, ct.ID, srcPath, dstPath, followLink, true); err != nil {
						return err
					}
					c.composeEvent(o, compose.Event{ID: ct.Name(), Text: "Copied",
						Details: fmt.Sprintf("%s:%s to %s", ct.Name(), srcPath, dstPath)})
					continue
				}
				c.composeEvent(o, compose.Event{ID: ct.Name(), Text: "Copying",
					Details: fmt.Sprintf("%s to %s:%s", srcPath, ct.Name(), dstPath)})
				if err := c.copyTo(ctx, client, ct.ID, srcPath, dstPath, followLink, archive, true); err != nil {
					return err
				}
				c.composeEvent(o, compose.Event{ID: ct.Name(), Text: "Copied",
					Details: fmt.Sprintf("%s to %s:%s", srcPath, ct.Name(), dstPath)})
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&followLink, "follow-link", "L", false, "Always follow symbol link in SRC_PATH")
	f.BoolVarP(&archive, "archive", "a", false, "Archive mode (copy all uid/gid information)")
	f.BoolVar(&all, "all", false, "Include containers created by the run command")
	f.IntVar(&index, "index", 0, "Index of the container if service has multiple replicas")
	return cmd
}

// composeEvent shows one progress event as the command's --progress says.
func (c *CLI) composeEvent(o *composeFlags, e compose.Event) {
	if o.progress == "quiet" {
		return
	}
	(&compose.Plain{W: c.composeStatus(o)}).Event(e)
}

func (c *CLI) composeEventsCommand(o *composeFlags) *cobra.Command {
	var asJSON bool
	var since, until string
	cmd := &cobra.Command{
		Use:   "events [OPTIONS] [SERVICE...]",
		Short: "Receive real time events from containers",
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := o.projectOrName(cmd, nil)
			if err != nil {
				return err
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			filters, _ := json.Marshal(map[string]map[string]bool{"label": {compose.ProjectLabel + "=" + p.Name: true}})
			q := url.Values{"filters": {string(filters)}}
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
			resp, err := client.Get(ctx, "/events", q)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			dec := json.NewDecoder(bufio.NewReader(resp.Body))
			for {
				var ev struct {
					Type, Action string
					Actor        struct {
						ID         string
						Attributes map[string]string
					}
					TimeNano int64 `json:"timeNano"`
				}
				if err := dec.Decode(&ev); err == io.EOF {
					return nil
				} else if err != nil {
					return err
				}
				// A project's container events, not a one-off's.
				if ev.Type != "container" || ev.Actor.Attributes[compose.OneoffLabel] == "True" {
					continue
				}
				service := ev.Actor.Attributes[compose.ServiceLabel]
				if len(args) > 0 && !slices.Contains(args, service) {
					continue
				}
				attrs := map[string]string{}
				for k, v := range ev.Actor.Attributes {
					if !strings.HasPrefix(k, "com.docker.compose.") {
						attrs[k] = v
					}
				}
				t := time.Unix(0, ev.TimeNano).UTC()
				if asJSON {
					data, _ := json.Marshal(map[string]any{"time": t.Format(time.RFC3339Nano), "type": ev.Type,
						"action": ev.Action, "id": ev.Actor.ID, "service": service, "attributes": attrs})
					fmt.Fprintln(c.streams.Out, string(data))
					continue
				}
				var parts []string
				for _, k := range slices.Sorted(maps.Keys(attrs)) {
					parts = append(parts, k+"="+attrs[k])
				}
				fmt.Fprintf(c.streams.Out, "%s %s %s %s (%s)\n", t.Format("2006-01-02 15:04:05.000000"), ev.Type,
					ev.Action, ev.Actor.ID, strings.Join(parts, ", "))
			}
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output events as a stream of json objects")
	cmd.Flags().StringVar(&since, "since", "", "Show all events created since timestamp")
	cmd.Flags().StringVar(&until, "until", "", "Stream events until this timestamp")
	return cmd
}
