package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/docker/go-units"
	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/engine"
	"github.com/castlemilk/micropod/dockercli/internal/format"
	"github.com/castlemilk/micropod/dockercli/internal/stream"
)

// Images and containers as files: save, load, import, export, commit and
// history, each through the engine's API as docker's are.

// outputFile is docker's -o: written beside its destination and renamed
// into place once complete (0600), so a failed copy leaves nothing half
// written.
type outputFile struct {
	tmp  *os.File
	dest string
}

func createOutput(dest string) (*outputFile, error) {
	tmp, err := os.CreateTemp(filepath.Dir(dest), "."+filepath.Base(dest)+".*")
	if err != nil {
		return nil, err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return nil, err
	}
	return &outputFile{tmp: tmp, dest: dest}, nil
}

func (o *outputFile) Write(p []byte) (int, error) { return o.tmp.Write(p) }

// finish keeps the file when ok, else removes it.
func (o *outputFile) finish(ok bool) error {
	err := o.tmp.Close()
	if !ok || err != nil {
		os.Remove(o.tmp.Name())
		return err
	}
	return os.Rename(o.tmp.Name(), o.dest)
}

// writeStream copies body to -o's file or to stdout (never a terminal).
func (c *CLI) writeStream(output, what string, get func() (io.ReadCloser, error)) error {
	if output == "" {
		if stream.IsTerminal(c.streams.Out) {
			return errors.New("cowardly refusing to save to a terminal. Use the -o flag or redirect")
		}
		body, err := get()
		if err != nil {
			return err
		}
		defer body.Close()
		_, err = io.Copy(c.streams.Out, body)
		return err
	}
	out, err := createOutput(output)
	if err != nil {
		return fmt.Errorf("failed to %s: %w", what, err)
	}
	body, err := get()
	if err != nil {
		_ = out.finish(false)
		return err
	}
	defer body.Close()
	if _, err := io.Copy(out, body); err != nil {
		_ = out.finish(false)
		return err
	}
	return out.finish(true)
}

// platformsQuery is docker's encoding of --platform values (JSON, one each).
func platformsQuery(values []string) ([]string, error) {
	var out []string
	for _, v := range values {
		p, err := parsePlatform(v)
		if err != nil {
			return nil, fmt.Errorf("invalid platform: %w", err)
		}
		data, _ := json.Marshal(p)
		out = append(out, string(data))
	}
	return out, nil
}

func (c *CLI) saveCommand(name string) *cobra.Command {
	var output string
	var platforms []string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] IMAGE [IMAGE...]",
		Short: "Save one or more images to a tar archive (streamed to STDOUT by default)",
		Args:  requireArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			plats, err := platformsQuery(platforms)
			if err != nil {
				return err
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			q := url.Values{"names": args}
			if len(plats) > 0 {
				q["platform"] = plats
			}
			return c.writeStream(output, "save image", func() (io.ReadCloser, error) {
				resp, err := client.Request(ctx, http.MethodGet, "/images/get", q, nil, nil)
				if err != nil {
					return nil, err
				}
				return resp.Body, nil
			})
		},
		DisableFlagsInUseLine: true,
	}
	fl := cmd.Flags()
	fl.StringVarP(&output, "output", "o", "", "Write to a file, instead of STDOUT")
	fl.StringSliceVar(&platforms, "platform", []string{}, `Save only the given platform(s). Formatted as a comma-separated list of "os[/arch[/variant]]" (e.g., "linux/amd64,linux/arm64/v8")`)
	_ = fl.SetAnnotation("platform", "version", []string{"1.48"})
	return cmd
}

func (c *CLI) loadCommand(name string) *cobra.Command {
	var input string
	var quiet bool
	var platforms []string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS]",
		Short: "Load an image from a tar archive or STDIN",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var in io.Reader = c.streams.In
			if input == "" {
				if f := c.stdinFile(); f != nil && stream.IsTerminal(f) {
					return errors.New("requested load from stdin, but stdin is empty")
				}
			} else {
				f, err := os.Open(input)
				if err != nil {
					return err
				}
				defer f.Close()
				in = f
			}
			plats, err := platformsQuery(platforms)
			if err != nil {
				return err
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			q := url.Values{"quiet": {"0"}}
			if quiet || !stream.IsTerminal(c.streams.Out) {
				q.Set("quiet", "1")
			}
			if len(plats) > 0 {
				q["platform"] = plats
			}
			resp, err := client.Request(ctx, http.MethodPost, "/images/load", q, in,
				http.Header{"Content-Type": {"application/x-tar"}})
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			return stream.DisplayMessages(resp.Body, c.streams.Out, stream.IsTerminal(c.streams.Out),
				stream.Width(c.streams.Out), nil)
		},
		DisableFlagsInUseLine: true,
	}
	fl := cmd.Flags()
	fl.StringVarP(&input, "input", "i", "", "Read from tar archive file, instead of STDIN")
	fl.BoolVarP(&quiet, "quiet", "q", false, "Suppress the load output")
	fl.StringSliceVar(&platforms, "platform", []string{}, `Load only the given platform(s). Formatted as a comma-separated list of "os[/arch[/variant]]" (e.g., "linux/amd64,linux/arm64/v8").`)
	_ = fl.SetAnnotation("platform", "version", []string{"1.48"})
	return cmd
}

func (c *CLI) importCommand(name string) *cobra.Command {
	var changes []string
	var message, platform string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] file|URL|- [REPOSITORY[:TAG]]",
		Short: "Import the contents from a tarball to create a filesystem image",
		Args:  requireArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			source := args[0]
			ref := ""
			if len(args) > 1 {
				ref = args[1]
			}
			var body io.Reader
			q := url.Values{}
			switch {
			case source == "-":
				body = c.streams.In
				q.Set("fromSrc", "-")
			case strings.HasPrefix(source, "https://"), strings.HasPrefix(source, "http://"):
				q.Set("fromSrc", source)
			default:
				f, err := os.Open(source)
				if err != nil {
					return err
				}
				defer f.Close()
				body = f
				q.Set("fromSrc", "-")
			}
			if ref != "" {
				if _, err := reference.ParseNormalizedNamed(ref); err != nil {
					return err
				}
				q.Set("repo", ref)
			}
			if message != "" {
				q.Set("message", message)
			}
			if platform != "" {
				p, err := parsePlatform(platform)
				if err != nil {
					return err
				}
				spec := p.OS + "/" + p.Architecture
				if p.Variant != "" {
					spec += "/" + p.Variant
				}
				q.Set("platform", spec)
			}
			for _, ch := range changes {
				q.Add("changes", ch)
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			resp, err := client.Request(ctx, http.MethodPost, "/images/create", q, body, nil)
			if err != nil {
				var api *engine.APIError
				if errors.As(err, &api) && api.Message == "fromImage is required" {
					return &hintedError{err: err, hint: "micropod docker: this engine does not import a filesystem " +
						"tarball as an image (POST /images/create?fromSrc); `docker load` loads an image `docker save` wrote"}
				}
				return err
			}
			defer resp.Body.Close()
			return stream.DisplayMessages(resp.Body, c.streams.Out, stream.IsTerminal(c.streams.Out),
				stream.Width(c.streams.Out), nil)
		},
		DisableFlagsInUseLine: true,
	}
	fl := cmd.Flags()
	fl.VarP(listValue{list: &changes, typ: "list"}, "change", "c", "Apply Dockerfile instruction to the created image")
	fl.StringVarP(&message, "message", "m", "", "Set commit message for imported image")
	fl.StringVar(&platform, "platform", c.getenv("DOCKER_DEFAULT_PLATFORM"), "Set platform if server is multi-platform capable")
	_ = fl.SetAnnotation("platform", "version", []string{"1.32"})
	return cmd
}

func (c *CLI) exportCommand(name string) *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] CONTAINER",
		Short: "Export a container's filesystem as a tar archive",
		Args:  exactly(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			if id == "" {
				return errors.New("invalid container name or ID: value is empty")
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			return c.writeStream(output, "export container", func() (io.ReadCloser, error) {
				resp, err := client.Request(ctx, http.MethodGet, "/containers/"+id+"/export", url.Values{}, nil, nil)
				if err != nil {
					return nil, err
				}
				return resp.Body, nil
			})
		},
		DisableFlagsInUseLine: true,
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "Write to a file, instead of STDOUT")
	return cmd
}

func (c *CLI) commitCommand(name string) *cobra.Command {
	var pause, noPause bool
	var message, author string
	var changes []string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] CONTAINER [REPOSITORY[:TAG]]",
		Short: "Create a new image from a container's changes",
		Args:  rangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flag("pause").Changed {
				if cmd.Flag("no-pause").Changed {
					return errors.New("conflicting options: --no-pause and --pause cannot be used together")
				}
				noPause = !pause
			}
			id := strings.TrimSpace(args[0])
			if id == "" {
				return errors.New("invalid container name or ID: value is empty")
			}
			q := url.Values{"container": {id}}
			if len(args) > 1 {
				ref, err := reference.ParseNormalizedNamed(args[1])
				if err != nil {
					return err
				}
				if _, ok := ref.(reference.Digested); ok {
					return errors.New("refusing to create a tag with a digest reference")
				}
				ref = reference.TagNameOnly(ref)
				q.Set("repo", ref.Name())
				if t, ok := ref.(reference.Tagged); ok {
					q.Set("tag", t.Tag())
				}
			}
			if message != "" {
				q.Set("comment", message)
			}
			if author != "" {
				q.Set("author", author)
			}
			for _, ch := range changes {
				q.Add("changes", ch)
			}
			if noPause {
				q.Set("pause", "0")
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			var res struct {
				ID string `json:"Id"`
			}
			if err := client.JSON(ctx, http.MethodPost, "/commit", q, nil, &res); err != nil {
				return err
			}
			fmt.Fprintln(c.streams.Out, res.ID)
			return nil
		},
		DisableFlagsInUseLine: true,
	}
	fl := cmd.Flags()
	fl.SetInterspersed(false)
	fl.BoolVarP(&pause, "pause", "p", true, "Pause container during commit (deprecated: use --no-pause instead)")
	_ = fl.MarkDeprecated("pause", "and enabled by default. Use --no-pause to disable pausing during commit.")
	fl.BoolVar(&noPause, "no-pause", false, "Disable pausing container during commit")
	fl.StringVarP(&message, "message", "m", "", "Commit message")
	fl.StringVarP(&author, "author", "a", "", `Author (e.g., "John Hannibal Smith <hannibal@a-team.com>")`)
	fl.VarP(listValue{list: &changes, typ: "list"}, "change", "c", "Apply Dockerfile instruction to the created image")
	return cmd
}

const (
	defaultHistoryTable  = "table {{.ID}}\t{{.CreatedSince}}\t{{.CreatedBy}}\t{{.Size}}\t{{.Comment}}"
	nonHumanHistoryTable = "table {{.ID}}\t{{.CreatedAt}}\t{{.CreatedBy}}\t{{.Size}}\t{{.Comment}}"
)

var historyHeader = map[string]string{
	"ID": "IMAGE", "CreatedSince": "CREATED", "CreatedAt": "CREATED AT", "CreatedBy": "CREATED BY", "Size": "SIZE",
	"Comment": "COMMENT",
}

type historyItem struct {
	ID        string `json:"Id"`
	Created   int64
	CreatedBy string
	Tags      []string
	Size      int64
	Comment   string
}

type historyRow struct {
	trunc, human bool
	h            historyItem
}

func (r *historyRow) MarshalJSON() ([]byte, error) { return format.MethodsJSON(r) }
func (r *historyRow) ID() string {
	if r.trunc {
		return truncateID(r.h.ID)
	}
	return r.h.ID
}
func (r *historyRow) CreatedAt() string { return time.Unix(r.h.Created, 0).Format(time.RFC3339) }
func (r *historyRow) CreatedSince() string {
	if !r.human {
		return r.CreatedAt()
	}
	if r.h.Created <= time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Unix() {
		return "N/A"
	}
	return since(time.Unix(r.h.Created, 0))
}
func (r *historyRow) CreatedBy() string {
	by := strings.ReplaceAll(r.h.CreatedBy, "\t", " ")
	if r.trunc {
		return ellipsis(by, 45)
	}
	return by
}
func (r *historyRow) Size() string {
	if r.human {
		return units.HumanSizeWithPrecision(float64(r.h.Size), 3)
	}
	return strconv.FormatInt(r.h.Size, 10)
}
func (r *historyRow) Comment() string { return r.h.Comment }

func (c *CLI) historyCommand(name string) *cobra.Command {
	var human, quiet, noTrunc bool
	var f, platform string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] IMAGE",
		Short: "Show the history of an image",
		Args:  exactly(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			q := url.Values{}
			if platform != "" {
				plats, err := platformsQuery([]string{platform})
				if err != nil {
					return err
				}
				q.Set("platform", plats[0])
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			var items []historyItem
			if err := client.GetJSON(ctx, "/images/"+args[0]+"/history", q, &items); err != nil {
				return err
			}
			tmpl := f
			if tmpl == "" || tmpl == format.TableKey {
				switch {
				case quiet:
					tmpl = "{{.ID}}"
				case !human:
					tmpl = nonHumanHistoryTable
				default:
					tmpl = defaultHistoryTable
				}
			}
			rows := make([]any, 0, len(items))
			for _, h := range items {
				rows = append(rows, &historyRow{trunc: !noTrunc, human: human, h: h})
			}
			return format.WriteHeader(c.streams.Out, "", tmpl, historyHeader, rows)
		},
		DisableFlagsInUseLine: true,
	}
	fl := cmd.Flags()
	fl.BoolVarP(&human, "human", "H", true, "Print sizes and dates in human readable format")
	fl.BoolVarP(&quiet, "quiet", "q", false, "Only show image IDs")
	fl.BoolVar(&noTrunc, "no-trunc", false, "Don't truncate output")
	fl.StringVar(&f, "format", "", "Format output using a custom template:\n'table':            Print output in table format with column headers (default)\n'table TEMPLATE':   Print output in table format using the given Go template\n'json':             Print in JSON format\n'TEMPLATE':         Print output using the given Go template.\nRefer to https://docs.docker.com/go/formatting/ for more information about formatting output with templates")
	fl.StringVar(&platform, "platform", "", `Show history for the given platform. Formatted as "os[/arch[/variant]]" (e.g., "linux/amd64")`)
	_ = fl.SetAnnotation("platform", "version", []string{"1.48"})
	return cmd
}
