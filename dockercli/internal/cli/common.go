package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"text/template"
	"time"

	"github.com/distribution/reference"
	"github.com/docker/go-units"
	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/engine"
	"github.com/castlemilk/micropod/dockercli/internal/format"
	"github.com/castlemilk/micropod/dockercli/internal/opts"
)

// Now is the clock the command reads ("5 minutes ago"); the conformance
// suite sets it to when the upstream CLI's output was recorded.
var Now = time.Now

// joinErrors is docker's errors.Join: one error per line.
func joinErrors(errs []error) error {
	if len(errs) == 0 {
		return nil
	}
	return errors.Join(errs...)
}

// eachName runs op on every name in order and prints the names that
// succeeded, as docker's stop, kill, rm, pause and the like do.
func (c *CLI) eachName(names []string, op func(name string) error) error {
	var errs []error
	for _, name := range names {
		if err := op(name); err != nil {
			errs = append(errs, err)
			continue
		}
		fmt.Fprintln(c.streams.Out, name)
	}
	return joinErrors(errs)
}

// notFoundError is a client-side not-found error, printed as is.
type notFoundError string

func (e notFoundError) Error() string { return string(e) }

// isNotFound is an engine 404 (or the client's own not found).
func isNotFound(err error) bool {
	var api *engine.APIError
	var nf notFoundError
	return errors.As(err, &api) && api.Status == 404 || errors.As(err, &nf)
}

// confirm asks docker's [y/N] question on stdin; anything but y (either
// case) is no.
func (c *CLI) confirm(message string) bool {
	fmt.Fprint(c.streams.Out, message+" [y/N] ")
	sc := bufio.NewScanner(c.streams.In)
	return sc.Scan() && strings.EqualFold(strings.TrimSpace(sc.Text()), "y")
}

// confirmOn is confirm for a command that changes the engine: the engine
// is resolved first (a configured one that is not answering fails here,
// before the question), and the question names it when it is not a
// Micropod engine.
func (c *CLI) confirmOn(cmd *cobra.Command, message string) (bool, error) {
	d, err := c.Decide(cmd.Context())
	if err != nil {
		return false, err
	}
	if d.Host != c.machineHost() && (d.Identity == nil || !d.Identity.Micropod) {
		question := "\nAre you sure you want to continue?"
		message = strings.Replace(message, question,
			"\nThis acts on the engine at "+d.Host+", which is not a Micropod engine."+question, 1)
	}
	return c.confirm(message), nil
}

// cancelled ends a command the user declined, as docker does: nothing
// more printed, exit 0.
func cancelled() error { return &StatusError{Code: exitOK} }

// truncateID is docker's 12-character ID (an algorithm prefix dropped).
func truncateID(id string) string {
	if i := strings.IndexByte(id, ':'); i >= 0 {
		id = id[i+1:]
	}
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// ellipsis shortens s to n runes, the last one "…".
func ellipsis(s string, n int) string {
	r := []rune(s)
	if n <= 0 {
		return ""
	}
	if len(r) <= n {
		return s
	}
	if n == 1 {
		return string(r[0])
	}
	return string(r[:n-1]) + "…"
}

// since is "5 minutes ago".
func since(t time.Time) string {
	return units.HumanDuration(Now().UTC().Sub(t)) + " ago"
}

// humanSize is docker's size with three significant digits.
func humanSize(n int64) string { return units.HumanSizeWithPrecision(float64(n), 3) }

// familiar is a reference as docker prints it: docker.io/library/ dropped.
func familiar(ref string) string {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ref
	}
	return reference.FamiliarString(named)
}

// listFormat is docker's choice of a list's template: "" and table are the
// table (the quiet template with --quiet); anything else, json included,
// is used as given, --quiet or not.
func listFormat(f string, quiet bool, table, quietTemplate string) string {
	if f == "" || f == format.TableKey {
		if quiet {
			return quietTemplate
		}
		return table
	}
	return f
}

// configFormat is a list's format: the flag, else the config file's
// default (not with --quiet).
func (c *CLI) configFormat(flag, key string, quiet bool) string {
	if flag != "" {
		return flag
	}
	if quiet {
		return ""
	}
	if cfg, err := c.Config(); err == nil {
		return cfg.String(key)
	}
	return ""
}

// pruneFilters are the --filter values with the config file's
// pruneFilters merged in, as docker merges them.
func (c *CLI) pruneFilters(values *opts.FilterValue) (opts.Filters, error) {
	flt, err := values.Parsed()
	if err != nil {
		return nil, err
	}
	cfg, err := c.Config()
	if err != nil {
		return flt, nil
	}
	for _, f := range cfg.Strings("pruneFilters") {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		switch {
		case k == "label" && flt["label!"][v], k == "label!" && flt["label"][v]:
			continue
		}
		flt.Add(k, v)
	}
	return flt, nil
}

// executeTemplate runs a template over an empty row, as docker's ps does
// before it lists (to know the fields used).
func executeTemplate(f string, row any) error {
	t, err := template.New("").Funcs(format.Funcs()).Parse(format.Prepare(f))
	if err != nil {
		return err
	}
	return t.Execute(io.Discard, row)
}

// goTypeNames are docker's names for the values its templates run over,
// for the template errors that name them.
var goTypeNames = strings.NewReplacer(
	"*cli.containerRow", "*formatter.ContainerContext",
	"*cli.imageRow", "*formatter.imageContext",
	"*cli.volumeRow", "*formatter.volumeContext",
	"*cli.networkRow", "*network.networkContext",
	"*cli.statsRow", "*container.statsContext",
	"*cli.dfRow", "*formatter.diskUsageImagesContext",
	"*cli.contextRow", "*formatter.ClientContext",
	"*cli.searchRow", "*registry.searchContext",
	"cli.eventMessage", "events.Message",
)

// parseTemplate is a template parsed as docker's list commands parse
// theirs before listing, its error unwrapped.
func parseTemplate(f string) error {
	if _, err := format.Parse("", format.Prepare(f)); err != nil {
		var pe *format.ParseError
		if errors.As(err, &pe) {
			return pe.Err
		}
		return err
	}
	return nil
}

// filterQuery adds a filters query value when there are filters.
func filterQuery(q url.Values, encoded string) {
	if encoded != "" {
		q.Set("filters", encoded)
	}
}

func pluralize(word string, n int) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

// requireArgs is docker's RequiresMinArgs.
func requireArgs(n int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) >= n {
			return nil
		}
		return fmt.Errorf("%s: '%s' requires at least %d %s\n\nUsage:  %s\n\nSee '%s --help' for more information",
			cmd.Root().Name(), cmd.CommandPath(), n, pluralize("argument", n), cmd.UseLine(), cmd.CommandPath())
	}
}

// maxArgs is docker's RequiresMaxArgs.
func maxArgs(n int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) <= n {
			return nil
		}
		return fmt.Errorf("%s: '%s' requires at most %d %s\n\nUsage:  %s\n\nRun '%s --help' for more information",
			cmd.Root().Name(), cmd.CommandPath(), n, pluralize("argument", n), cmd.UseLine(), cmd.CommandPath())
	}
}

// exactly is docker's ExactArgs.
func exactly(n int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) == n {
			return nil
		}
		return fmt.Errorf("%s: '%s' requires %d %s\n\nUsage:  %s\n\nRun '%s --help' for more information",
			cmd.Root().Name(), cmd.CommandPath(), n, pluralize("argument", n), cmd.UseLine(), cmd.CommandPath())
	}
}

// rangeArgs is docker's RequiresRangeArgs.
func rangeArgs(lo, hi int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) >= lo && len(args) <= hi {
			return nil
		}
		return fmt.Errorf("%s: '%s' requires at least %d and at most %d %s\n\nUsage:  %s\n\nRun '%s --help' for more information",
			cmd.Root().Name(), cmd.CommandPath(), lo, hi, pluralize("argument", hi), cmd.UseLine(), cmd.CommandPath())
	}
}

// noArgs is docker's NoArgs: a group names the unknown subcommand.
func noArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	if cmd.HasSubCommands() {
		return fmt.Errorf("%s: unknown command: %s %s\n\nUsage:  %s\n\nRun '%s --help' for more information",
			cmd.Root().Name(), cmd.CommandPath(), args[0], cmd.UseLine(), cmd.CommandPath())
	}
	return fmt.Errorf("%s: '%s' accepts no arguments\n\nUsage:  %s\n\nRun '%s --help' for more information",
		cmd.Root().Name(), cmd.CommandPath(), cmd.UseLine(), cmd.CommandPath())
}

// client is the engine client, an error printed as docker prints it.
func (c *CLI) api(cmd *cobra.Command) (*engine.Client, context.Context, error) {
	ctx := cmd.Context()
	client, err := c.Client(ctx)
	return client, ctx, err
}

// stdinFile is stdin when it is a file (a terminal check needs one).
func (c *CLI) stdinFile() *os.File {
	f, _ := c.streams.In.(*os.File)
	return f
}

func readAll(r io.Reader) []byte {
	b, _ := io.ReadAll(r)
	return b
}
