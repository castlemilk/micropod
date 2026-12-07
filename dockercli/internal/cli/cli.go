// Package cli is Micropod's docker command: docker's command grammar,
// output formats and exit codes, served by Micropod's own code against the
// Micropod engine's Engine API. Commands it does not serve yet fail loudly,
// never silently differ.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/castlemilk/micropod/dockercli/internal/buildinfo"
	"github.com/castlemilk/micropod/dockercli/internal/config"
	"github.com/castlemilk/micropod/dockercli/internal/endpoint"
	"github.com/castlemilk/micropod/dockercli/internal/engine"
	"github.com/castlemilk/micropod/dockercli/internal/format"
	"github.com/castlemilk/micropod/dockercli/internal/stream"
)

// ServesFlag prints the commands this build serves, as a JSON array
// (hidden: for `micropod docker cli status`).
const ServesFlag = "--micropod-serves"

// DocsURL is where what this command serves is written down.
const DocsURL = "https://github.com/castlemilk/micropod/blob/master/docs/docker-cli.md"

// Exit codes, as docker's.
const (
	exitOK       = 0
	exitFailure  = 1
	exitTemplate = 64
	exitUsage    = 125
)

// Streams are the command's standard streams.
type Streams struct {
	In  io.Reader
	Out io.Writer
	Err io.Writer
}

// StatusError is an error with docker's exit code; Status is printed as
// is (nothing when empty).
type StatusError struct {
	Status string
	Code   int
}

func (e *StatusError) Error() string { return e.Status }

// CLI is one invocation.
type CLI struct {
	streams Streams
	getenv  func(string) string
	home    string

	configFlag  string
	contextFlag string
	hosts       []string
	debug       bool
	logLevel    string
	tls         bool
	tlsVerify   bool
	tlsCACert   string
	tlsCert     string
	tlsKey      string
	version     bool
	serves      bool

	cfg   *config.File
	store *config.Store

	decided *endpoint.Decision
	client  *engine.Client
	// readOnly: the command cannot change anything on an engine (access.go).
	readOnly bool
	// withheld: registries whose Micropod login was not sent, and said so.
	withheld map[string]bool

	// identify is replaced in tests.
	identify endpoint.Identifier
}

// Main runs the command and returns its exit code. args is the whole argv:
// invoked as docker-compose it is `docker compose`.
func Main(ctx context.Context, args []string, streams Streams, getenv func(string) string) int {
	c := &CLI{streams: streams, getenv: getenv}
	c.home = getenv("HOME")
	if c.home == "" {
		c.home, _ = os.UserHomeDir()
	}
	c.identify = defaultIdentify(getenv)
	rest := args
	if len(rest) > 0 {
		if base := filepath.Base(rest[0]); base == "docker-compose" {
			rest = append([]string{"compose"}, rest[1:]...)
		} else {
			rest = rest[1:]
		}
	}
	return c.run(ctx, rest)
}

// defaultIdentify asks the engine at a host whether it is Micropod's.
func defaultIdentify(getenv func(string) string) endpoint.Identifier {
	return func(ctx context.Context, host string) (engine.Identity, error) {
		client, err := engine.New(host, engine.Options{APIVersion: getenv("DOCKER_API_VERSION")})
		if err != nil {
			return engine.Identity{}, err
		}
		return client.Identify(ctx)
	}
}

func (c *CLI) run(ctx context.Context, args []string) int {
	root := c.rootCommand()
	root.SetArgs(args)
	root.SetIn(c.streams.In)
	root.SetOut(c.streams.Out)
	root.SetErr(c.streams.Err)
	err := root.ExecuteContext(ctx)
	if err == nil {
		return exitOK
	}
	err = typeNamed{err}
	var status *StatusError
	var parse *format.ParseError
	switch {
	case errors.As(err, &status):
		if status.Status != "" {
			fmt.Fprintln(c.streams.Err, goTypeNames.Replace(status.Status))
		}
		return status.Code
	case errors.As(err, &parse):
		fmt.Fprintln(c.streams.Err, parse.Error())
		return exitTemplate
	}
	fmt.Fprintln(c.streams.Err, err.Error())
	return exitFailure
}

// typeNamed is an error whose message names docker's Go types where it
// would name Micropod's (template errors print the type).
type typeNamed struct{ error }

func (e typeNamed) Error() string { return goTypeNames.Replace(e.error.Error()) }
func (e typeNamed) Unwrap() error { return e.error }

func (c *CLI) rootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:                   "docker [OPTIONS] COMMAND [ARG...]",
		Short:                 "Micropod's docker command: the docker command line on the Micropod engine",
		SilenceUsage:          true,
		SilenceErrors:         true,
		TraverseChildren:      true,
		DisableFlagsInUseLine: true,
		CompletionOptions:     cobra.CompletionOptions{DisableDefaultCmd: true},
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return nil
			}
			return fmt.Errorf("docker: unknown command: docker %s\n\nRun 'docker --help' for more information", args[0])
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if c.serves {
				// For Micropod's own tools (`micropod docker cli status`):
				// the commands this build serves.
				data, _ := json.Marshal(servedNames())
				fmt.Fprintln(c.streams.Out, string(data))
				return nil
			}
			if c.version {
				fmt.Fprintf(c.streams.Out, "Docker version %s, build %s\n", buildinfo.ClientVersion(), buildinfo.ShortRevision())
				return nil
			}
			return cmd.Help()
		},
	}
	root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		c.readOnly = isReadOnly(cmd)
		return c.flagsSupported(cmd)
	}
	f := root.Flags()
	f.StringVar(&c.configFlag, "config", "", "Location of client config files")
	f.StringVarP(&c.contextFlag, "context", "c", "",
		`Name of the context to use to connect to the daemon (overrides DOCKER_HOST env var and default context set with "docker context use")`)
	f.BoolVarP(&c.debug, "debug", "D", false, "Enable debug mode")
	f.StringArrayVarP(&c.hosts, "host", "H", nil, "Daemon socket to connect to")
	f.StringVarP(&c.logLevel, "log-level", "l", "info", `Set the logging level ("debug", "info", "warn", "error", "fatal")`)
	f.BoolVar(&c.tls, "tls", false, "Use TLS; implied by --tlsverify")
	f.StringVar(&c.tlsCACert, "tlscacert", "", "Trust certs signed only by this CA")
	f.StringVar(&c.tlsCert, "tlscert", "", "Path to TLS certificate file")
	f.StringVar(&c.tlsKey, "tlskey", "", "Path to TLS key file")
	f.BoolVar(&c.tlsVerify, "tlsverify", false, "Use TLS and verify the remote")
	f.BoolVarP(&c.version, "version", "v", false, "Print version information and quit")
	f.BoolVar(&c.serves, ServesFlag[2:], false, "Print the docker commands this build serves, as JSON")
	root.PersistentFlags().BoolP("help", "h", false, "Print usage")
	_ = root.PersistentFlags().MarkShorthandDeprecated("help", "use --help")
	root.PersistentFlags().Lookup("help").Hidden = true
	_ = f.MarkHidden(ServesFlag[2:])
	root.SetFlagErrorFunc(flagError)
	root.SetHelpTemplate(helpTemplate)
	root.SetUsageTemplate(usageTemplate)
	cobra.AddTemplateFunc("micropodGroups", groupedCommands)

	for _, cmd := range commands {
		if served := c.topLevel(cmd.name); served != nil && (cmd.served || cmd.partial) {
			root.AddCommand(served)
			continue
		}
		root.AddCommand(stub(cmd))
	}
	for _, sub := range root.Commands() {
		sub.SetFlagErrorFunc(flagError)
	}
	noFlagsInUseLine(root)
	return root
}

// flagsSupported is docker's check of flags that need a newer engine API
// than the engine speaks: named, with both versions.
func (c *CLI) flagsSupported(cmd *cobra.Command) error {
	var errs []error
	var current string
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		want := f.Annotations["version"]
		if !f.Changed || len(want) == 0 {
			return
		}
		if current == "" {
			client, ctx, err := c.api(cmd)
			if err != nil {
				errs = append(errs, err)
				return
			}
			if current, err = client.APIVersion(ctx); err != nil {
				errs = append(errs, err)
				return
			}
		}
		if engine.Less(current, want[0]) {
			errs = append(errs, fmt.Errorf(`"--%s" requires API version %s, but the Docker daemon API version is %s`,
				f.Name, want[0], current))
		}
	})
	return errors.Join(errs...)
}

// flagError is docker's answer to a flag it does not know: exit 125.
func flagError(cmd *cobra.Command, err error) error {
	if err == nil {
		return nil
	}
	return &StatusError{
		Status: fmt.Sprintf("%s\n\nUsage:  %s\n\nRun '%s --help' for more information", err, cmd.UseLine(),
			cmd.CommandPath()),
		Code: exitUsage,
	}
}

// stub is a docker command this program does not serve: whatever its
// arguments, it fails loudly with docker's exit code for a command the
// daemon refused (125 for run, 1 otherwise).
func stub(cmd command) *cobra.Command {
	use := cmd.name
	if i := strings.LastIndex(use, " "); i >= 0 {
		use = use[i+1:]
	}
	if cmd.name == "run" {
		use = runUsage
	}
	return &cobra.Command{
		Use:                use,
		Short:              cmd.short,
		DisableFlagParsing: true,
		RunE: func(cc *cobra.Command, args []string) error {
			return unsupportedError(cmd, args)
		},
	}
}

func unsupportedError(cmd command, args []string) error {
	what := "docker " + cmd.name
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") && isGroup(cmd) {
		what += " " + args[0]
	}
	var msg string
	switch {
	case cmd.refused != "":
		msg = fmt.Sprintf("`%s` is not available: %s", what, cmd.refused)
	default:
		msg = fmt.Sprintf("`%s` is not supported yet; Micropod's docker serves: %s (%s)",
			what, strings.Join(servedNames(), ", "), DocsURL)
	}
	if cmd.name == "run" {
		// docker's own prefix and hint for a run that failed.
		return &StatusError{Status: "docker: " + msg + "\n\nRun 'docker run --help' for more information", Code: exitUsage}
	}
	return &StatusError{Status: "micropod docker: " + msg, Code: exitFailure}
}

func isGroup(cmd command) bool { return cmd.group == groupManagement || cmd.group == groupSwarm }

// servedSubcommands are subcommands served in a group that was already
// listed while they were not: named, so that `--micropod-serves` and
// `micropod docker cli status` show them.
var servedSubcommands = []string{"buildx imagetools inspect"}

func servedNames() []string {
	names := slices.Clone(servedSubcommands)
	for _, cmd := range commands {
		if cmd.served {
			names = append(names, cmd.name)
		}
	}
	sort.Strings(names)
	return names
}

// Config is config.json, read once.
func (c *CLI) Config() (*config.File, error) {
	if c.cfg != nil {
		return c.cfg, nil
	}
	cfg, err := config.Load(c.configDir())
	if err != nil {
		return nil, err
	}
	c.cfg = cfg
	return cfg, nil
}

func (c *CLI) configDir() string { return config.Dir(c.configFlag, c.getenv) }

// Store is the context store.
func (c *CLI) Store() *config.Store {
	if c.store == nil {
		c.store = config.NewStore(c.configDir())
	}
	return c.store
}

// resolved is docker's resolution of the endpoint.
func (c *CLI) resolved() (endpoint.Resolved, error) {
	cfg, err := c.Config()
	if err != nil {
		return endpoint.Resolved{}, err
	}
	return endpoint.Resolve(endpoint.Inputs{
		FlagHosts: c.hosts, FlagContext: c.contextFlag, Getenv: c.getenv, Config: cfg, Store: c.Store(),
	})
}

// machineHost is the Micropod machine's socket.
func (c *CLI) machineHost() string { return endpoint.MachineHost(c.getenv, c.home) }

// passthrough is MICROPOD_DOCKER_PASSTHROUGH=1.
func (c *CLI) passthrough() bool { return c.getenv(endpoint.EnvPassthrough) == "1" }

// Decide resolves and decides the endpoint once, printing its notice.
func (c *CLI) Decide(ctx context.Context) (endpoint.Decision, error) {
	if c.decided != nil {
		return *c.decided, nil
	}
	if c.tls || c.tlsVerify || c.tlsCACert != "" || c.tlsCert != "" || c.tlsKey != "" {
		return endpoint.Decision{}, &engine.UnsupportedError{What: "TLS to the engine (--tls, --tlsverify)"}
	}
	r, err := c.resolved()
	if err != nil {
		return endpoint.Decision{}, err
	}
	d, err := endpoint.Decide(ctx, r, c.passthrough(), c.readOnly, c.machineHost(), c.identify)
	if err != nil {
		return endpoint.Decision{}, err
	}
	if d.Notice != "" {
		fmt.Fprintln(c.streams.Err, d.Notice)
	}
	if d.Aside != "" && stream.IsTerminal(c.streams.Err) {
		fmt.Fprintln(c.streams.Err, d.Aside)
	}
	c.decided = &d
	return d, nil
}

// Client is the engine client for the decided endpoint.
func (c *CLI) Client(ctx context.Context) (*engine.Client, error) {
	if c.client != nil {
		return c.client, nil
	}
	d, err := c.Decide(ctx)
	if err != nil {
		return nil, err
	}
	client, err := engine.New(d.Host, engine.Options{APIVersion: c.getenv("DOCKER_API_VERSION")})
	if err != nil {
		return nil, err
	}
	if d.Identity != nil {
		client.Seed(d.Identity.Ping)
	}
	c.client = client
	return client, nil
}

const usageTemplate = `Usage:  {{.UseLine}}{{if .HasAvailableSubCommands}}

Commands:
{{- range .Commands}}{{if .IsAvailableCommand}}
  {{rpad .Name .NamePadding}} {{.Short}}{{end}}{{end}}{{end}}{{if .HasAvailableLocalFlags}}

Options:
{{.LocalFlags.FlagUsages | trimTrailingWhitespaces}}{{end}}

Run '{{.CommandPath}} COMMAND --help' for more information on a command.
`

const helpTemplate = `{{if eq .CommandPath "docker"}}Usage:  docker [OPTIONS] COMMAND

{{.Short}}. Commands marked * are not served yet;
commands marked - are not available on Micropod.
{{micropodGroups}}
Global Options:
{{.LocalFlags.FlagUsages | trimTrailingWhitespaces}}

Run 'docker COMMAND --help' for more information on a command.

What Micropod's docker serves: ` + DocsURL + `
{{else}}{{with (or .Long .Short)}}{{.}}

{{end}}{{.UsageString}}{{end}}`

// groupedCommands is the root help's command list.
func groupedCommands() string {
	var b strings.Builder
	for _, group := range []string{groupCommon, groupManagement, groupSwarm, groupOther} {
		fmt.Fprintf(&b, "\n%s:\n", group)
		for _, cmd := range commands {
			if cmd.group != group {
				continue
			}
			mark := " "
			switch {
			case cmd.refused != "":
				mark = "-"
			case !cmd.served:
				mark = "*"
			}
			fmt.Fprintf(&b, "  %-11s%s %s\n", cmd.name, mark, cmd.short)
		}
	}
	return b.String()
}
