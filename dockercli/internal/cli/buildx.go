package cli

import (
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/docker/go-units"
	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/build"
	"github.com/castlemilk/micropod/dockercli/internal/opts"
)

// `docker builder` and `docker buildx`: the engine's one builder, its
// BuildKit, under the context's name with the docker driver, as buildx
// shows a docker engine's own builder. Another builder (buildx create, a
// docker-container or remote driver) is not available: the Micropod engine
// builds with its own BuildKit.

const noOtherBuilder = "Micropod engines build with their own BuildKit; another builder is not available"

func (c *CLI) builderPruneCommand() *cobra.Command {
	var force, all bool
	var keep int64
	filters := opts.NewFilterValue()
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Remove build cache",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			flt, err := c.pruneFilters(filters)
			if err != nil {
				return err
			}
			warning := "WARNING! This will remove all dangling build cache. Are you sure you want to continue?"
			if all {
				warning = "WARNING! This will remove all build cache. Are you sure you want to continue?"
			}
			if !force {
				ok, err := c.confirmOn(cmd, warning)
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
			q := url.Values{}
			if all {
				q.Set("all", "1")
			}
			if keep != 0 {
				q.Set("keep-storage", strconv.FormatInt(keep, 10))
			}
			if enc := flt.Encode(); enc != "" {
				q.Set("filters", enc)
			}
			var report struct {
				CachesDeleted  []string
				SpaceReclaimed uint64
			}
			if err := client.JSON(ctx, "POST", "/build/prune", q, nil, &report); err != nil {
				return err
			}
			if len(report.CachesDeleted) > 0 {
				var sb strings.Builder
				sb.WriteString("Deleted build cache objects:\n")
				for _, id := range report.CachesDeleted {
					sb.WriteString(id + "\n")
				}
				fmt.Fprintln(c.streams.Out, sb.String())
			}
			fmt.Fprintln(c.streams.Out, "Total reclaimed space:", units.HumanSize(float64(report.SpaceReclaimed)))
			return nil
		},
		DisableFlagsInUseLine: true,
	}
	fl := cmd.Flags()
	fl.BoolVarP(&force, "force", "f", false, "Do not prompt for confirmation")
	fl.BoolVarP(&all, "all", "a", false, "Remove all unused build cache, not just dangling ones")
	fl.Var(filters, "filter", `Provide filter values (e.g. "until=24h")`)
	fl.Var(opts.MemBytes{V: &keep}, "keep-storage", "Amount of disk space to keep for cache")
	return cmd
}

// builderName is the builder's name: the context's, as buildx names a
// docker engine's own builder.
func (c *CLI) builderName(cmd *cobra.Command) (string, error) {
	d, err := c.Decide(cmd.Context())
	if err != nil {
		return "", err
	}
	if d.Context == "" {
		return "default", nil
	}
	return d.Context, nil
}

// builderInfo is the engine's BuildKit: its version and workers.
func (c *CLI) builderInfo(cmd *cobra.Command) (build.Info, error) {
	client, ctx, err := c.api(cmd)
	if err != nil {
		return build.Info{}, err
	}
	builder, _, err := c.connectBuilder(ctx, client)
	if err != nil {
		return build.Info{}, err
	}
	defer builder.Close()
	return builder.Info(ctx)
}

func platformsOf(info build.Info) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range info.Workers {
		for _, p := range w.Platforms {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

func (c *CLI) buildxCommand() *cobra.Command {
	group := c.group("buildx", "Docker Buildx")
	build := c.buildCommand("build")
	build.Aliases = []string{"b"}
	version := &cobra.Command{
		Use:   "version",
		Short: "Show buildx version information",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Fprintln(c.streams.Out, c.buildxVersion())
			return nil
		},
	}
	ls := &cobra.Command{
		Use:   "ls",
		Short: "List builder instances",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := c.builderName(cmd)
			if err != nil {
				return err
			}
			info, err := c.builderInfo(cmd)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(c.streams.Out, 0, 4, 3, ' ', 0)
			fmt.Fprintln(w, "NAME/NODE\tDRIVER/ENDPOINT\tSTATUS\tBUILDKIT\tPLATFORMS")
			fmt.Fprintf(w, "%s*\tdocker\t\t\t\n", name)
			fmt.Fprintf(w, " \\_ %s\t \\_ %s\trunning\t%s\t%s\n", name, name, info.Version,
				strings.Join(platformsOf(info), ", "))
			return w.Flush()
		},
	}
	inspect := &cobra.Command{
		Use:   "inspect [NAME]",
		Short: "Inspect current builder instance",
		Args:  maxArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := c.builderName(cmd)
			if err != nil {
				return err
			}
			if len(args) == 1 && args[0] != name {
				return fmt.Errorf("no builder %q found", args[0])
			}
			info, err := c.builderInfo(cmd)
			if err != nil {
				return err
			}
			fmt.Fprintf(c.streams.Out, "Name:   %s\nDriver: docker\n\nNodes:\n", name)
			fmt.Fprintf(c.streams.Out, "Name:             %s\nEndpoint:         %s\nStatus:           running\n", name, name)
			fmt.Fprintf(c.streams.Out, "BuildKit version: %s\nPlatforms:        %s\n", info.Version,
				strings.Join(platformsOf(info), ", "))
			labels := map[string]string{}
			for _, w := range info.Workers {
				for k, v := range w.Labels {
					labels[k] = v
				}
			}
			if len(labels) > 0 {
				fmt.Fprintln(c.streams.Out, "Labels:")
				keys := make([]string, 0, len(labels))
				for k := range labels {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					fmt.Fprintf(c.streams.Out, " %s: %s\n", k, labels[k])
				}
			}
			return nil
		},
	}
	inspect.Flags().Bool("bootstrap", false, "Ensure builder has booted before inspecting")
	use := &cobra.Command{
		Use:   "use [OPTIONS] NAME",
		Short: "Set the current builder instance",
		Args:  exactly(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := c.builderName(cmd)
			if err != nil {
				return err
			}
			if args[0] != name && args[0] != "default" {
				return fmt.Errorf("run `docker context use %s` to switch to context %s", args[0], args[0])
			}
			return nil
		},
	}
	use.Flags().Bool("default", false, "Set builder as default for current context")
	use.Flags().Bool("global", false, "Builder persists context changes")
	refuse := func(use, short string) *cobra.Command {
		return &cobra.Command{
			Use:                use,
			Short:              short,
			DisableFlagParsing: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				return &StatusError{Status: "micropod docker: `docker buildx " + cmd.Name() + "` is not available: " +
					noOtherBuilder, Code: exitFailure}
			},
		}
	}
	prune := c.builderPruneCommand()
	group.AddCommand(build, version, ls, inspect, use, prune,
		refuse("create", "Create a new builder instance"), refuse("rm", "Remove one or more builder instances"),
		refuse("stop", "Stop builder instance"),
		c.subStub("buildx", "bake", "Build from a file"), c.subStub("buildx", "du", "Disk usage"),
		c.subStub("buildx", "imagetools", "Commands to work on images in registry"),
		c.subStub("buildx", "history", "Commands to work on build records"))
	return group
}
