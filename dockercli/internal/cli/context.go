package cli

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/config"
	"github.com/castlemilk/micropod/dockercli/internal/endpoint"
	"github.com/castlemilk/micropod/dockercli/internal/format"
)

// contextRow is one `docker context ls` row; its JSON is docker's.
type contextRow struct {
	Current        bool
	Description    string
	DockerEndpoint string
	Error          string
	Name           string
}

const defaultContextListFormat = "table {{.Name}}{{if .Current}} *{{end}}\t{{.Description}}\t{{.DockerEndpoint}}\t{{.Error}}"

var contextListHeader = map[string]string{
	"Name": "NAME", "Description": "DESCRIPTION", "DockerEndpoint": "DOCKER ENDPOINT", "Error": "ERROR",
}

const dockerHostWarning = "Warning: DOCKER_HOST environment variable overrides the active context. To use a context, " +
	"either set the global --context flag, or unset DOCKER_HOST environment variable."

func (c *CLI) contextCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "context",
		Short: "Manage contexts",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return nil
			}
			return fmt.Errorf("docker: unknown command: docker context %s\n\nRun 'docker context --help' for more information",
				args[0])
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Fprint(c.streams.Out, cmd.UsageString())
			return nil
		},
	}
	cmd.AddCommand(c.contextLs(), c.contextShow(), c.contextInspect(), c.contextUse(), c.contextCreate(), c.contextRm())
	for _, name := range []string{"export", "import", "update"} {
		cmd.AddCommand(stub(command{name: "context " + name, short: "Not served yet"}))
	}
	return cmd
}

// currentContext is the context docker would call current: --context,
// then -H or DOCKER_HOST ("default"), then DOCKER_CONTEXT, then the
// configuration's.
func (c *CLI) currentContext() (string, error) {
	r, err := c.resolved()
	if err != nil {
		return "", err
	}
	return r.Context, nil
}

// defaultHost is the default context's endpoint: -H or DOCKER_HOST as
// docker shows it, else, where docker shows /var/run/docker.sock, the
// Micropod machine's socket that this command really uses.
func (c *CLI) defaultHost() string {
	if len(c.hosts) == 1 {
		if h, err := endpoint.ParseHost(c.hosts[0]); err == nil {
			return h
		}
	}
	if v := c.getenv(endpoint.EnvHost); v != "" {
		if h, err := endpoint.ParseHost(v); err == nil {
			return h
		}
	}
	return c.machineHost()
}

func (c *CLI) contextLs() *cobra.Command {
	var formatFlag string
	var quiet bool
	cmd := &cobra.Command{
		Use:     "ls [OPTIONS]",
		Aliases: []string{"list"},
		Short:   "List contexts",
		Args:    noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			current, err := c.currentContext()
			if err != nil {
				return err
			}
			stored, err := c.Store().List()
			if err != nil {
				return err
			}
			rows := []any{contextRow{
				Name: config.DefaultContext, Current: current == config.DefaultContext,
				Description: config.DefaultDescription, DockerEndpoint: c.defaultHost(),
			}}
			for _, ctx := range stored {
				rows = append(rows, contextRow{
					Name: ctx.Name, Current: ctx.Name == current, Description: ctx.Description(),
					DockerEndpoint: ctx.DockerHost(),
				})
			}
			f := formatFlag
			switch {
			case quiet:
				f = "{{.Name}}"
			case f == "" || f == format.TableKey:
				f = defaultContextListFormat
			case format.IsJSON(f):
				f = format.JSONTemplate
			}
			if err := format.Write(c.streams.Out, "", f, contextListHeader, rows); err != nil {
				return err
			}
			if c.getenv(endpoint.EnvHost) != "" {
				fmt.Fprintln(c.streams.Err, dockerHostWarning)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&formatFlag, "format", "", "Format output using a custom template:\n'table':            Print output in table format with column headers (default)\n'table TEMPLATE':   Print output in table format using the given Go template\n'json':             Print in JSON format\n'TEMPLATE':         Print output using the given Go template.")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "Only show context names")
	return cmd
}

func (c *CLI) contextShow() *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Print the name of the current context",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			current, err := c.currentContext()
			if err != nil {
				return err
			}
			fmt.Fprintln(c.streams.Out, current)
			return nil
		},
	}
}

// inspected is `docker context inspect`'s object.
type inspected struct {
	Name        string
	Metadata    map[string]any
	Endpoints   map[string]config.Endpoint
	TLSMaterial map[string]any
	Storage     struct {
		MetadataPath string
		TLSPath      string
	}
}

func (c *CLI) contextInspect() *cobra.Command {
	var formatFlag string
	cmd := &cobra.Command{
		Use:   "inspect [OPTIONS] [CONTEXT] [CONTEXT...]",
		Short: "Display detailed information on one or more contexts",
		RunE: func(cmd *cobra.Command, args []string) error {
			names := args
			if len(names) == 0 {
				current, err := c.currentContext()
				if err != nil {
					return err
				}
				names = []string{current}
			}
			var out []any
			var failed error
			for _, name := range names {
				obj, err := c.inspectContext(name)
				if err != nil {
					failed = err
					break
				}
				out = append(out, obj)
			}
			if formatFlag != "" && !format.IsJSON(formatFlag) {
				if failed != nil {
					return failed
				}
				return format.Write(c.streams.Out, "", formatFlag, nil, out)
			}
			if out == nil {
				out = []any{}
			}
			if err := format.Indented(c.streams.Out, out); err != nil {
				return err
			}
			return failed
		},
	}
	cmd.Flags().StringVarP(&formatFlag, "format", "f", "", "Format output using a custom template:\n'json':             Print in JSON format\n'TEMPLATE':         Print output using the given Go template.")
	return cmd
}

func (c *CLI) inspectContext(name string) (inspected, error) {
	obj := inspected{Name: name, TLSMaterial: map[string]any{}}
	if name == config.DefaultContext {
		obj.Metadata = map[string]any{}
		obj.Endpoints = map[string]config.Endpoint{"docker": {Host: c.defaultHost()}}
		obj.Storage.MetadataPath, obj.Storage.TLSPath = "<IN MEMORY>", "<IN MEMORY>"
		return obj, nil
	}
	ctx, err := c.Store().Get(name)
	if err != nil {
		return obj, err
	}
	obj.Metadata = ctx.Metadata
	if obj.Metadata == nil {
		obj.Metadata = map[string]any{}
	}
	obj.Endpoints = ctx.Endpoints
	for endpoint, files := range c.Store().TLSFiles(name) {
		obj.TLSMaterial[endpoint] = files
	}
	obj.Storage.MetadataPath, obj.Storage.TLSPath = c.Store().MetaDir(name), c.Store().TLSDir(name)
	return obj, nil
}

func (c *CLI) contextUse() *cobra.Command {
	return &cobra.Command{
		Use:   "use CONTEXT",
		Short: "Set the current docker context",
		Args:  exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if name != config.DefaultContext {
				if _, err := c.Store().Get(name); err != nil {
					return err
				}
			}
			cfg, err := c.Config()
			if err != nil {
				return err
			}
			cfg.SetCurrentContext(name)
			if err := cfg.Save(); err != nil {
				return err
			}
			fmt.Fprintln(c.streams.Out, name)
			fmt.Fprintf(c.streams.Err, "Current context is now %q\n", name)
			if name != config.DefaultContext && c.getenv(endpoint.EnvHost) != "" {
				fmt.Fprintf(c.streams.Err, "Warning: DOCKER_HOST environment variable overrides the active context. "+
					"To use %q, either set the global --context flag, or unset DOCKER_HOST environment variable.\n", name)
			}
			return nil
		},
	}
}

func (c *CLI) contextCreate() *cobra.Command {
	var description, docker, from string
	cmd := &cobra.Command{
		Use:   "create [OPTIONS] CONTEXT",
		Short: "Create a context",
		Args:  exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := config.ValidateName(name); err != nil {
				return err
			}
			if c.Store().Exists(name) {
				return fmt.Errorf("context %q already exists", name)
			}
			ctx := config.Context{Name: name, Metadata: map[string]any{}, Endpoints: map[string]config.Endpoint{}}
			if docker != "" {
				ep, err := parseDockerEndpoint(docker)
				if err != nil {
					return err
				}
				ctx.Endpoints["docker"] = ep
				if description != "" {
					ctx.Metadata["Description"] = description
				}
			} else {
				source := from
				if source == "" {
					current, err := c.currentContext()
					if err != nil {
						return err
					}
					source = current
				}
				base, err := c.inspectContext(source)
				if err != nil {
					return err
				}
				if len(base.TLSMaterial) > 0 {
					return errors.New("micropod docker: context " + strconv.Quote(source) +
						" has TLS material; copying it into a new context is not supported yet")
				}
				ctx.Endpoints = base.Endpoints
				d, _ := base.Metadata["Description"].(string)
				if source == config.DefaultContext {
					d = config.DefaultDescription
				}
				if description != "" {
					d = description
				}
				if d != "" {
					ctx.Metadata["Description"] = d
				}
			}
			if err := c.Store().Create(ctx); err != nil {
				return err
			}
			fmt.Fprintln(c.streams.Out, name)
			fmt.Fprintf(c.streams.Err, "Successfully created context %q\n", name)
			return nil
		},
	}
	cmd.Flags().StringVar(&description, "description", "", "Description of the context")
	cmd.Flags().StringVar(&docker, "docker", "", "set the docker endpoint")
	cmd.Flags().StringVar(&from, "from", "", "create context from a named context")
	return cmd
}

// parseDockerEndpoint reads `--docker host=…,skip-tls-verify=…`.
func parseDockerEndpoint(spec string) (config.Endpoint, error) {
	var ep config.Endpoint
	for _, kv := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return ep, fmt.Errorf("unable to parse docker endpoint options: %q", spec)
		}
		switch k {
		case "host":
			host, err := endpoint.ParseHost(v)
			if err != nil {
				return ep, err
			}
			ep.Host = host
		case "skip-tls-verify":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return ep, fmt.Errorf("invalid skip-tls-verify %q", v)
			}
			ep.SkipTLSVerify = b
		case "ca", "cert", "key":
			return ep, errors.New("micropod docker: TLS material in a context (" + k + "=) is not supported yet")
		default:
			return ep, fmt.Errorf("unrecognized config key: %s", k)
		}
	}
	return ep, nil
}

func (c *CLI) contextRm() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:     "rm CONTEXT [CONTEXT...]",
		Aliases: []string{"remove"},
		Short:   "Remove one or more contexts",
		Args:    minArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := c.Config()
			if err != nil {
				return err
			}
			var errs []string
			for _, name := range args {
				if name == config.DefaultContext {
					errs = append(errs, `context "default" cannot be removed`)
					continue
				}
				if !c.Store().Exists(name) {
					errs = append(errs, fmt.Sprintf("context %q does not exist", name))
					continue
				}
				if cfg.CurrentContext == name {
					if !force {
						errs = append(errs, fmt.Sprintf("context %q is in use, set -f flag to force remove", name))
						continue
					}
					cfg.SetCurrentContext(config.DefaultContext)
					if err := cfg.Save(); err != nil {
						errs = append(errs, err.Error())
						continue
					}
				}
				if err := c.Store().Remove(name); err != nil {
					errs = append(errs, err.Error())
					continue
				}
				fmt.Fprintln(c.streams.Out, name)
			}
			if len(errs) > 0 {
				return errors.New(strings.Join(errs, "\n"))
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Force the removal of a context in use")
	return cmd
}

func exactArgs(n int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) == n {
			return nil
		}
		return &StatusError{Status: fmt.Sprintf("%q requires exactly %d argument.\nSee '%s --help'.\n\nUsage:  %s\n\n%s",
			cmd.CommandPath(), n, cmd.CommandPath(), cmd.UseLine(), cmd.Short), Code: exitFailure}
	}
}

func minArgs(n int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) >= n {
			return nil
		}
		return &StatusError{Status: fmt.Sprintf("%q requires at least %d argument.\nSee '%s --help'.\n\nUsage:  %s\n\n%s",
			cmd.CommandPath(), n, cmd.CommandPath(), cmd.UseLine(), cmd.Short), Code: exitFailure}
	}
}
