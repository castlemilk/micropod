package cli

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/distribution/reference"
	"github.com/docker/go-units"
	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/format"
	"github.com/castlemilk/micropod/dockercli/internal/opts"
)

type portSummary struct {
	IP          string `json:"IP,omitempty"`
	PrivatePort uint16 `json:"PrivatePort"`
	PublicPort  uint16 `json:"PublicPort,omitempty"`
	Type        string `json:"Type"`
}

type mountPoint struct {
	Type        string
	Name        string
	Source      string
	Destination string
	Driver      string
	Mode        string
	RW          bool
}

type containerSummary struct {
	ID              string `json:"Id"`
	Names           []string
	Image           string
	ImageID         string
	Command         string
	Created         int64
	Ports           []portSummary
	SizeRw          int64
	SizeRootFs      int64
	Labels          map[string]string
	State           string
	Status          string
	NetworkSettings *struct {
		Networks map[string]json.RawMessage
	}
	Mounts []mountPoint
	Health *struct {
		Status string
	}
}

const defaultContainerTable = "table {{.ID}}\t{{.Image}}\t{{.Command}}\t{{.RunningFor}}\t{{.Status}}\t{{.Ports}}\t{{.Names}}"

var containerHeader = map[string]string{
	"ID": "CONTAINER ID", "Names": "NAMES", "Image": "IMAGE", "Command": "COMMAND", "CreatedAt": "CREATED AT",
	"RunningFor": "CREATED", "Ports": "PORTS", "State": "STATE", "Status": "STATUS", "Size": "SIZE",
	"Labels": "LABELS", "Mounts": "MOUNTS", "LocalVolumes": "LOCAL VOLUMES", "Networks": "NETWORKS",
	"Platform": "PLATFORM", "HealthStatus": "HEALTH STATUS",
}

// containerRow is a `docker ps` row: its methods are the template's fields.
type containerRow struct {
	trunc bool
	c     containerSummary
}

func (r *containerRow) MarshalJSON() ([]byte, error) { return format.MethodsJSON(r) }

func (r *containerRow) ID() string {
	if r.trunc {
		return truncateID(r.c.ID)
	}
	return r.c.ID
}

func (r *containerRow) Names() string {
	if r.trunc {
		for _, n := range r.c.Names {
			if name := strings.TrimPrefix(n, "/"); !strings.Contains(name, "/") {
				return name
			}
		}
	}
	names := make([]string, 0, len(r.c.Names))
	for _, n := range r.c.Names {
		names = append(names, strings.TrimPrefix(n, "/"))
	}
	return strings.Join(names, ",")
}

func (r *containerRow) Image() string {
	if r.c.Image == "" {
		return "<no image>"
	}
	if !r.trunc {
		return r.c.Image
	}
	if trunc := truncateID(r.c.ImageID); trunc == truncateID(r.c.Image) {
		return trunc
	}
	ref, err := reference.ParseNormalizedNamed(r.c.Image)
	if err != nil {
		return r.c.Image
	}
	if _, ok := ref.(reference.Digested); ok {
		tag := ""
		if t, ok := ref.(reference.Tagged); ok {
			tag = t.Tag()
		}
		ref = reference.TrimNamed(ref)
		if tag != "" {
			if out, err := reference.WithTag(ref, tag); err == nil {
				ref = out
			}
		}
	}
	return reference.FamiliarString(ref)
}

func (r *containerRow) Command() string {
	command := r.c.Command
	if r.trunc {
		command = ellipsis(command, 20)
	}
	return strconv.Quote(command)
}

func (r *containerRow) CreatedAt() string { return time.Unix(r.c.Created, 0).String() }

func (r *containerRow) RunningFor() string { return since(time.Unix(r.c.Created, 0)) }

// Platform is nil: the engine does not report a container's image
// manifest descriptor at API 1.47.
func (r *containerRow) Platform() *struct{} { return nil }

func (r *containerRow) Ports() string { return displayablePorts(r.c.Ports) }

func (r *containerRow) State() string { return r.c.State }

func (r *containerRow) Status() string { return r.c.Status }

func (r *containerRow) Size() string {
	rw := humanSize(r.c.SizeRw)
	if r.c.SizeRootFs > 0 {
		return fmt.Sprintf("%s (virtual %s)", rw, humanSize(r.c.SizeRootFs))
	}
	return rw
}

func (r *containerRow) Labels() string {
	if r.c.Labels == nil {
		return ""
	}
	out := make([]string, 0, len(r.c.Labels))
	for k, v := range r.c.Labels {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func (r *containerRow) Label(name string) string { return r.c.Labels[name] }

func (r *containerRow) Mounts() string {
	out := make([]string, 0, len(r.c.Mounts))
	for _, m := range r.c.Mounts {
		name := m.Name
		if name == "" {
			name = m.Source
		}
		if r.trunc {
			name = ellipsis(name, 15)
		}
		out = append(out, name)
	}
	return strings.Join(out, ",")
}

func (r *containerRow) LocalVolumes() string {
	n := 0
	for _, m := range r.c.Mounts {
		if m.Driver == "local" {
			n++
		}
	}
	return strconv.Itoa(n)
}

func (r *containerRow) Networks() string {
	if r.c.NetworkSettings == nil {
		return ""
	}
	out := make([]string, 0, len(r.c.NetworkSettings.Networks))
	for k := range r.c.NetworkSettings.Networks {
		out = append(out, k)
	}
	return strings.Join(out, ",")
}

func (r *containerRow) HealthStatus() string {
	if r.c.Health != nil && r.c.Health.Status != "" {
		return r.c.Health.Status
	}
	_, health, ok := strings.Cut(r.c.Status, "(")
	if !ok || !strings.HasSuffix(health, ")") {
		return ""
	}
	health = strings.TrimPrefix(strings.TrimSuffix(health, ")"), "health: ")
	switch health {
	case "healthy", "unhealthy", "starting":
		return health
	}
	return ""
}

// displayablePorts is docker's PORTS column: consecutive ports grouped,
// host mappings after.
func displayablePorts(ports []portSummary) string {
	type group struct{ first, last uint16 }
	sorted := slices.Clone(ports)
	addr := func(s string) netip.Addr {
		a, _ := netip.ParseAddr(s)
		return a
	}
	slices.SortFunc(sorted, func(a, b portSummary) int {
		return cmp.Or(cmp.Compare(a.PrivatePort, b.PrivatePort), addr(a.IP).Compare(addr(b.IP)),
			cmp.Compare(a.PublicPort, b.PublicPort), cmp.Compare(a.Type, b.Type))
	})
	groups := map[string]*group{}
	var keys, result, mappings []string
	for _, p := range sorted {
		key := p.Type
		if addr(p.IP).IsValid() {
			if p.PublicPort != p.PrivatePort {
				host := net.JoinHostPort(addr(p.IP).String(), strconv.Itoa(int(p.PublicPort)))
				mappings = append(mappings, fmt.Sprintf("%s->%d/%s", host, p.PrivatePort, p.Type))
				continue
			}
			key = addr(p.IP).String() + "/" + p.Type
		}
		g := groups[key]
		if g == nil {
			groups[key] = &group{p.PrivatePort, p.PrivatePort}
			keys = append(keys, key)
			continue
		}
		if p.PrivatePort == g.last+1 {
			g.last = p.PrivatePort
			continue
		}
		result = append(result, formGroup(key, g.first, g.last))
		groups[key] = &group{p.PrivatePort, p.PrivatePort}
	}
	for _, key := range keys {
		g := groups[key]
		result = append(result, formGroup(key, g.first, g.last))
	}
	return strings.Join(append(result, mappings...), ", ")
}

func formGroup(key string, start, last uint16) string {
	parts := strings.Split(key, "/")
	kind, ip := parts[0], ""
	if len(parts) > 1 {
		ip, kind = parts[0], parts[1]
	}
	g := strconv.Itoa(int(start))
	if start != last {
		g = fmt.Sprintf("%s-%d", g, last)
	}
	if ip != "" {
		g = fmt.Sprintf("%s->%s", net.JoinHostPort(ip, g), g)
	}
	return g + "/" + kind
}

func (c *CLI) psCommand(name string) *cobra.Command {
	var all, latest, noTrunc, quiet, size bool
	var last int
	filters := opts.NewFilterValue()
	var f string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS]",
		Short: "List containers",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			flt, err := filters.Parsed()
			if err != nil {
				return err
			}
			if latest && last == -1 {
				last = 1
			}
			if f == "" {
				f = c.configFormat("", "psFormat", false)
			} else if quiet {
				fmt.Fprint(c.streams.Err, "WARNING: Ignoring custom format, because both --format and --quiet are set.\n")
			}
			listSize := size
			if f != "" {
				if err := parseTemplate(f); err != nil {
					return fmt.Errorf("failed to parse template: %w", err)
				}
				if err := executeTemplate(f, &containerRow{}); err != nil {
					return fmt.Errorf("failed to execute template: %w", err)
				}
				if !quiet && !size && !cmd.Flags().Changed("size") && strings.Contains(f, ".Size") {
					listSize = true
				}
			}
			q := url.Values{}
			if all {
				q.Set("all", "1")
			}
			if last > 0 {
				q.Set("limit", strconv.Itoa(last))
			}
			if listSize {
				q.Set("size", "1")
			}
			filterQuery(q, flt.Encode())
			var list []containerSummary
			if err := client.GetJSON(ctx, "/containers/json", q, &list); err != nil {
				return err
			}
			var tmpl string
			switch {
			case f == "" || f == format.TableKey:
				tmpl = defaultContainerTable
				if listSize {
					tmpl += `\t{{.Size}}`
				}
				if quiet {
					tmpl = "{{.ID}}"
				}
			case quiet:
				tmpl = "{{.ID}}"
			default:
				tmpl = f
			}
			rows := make([]any, 0, len(list))
			for _, s := range list {
				rows = append(rows, &containerRow{trunc: !noTrunc, c: s})
			}
			return format.Write(c.streams.Out, "", tmpl, containerHeader, rows)
		},
	}
	fl := cmd.Flags()
	fl.BoolVarP(&all, "all", "a", false, "Show all containers (default shows just running)")
	fl.VarP(filters, "filter", "f", "Filter output based on conditions provided")
	fl.StringVar(&f, "format", "", "Format output using a custom template")
	fl.IntVarP(&last, "last", "n", -1, "Show n last created containers (includes all states)")
	fl.BoolVarP(&latest, "latest", "l", false, "Show the latest created container (includes all states)")
	fl.BoolVar(&noTrunc, "no-trunc", false, "Don't truncate output")
	fl.BoolVarP(&quiet, "quiet", "q", false, "Only display container IDs")
	fl.BoolVarP(&size, "size", "s", false, "Display total file sizes")
	return cmd
}

// simpleOp is a command that runs one engine call per container and
// prints the names that succeeded.
func (c *CLI) simpleOp(use, short string, minArgs int, op func(cmd *cobra.Command, name string) error,
	flags func(*cobra.Command)) *cobra.Command {
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  requireArgs(minArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, _, err := c.api(cmd); err != nil {
				return err
			}
			return c.eachName(args, func(name string) error { return op(cmd, name) })
		},
	}
	if flags != nil {
		flags(cmd)
	}
	return cmd
}

func (c *CLI) stopCommand(name string, restart bool) *cobra.Command {
	var signal string
	var timeout int
	verb, short := "stop", "Stop one or more running containers"
	if restart {
		verb, short = "restart", "Restart one or more containers"
	}
	var cmd *cobra.Command
	cmd = c.simpleOp(name+" [OPTIONS] CONTAINER [CONTAINER...]", short, 1, func(cc *cobra.Command, ctr string) error {
		q := url.Values{}
		if cc.Flags().Changed("timeout") {
			q.Set("t", strconv.Itoa(timeout))
		}
		if signal != "" {
			q.Set("signal", signal)
		}
		client, ctx, _ := c.api(cc)
		return client.JSON(ctx, "POST", "/containers/"+ctr+"/"+verb, q, nil, nil)
	}, func(cmd *cobra.Command) {
		cmd.Flags().StringVarP(&signal, "signal", "s", "", "Signal to send to the container")
		cmd.Flags().IntVarP(&timeout, "timeout", "t", 0, "Seconds to wait before killing the container")
		cmd.Flags().IntVar(&timeout, "time", 0, "Seconds to wait before killing the container (deprecated: use --timeout)")
		_ = cmd.Flags().MarkHidden("time")
	})
	return cmd
}

func (c *CLI) killCommand(name string) *cobra.Command {
	var signal string
	return c.simpleOp(name+" [OPTIONS] CONTAINER [CONTAINER...]", "Kill one or more running containers", 1,
		func(cc *cobra.Command, ctr string) error {
			q := url.Values{}
			if signal != "" {
				q.Set("signal", signal)
			}
			client, ctx, _ := c.api(cc)
			return client.JSON(ctx, "POST", "/containers/"+ctr+"/kill", q, nil, nil)
		}, func(cmd *cobra.Command) {
			cmd.Flags().StringVarP(&signal, "signal", "s", "", "Signal to send to the container")
		})
}

func (c *CLI) pauseCommand(name, verb, short string) *cobra.Command {
	return c.simpleOp(name+" CONTAINER [CONTAINER...]", short, 1, func(cc *cobra.Command, ctr string) error {
		client, ctx, _ := c.api(cc)
		return client.JSON(ctx, "POST", "/containers/"+ctr+"/"+verb, nil, nil, nil)
	}, nil)
}

func (c *CLI) rmCommand(name string) *cobra.Command {
	var force, volumes, link bool
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] CONTAINER [CONTAINER...]",
		Short: "Remove one or more containers",
		Args:  requireArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			var errs []error
			for _, n := range args {
				id := strings.Trim(n, "/")
				if id == "" {
					errs = append(errs, fmt.Errorf("container name cannot be empty"))
					continue
				}
				q := url.Values{}
				if volumes {
					q.Set("v", "1")
				}
				if link {
					q.Set("link", "1")
				}
				if force {
					q.Set("force", "1")
				}
				if err := client.JSON(ctx, "DELETE", "/containers/"+id, q, nil, nil); err != nil {
					if force && isNotFound(err) {
						continue
					}
					errs = append(errs, err)
					continue
				}
				fmt.Fprintln(c.streams.Out, n)
			}
			return joinErrors(errs)
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Force the removal of a running container (uses SIGKILL)")
	cmd.Flags().BoolVarP(&link, "link", "l", false, "Remove the specified link")
	cmd.Flags().BoolVarP(&volumes, "volumes", "v", false, "Remove anonymous volumes associated with the container")
	return cmd
}

func (c *CLI) renameCommand(name string) *cobra.Command {
	return &cobra.Command{
		Use:   name + " CONTAINER NEW_NAME",
		Short: "Rename a container",
		Args:  exactly(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			oldName, newName := strings.TrimSpace(args[0]), strings.TrimSpace(args[1])
			switch {
			case oldName == "":
				err = errors.New("invalid container name or ID: value is empty")
			case newName == "" || strings.TrimPrefix(newName, "/") == "":
				err = errors.New("new name cannot be blank")
			default:
				q := url.Values{}
				q.Set("name", newName)
				err = client.JSON(ctx, "POST", "/containers/"+oldName+"/rename", q, nil, nil)
			}
			if err != nil {
				return fmt.Errorf("failed to rename container: %w", err)
			}
			return nil
		},
	}
}

func (c *CLI) waitCommand(name string) *cobra.Command {
	return &cobra.Command{
		Use:   name + " CONTAINER [CONTAINER...]",
		Short: "Block until one or more containers stop, then print their exit codes",
		Args:  requireArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			var errs []error
			for _, ctr := range args {
				var res struct {
					StatusCode int64
					Error      *struct{ Message string }
				}
				if err := client.JSON(ctx, "POST", "/containers/"+ctr+"/wait", nil, nil, &res); err != nil {
					errs = append(errs, err)
					continue
				}
				fmt.Fprintln(c.streams.Out, strconv.FormatInt(res.StatusCode, 10))
			}
			return joinErrors(errs)
		},
	}
}

type portBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string
}

func joinHostPort(ip, port string) string {
	if ip == "" {
		ip = "invalid IP"
	}
	return net.JoinHostPort(ip, port)
}

func (c *CLI) portCommand(name string) *cobra.Command {
	return &cobra.Command{
		Use:   name + " CONTAINER [PRIVATE_PORT[/PROTO]]",
		Short: "List port mappings or a specific mapping for the container",
		Args:  rangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			var inspect struct {
				NetworkSettings struct {
					Ports map[string][]portBinding
				}
			}
			if err := client.GetJSON(ctx, "/containers/"+args[0]+"/json", nil, &inspect); err != nil {
				return err
			}
			var out []string
			if len(args) == 2 {
				port := args[1]
				if !strings.Contains(port, "/") {
					port += "/tcp"
				}
				frontends := inspect.NetworkSettings.Ports[port]
				if len(frontends) == 0 {
					return fmt.Errorf("no public port '%s' published for %s", args[1], args[0])
				}
				for _, f := range frontends {
					out = append(out, joinHostPort(f.HostIP, f.HostPort))
				}
			} else {
				for from, frontends := range inspect.NetworkSettings.Ports {
					for _, f := range frontends {
						out = append(out, fmt.Sprintf("%s -> %s", from, joinHostPort(f.HostIP, f.HostPort)))
					}
				}
			}
			if len(out) > 0 {
				slices.SortFunc(out, naturalCompare)
				fmt.Fprintln(c.streams.Out, strings.Join(out, "\n"))
			}
			return nil
		},
	}
}

// naturalCompare orders strings with their digit runs compared as numbers.
func naturalCompare(a, b string) int {
	for a != "" && b != "" {
		da, db := digitPrefix(a), digitPrefix(b)
		if da != "" && db != "" {
			na, _ := strconv.ParseUint(da, 10, 64)
			nb, _ := strconv.ParseUint(db, 10, 64)
			if na != nb {
				return cmp.Compare(na, nb)
			}
			a, b = a[len(da):], b[len(db):]
			continue
		}
		if a[0] != b[0] {
			return cmp.Compare(a[0], b[0])
		}
		a, b = a[1:], b[1:]
	}
	return cmp.Compare(len(a), len(b))
}

func digitPrefix(s string) string {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return s[:i]
}

func (c *CLI) topCommand(name string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   name + " CONTAINER [ps OPTIONS]",
		Short: "Display the running processes of a container",
		Args:  requireArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			q := url.Values{}
			if len(args) > 1 {
				q.Set("ps_args", strings.Join(args[1:], " "))
			}
			var top struct {
				Titles    []string
				Processes [][]string
			}
			if err := client.GetJSON(ctx, "/containers/"+args[0]+"/top", q, &top); err != nil {
				return err
			}
			w := tabwriter.NewWriter(c.streams.Out, 20, 1, 3, ' ', 0)
			fmt.Fprintln(w, strings.Join(top.Titles, "\t"))
			for _, p := range top.Processes {
				fmt.Fprintln(w, strings.Join(p, "\t"))
			}
			return w.Flush()
		},
	}
	cmd.Flags().SetInterspersed(false)
	return cmd
}

func (c *CLI) diffCommand(name string) *cobra.Command {
	return &cobra.Command{
		Use:   name + " CONTAINER",
		Short: "Inspect changes to files or directories on a container's filesystem",
		Args:  exactly(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			var changes []struct {
				Path string
				Kind int
			}
			if err := client.GetJSON(ctx, "/containers/"+args[0]+"/changes", nil, &changes); err != nil {
				return err
			}
			for _, ch := range changes {
				kind := map[int]string{0: "C", 1: "A", 2: "D"}[ch.Kind]
				fmt.Fprintf(c.streams.Out, "%s %s\n", kind, ch.Path)
			}
			return nil
		},
	}
}

// pruneReport is what a prune answers.
type pruneReport struct {
	ContainersDeleted []string
	ImagesDeleted     []struct{ Untagged, Deleted string }
	VolumesDeleted    []string
	NetworksDeleted   []string
	SpaceReclaimed    uint64
}

func (c *CLI) containerPruneCommand() *cobra.Command {
	var force bool
	filters := opts.NewFilterValue()
	cmd := &cobra.Command{
		Use:   "prune [OPTIONS]",
		Short: "Remove all stopped containers",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			flt, err := c.pruneFilters(filters)
			if err != nil {
				return err
			}
			if !force {
				ok, err := c.confirmOn(cmd, "WARNING! This will remove all stopped containers.\nAre you sure you want to continue?")
				if err != nil {
					return err
				}
				if !ok {
					return cancelled()
				}
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			reclaimed, out, err := c.pruneContainers(ctx, client, flt)
			if err != nil {
				return err
			}
			if out != "" {
				fmt.Fprintln(c.streams.Out, out)
			}
			fmt.Fprintln(c.streams.Out, "Total reclaimed space:", units.HumanSize(float64(reclaimed)))
			return nil
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Do not prompt for confirmation")
	cmd.Flags().Var(filters, "filter", "Provide filter values (e.g. \"until=<timestamp>\")")
	return cmd
}
