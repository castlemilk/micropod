package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/template"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v4"

	"github.com/castlemilk/micropod/dockercli/internal/compose"
)

// composeFlags are the options every compose command takes.
type composeFlags struct {
	compose.Options
	progress, ansi string
	parallel       int
	dryRun         bool
	// warn prints a warning as docker compose logs one.
	warn func(format string, args ...any)
	// statusToStdout is COMPOSE_STATUS_STDOUT: progress on stdout.
	statusToStdout bool
}

// composeCommand is `docker compose`: Micropod's own orchestration of a
// Compose project (internal/compose), loaded by compose-go.
func (c *CLI) composeCommand() *cobra.Command {
	o := composeFlags{warn: c.composeWarn}
	group := c.group("compose", "Docker Compose")
	group.Use = "compose [OPTIONS] COMMAND"
	// The project options come before the command (docker compose -f x
	// config), as docker compose takes them: they are the group's own.
	group.TraverseChildren = true
	f := group.Flags()
	f.StringArrayVarP(&o.Files, "file", "f", nil, "Compose configuration files")
	f.StringVarP(&o.ProjectName, "project-name", "p", "", "Project name")
	f.StringVar(&o.ProjectDir, "project-directory", "", "Specify an alternate working directory\n(default: the path of the, first specified, Compose file)")
	f.StringArrayVar(&o.EnvFiles, "env-file", nil, "Specify an alternate environment file")
	f.StringArrayVar(&o.Profiles, "profile", nil, "Specify a profile to enable")
	f.BoolVar(&o.Compatibility, "compatibility", false, "Run compose in backward compatibility mode")
	f.BoolVar(&o.AllResources, "all-resources", false, "Include all resources, even those not used by services")
	f.StringVar(&o.progress, "progress", "", "Set type of progress output (auto, tty, plain, json, quiet)")
	f.StringVar(&o.ansi, "ansi", "auto", `Control when to print ANSI control characters ("never"|"always"|"auto")`)
	f.IntVar(&o.parallel, "parallel", -1, "Control max parallelism, -1 for unlimited")
	group.PersistentFlags().BoolVar(&o.dryRun, "dry-run", false, "Execute command in dry run mode")
	group.AddCommand(c.composeConfigCommand(&o), c.composeVersionCommand(),
		c.composeUpCommand(&o), c.composeDownCommand(&o), c.composePsCommand(&o), c.composeLsCommand(),
		c.composeRmCommand(&o), c.composeLogsCommand(&o), c.composeExecCommand(&o), c.composePullCommand(&o),
		c.composeRunCommand(&o), c.composeBuildCommand(&o),
		c.composeCreateCommand(&o), c.composeImagesCommand(&o), c.composeTopCommand(&o), c.composePortCommand(&o),
		c.composeWaitCommand(&o), c.composePushCommand(&o), c.composeCpCommand(&o), c.composeEventsCommand(&o),
		c.composeLifecycleCommand(&o, "start", "Start services"),
		c.composeLifecycleCommand(&o, "stop", "Stop services"),
		c.composeLifecycleCommand(&o, "restart", "Restart service containers"),
		c.composeLifecycleCommand(&o, "kill", "Force stop service containers"),
		c.composeLifecycleCommand(&o, "pause", "Pause services"),
		c.composeLifecycleCommand(&o, "unpause", "Unpause services"))
	accountFlags(group)
	guardCompose(group, &o)
	served := map[string]bool{}
	for _, sub := range group.Commands() {
		served[sub.Name()] = true
	}
	for _, sub := range composeSubcommands {
		if !served[sub[0]] {
			group.AddCommand(c.subStub("compose", sub[0], sub[1]))
		}
	}
	return group
}

// composeSubcommands are docker compose v5.8.1's commands; those not
// served yet answer that they are not, as docker's other commands do.
var composeSubcommands = [][2]string{
	{"attach", "Attach local standard input, output, and error streams to a service's running container"},
	{"bridge", "Convert compose files into another model"},
	{"build", "Build or rebuild services"},
	{"commit", "Create a new image from a service container's changes"},
	{"config", "Parse, resolve and render compose file in canonical format"},
	{"cp", "Copy files/folders between a service container and the local filesystem"},
	{"create", "Creates containers for a service"},
	{"down", "Stop and remove containers, networks"},
	{"events", "Receive real time events from containers"},
	{"exec", "Execute a command in a running container"},
	{"export", "Export a service container's filesystem as a tar archive"},
	{"images", "List images used by the created containers"},
	{"kill", "Force stop service containers"},
	{"logs", "View output from containers"},
	{"ls", "List running compose projects"},
	{"pause", "Pause services"},
	{"port", "List port mappings or print the public port for a specific mapping for the service"},
	{"ps", "List containers"},
	{"publish", "Publish compose application"},
	{"pull", "Pull service images"},
	{"push", "Push service images"},
	{"restart", "Restart service containers"},
	{"rm", "Removes stopped service containers"},
	{"run", "Run a one-off command on a service"},
	{"scale", "Scale services "},
	{"start", "Start services"},
	{"stats", "Display a live stream of container(s) resource usage statistics"},
	{"stop", "Stop services"},
	{"top", "Display the running processes"},
	{"unpause", "Unpause services"},
	{"up", "Create and start containers"},
	{"version", "Show the Docker Compose version information"},
	{"volumes", "List volumes"},
	{"wait", "Block until containers of all (or specified) services stop."},
	{"watch", "Watch build context for service and rebuild/refresh containers when files are updated"},
}

// Environ is the environment a Compose project is loaded in (tests set it:
// they run the command in-process).
var Environ = os.Environ

// load is the project for a command's services.
func (o *composeFlags) load(cmd *cobra.Command, services []string, extra ...cli.ProjectOptionsFn) (*types.Project, error) {
	opts := o.Options
	opts.Env = Environ()
	// env_file is read into environment and then dropped, as docker
	// compose loads a project: its config hash covers the values, not the
	// files.
	return compose.Load(cmd.Context(), opts, services, append([]cli.ProjectOptionsFn{cli.WithDiscardEnvFile}, extra...)...)
}

// model is the project's raw model.
func (o *composeFlags) model(cmd *cobra.Command, extra ...cli.ProjectOptionsFn) (map[string]any, error) {
	opts := o.Options
	opts.Env = Environ()
	return compose.LoadModel(cmd.Context(), opts, extra...)
}

type composeConfigOptions struct {
	format, hash, output                                             string
	quiet, noInterpolate, noNormalize, noPaths, noConsistency        bool
	noEnvResolution, resolveDigests, lockDigests                     bool
	services, volumes, networks, models, profiles, images, vars, env bool
}

func (c *CLI) composeConfigCommand(o *composeFlags) *cobra.Command {
	var co composeConfigOptions
	cmd := &cobra.Command{
		Use:   "config [OPTIONS] [SERVICE...]",
		Short: "Parse, resolve and render compose file in canonical format",
		RunE: func(cmd *cobra.Command, args []string) error {
			if co.resolveDigests || co.lockDigests {
				return fmt.Errorf("`docker compose config --resolve-image-digests` and `--lock-image-digests` are not supported yet")
			}
			if o.Compatibility {
				co.noNormalize = true
			}
			fns := []cli.ProjectOptionsFn{
				cli.WithInterpolation(!co.noInterpolate),
				cli.WithResolvedPaths(!co.noPaths),
				cli.WithNormalization(!co.noNormalize),
				cli.WithConsistency(!co.noConsistency),
				cli.WithDefaultProfiles(o.Profiles...),
				cli.WithDiscardEnvFile,
			}
			if co.noEnvResolution {
				fns = append(fns, cli.WithoutEnvironmentResolution)
			}
			project := func(services []string, more ...cli.ProjectOptionsFn) (*types.Project, error) {
				return o.load(cmd, services, append(slices.Clone(fns), more...)...)
			}
			out := c.streams.Out
			switch {
			case co.services:
				if co.noInterpolate {
					model, err := o.model(cmd, append(fns, cli.WithoutEnvironmentResolution)...)
					if err != nil {
						return err
					}
					services, _ := model["services"].(map[string]any)
					for name := range services {
						fmt.Fprintln(out, name)
					}
					return nil
				}
				p, err := project(nil, cli.WithoutEnvironmentResolution)
				if err != nil {
					return err
				}
				return p.ForEachService(p.ServiceNames(), func(name string, _ *types.ServiceConfig) error {
					fmt.Fprintln(out, name)
					return nil
				})
			case co.volumes, co.networks, co.models:
				p, err := project(nil, cli.WithoutEnvironmentResolution)
				if err != nil {
					return err
				}
				switch {
				case co.volumes:
					for name := range p.Volumes {
						fmt.Fprintln(out, name)
					}
				case co.networks:
					for name := range p.Networks {
						fmt.Fprintln(out, name)
					}
				default:
					for _, m := range p.Models {
						if m.Model != "" {
							fmt.Fprintln(out, m.Model)
						}
					}
				}
				return nil
			case co.hash != "":
				var services []string
				if co.hash != "*" {
					services = strings.Split(co.hash, ",")
				}
				p, err := project(nil, cli.WithoutEnvironmentResolution)
				if err != nil {
					return err
				}
				if p, err = p.WithSelectedServices(services, types.IgnoreDependencies); err != nil {
					return err
				}
				if err := compose.ApplyPlatforms(p, true); err != nil {
					return err
				}
				if !co.noEnvResolution {
					if p, err = p.WithServicesEnvironmentResolved(true); err != nil {
						return err
					}
				}
				for _, name := range p.ServiceNames() {
					s, err := p.GetService(name)
					if err != nil {
						return err
					}
					hash, err := compose.ServiceHash(s)
					if err != nil {
						return err
					}
					fmt.Fprintf(out, "%s %s\n", name, hash)
				}
				return nil
			case co.profiles:
				p, err := project(args)
				if err != nil {
					return err
				}
				set := map[string]bool{}
				for _, s := range p.AllServices() {
					for _, name := range s.Profiles {
						set[name] = true
					}
				}
				for _, name := range slices.Sorted(maps.Keys(set)) {
					fmt.Fprintln(out, name)
				}
				return nil
			case co.images:
				p, err := project(args)
				if err != nil {
					return err
				}
				for _, s := range p.Services {
					if s.Provider == nil || s.Image != "" || s.Build != nil {
						fmt.Fprintln(out, compose.ImageName(s, p.Name))
					}
					for _, image := range compose.HookImages(s, p.Name) {
						fmt.Fprintln(out, image)
					}
				}
				for name, j := range p.Jobs {
					job := types.ServiceConfig{Name: name, ContainerSpec: types.ContainerSpec{Image: j.Image}}
					fmt.Fprintln(out, compose.ImageName(job, p.Name))
				}
				return nil
			case co.vars:
				model, err := o.model(cmd, append(fns, cli.WithInterpolation(false),
					cli.WithoutEnvironmentResolution, cli.WithLoadOptions(loader.WithSkipValidation))...)
				if err != nil {
					return err
				}
				return c.composeVariables(template.ExtractVariables(model, template.DefaultPattern), co.format)
			case co.env:
				p, err := project(args)
				if err != nil {
					return err
				}
				for _, v := range p.Environment.Values() {
					fmt.Fprintln(out, v)
				}
				return nil
			}
			format := co.format
			if format == "" {
				format = "yaml"
			}
			var content []byte
			if co.noInterpolate {
				model, err := o.model(cmd, fns...)
				if err != nil {
					return err
				}
				if content, err = compose.FormatModel(model, format); err != nil {
					return err
				}
			} else {
				p, err := project(args)
				if err != nil {
					return err
				}
				if !co.noEnvResolution {
					if p, err = p.WithServicesEnvironmentResolved(true); err != nil {
						return err
					}
				}
				if !co.noConsistency {
					if err := p.CheckContainerNameUnicity(); err != nil {
						return err
					}
				}
				switch format {
				case "json":
					content, err = p.MarshalJSON()
				case "yaml":
					content, err = p.MarshalYAML()
				default:
					return fmt.Errorf("unsupported format %q", format)
				}
				if err != nil {
					return err
				}
				content = bytes.ReplaceAll(content, []byte{'$'}, []byte{'$', '$'})
			}
			if co.quiet {
				return nil
			}
			if co.output != "" && len(content) > 0 {
				return os.WriteFile(co.output, content, 0o666)
			}
			_, err := out.Write(content)
			return err
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&co.format, "format", "", "Format the output. Values: [yaml | json]")
	fl.BoolVar(&co.resolveDigests, "resolve-image-digests", false, "Pin image tags to digests")
	fl.BoolVar(&co.lockDigests, "lock-image-digests", false, "Produces an override file with image digests")
	fl.BoolVarP(&co.quiet, "quiet", "q", false, "Only validate the configuration, don't print anything")
	fl.BoolVar(&co.noInterpolate, "no-interpolate", false, "Don't interpolate environment variables")
	fl.BoolVar(&co.noNormalize, "no-normalize", false, "Don't normalize compose model")
	fl.BoolVar(&co.noPaths, "no-path-resolution", false, "Don't resolve file paths")
	fl.BoolVar(&co.noConsistency, "no-consistency", false, "Don't check model consistency - warning: may produce invalid Compose output")
	fl.BoolVar(&co.noEnvResolution, "no-env-resolution", false, "Don't resolve service env files")
	fl.BoolVar(&co.services, "services", false, "Print the service names, one per line.")
	fl.BoolVar(&co.volumes, "volumes", false, "Print the volume names, one per line.")
	fl.BoolVar(&co.networks, "networks", false, "Print the network names, one per line.")
	fl.BoolVar(&co.models, "models", false, "Print the model names, one per line.")
	fl.BoolVar(&co.profiles, "profiles", false, "Print the profile names, one per line.")
	fl.BoolVar(&co.images, "images", false, "Print the image names, one per line.")
	fl.StringVar(&co.hash, "hash", "", "Print the service config hash, one per line.")
	fl.BoolVar(&co.vars, "variables", false, "Print model variables and default values.")
	fl.BoolVar(&co.env, "environment", false, "Print environment used for interpolation.")
	fl.StringVarP(&co.output, "output", "o", "", "Save to file (default to stdout)")
	return cmd
}

// composeVariables prints config --variables: a table, or yaml or json.
func (c *CLI) composeVariables(vars map[string]template.Variable, format string) error {
	switch format {
	case "yaml":
		data, err := yaml.Marshal(vars)
		if err != nil {
			return err
		}
		_, err = c.streams.Out.Write(data)
		return err
	case "json":
		data, err := json.Marshal(vars)
		if err != nil {
			return err
		}
		fmt.Fprintln(c.streams.Out, string(data))
		return nil
	}
	w := tabwriter.NewWriter(c.streams.Out, 20, 1, 3, ' ', 0)
	fmt.Fprintln(w, "NAME\tREQUIRED\tDEFAULT VALUE\tALTERNATE VALUE")
	for name, v := range vars {
		fmt.Fprintf(w, "%s\t%t\t%s\t%s\n", name, v.Required, v.DefaultValue, v.PresenceValue)
	}
	return w.Flush()
}

func (c *CLI) composeVersionCommand() *cobra.Command {
	var short bool
	var format string
	cmd := &cobra.Command{
		Use:   "version [OPTIONS]",
		Short: "Show the Docker Compose version information",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if short {
				fmt.Fprintln(c.streams.Out, compose.Version)
				return nil
			}
			if format == "json" {
				data, _ := json.Marshal(map[string]string{"version": "v" + compose.Version})
				fmt.Fprintln(c.streams.Out, string(data))
				return nil
			}
			// Micropod's own name, never Docker's, with the Compose release
			// it matches (tools read the version number).
			fmt.Fprintf(c.streams.Out, "Micropod Compose version v%s\n", compose.Version)
			return nil
		},
	}
	cmd.Flags().BoolVar(&short, "short", false, "Shows only Compose's version number")
	cmd.Flags().StringVarP(&format, "format", "f", "", "Format the output. Values: [pretty | json]. (Default: pretty)")
	return cmd
}
