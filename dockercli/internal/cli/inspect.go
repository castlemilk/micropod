package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/apitypes"
	"github.com/castlemilk/micropod/dockercli/internal/engine"
	"github.com/castlemilk/micropod/dockercli/internal/format"
)

// getRaw is an object's engine JSON by name, and its kind ("container",
// "image", "network", "volume", "plugin").
type getRaw func(ref string) (kind string, raw []byte, err error)

// inspectRefs is docker's inspect: every object's engine JSON as an
// indented array (compact with --format json), or the template run over
// each; errors joined at the end, exit 1.
func (c *CLI) inspectRefs(refs []string, tmpl string, get getRaw) error {
	var tpl bool
	if tmpl != "" && tmpl != "json" {
		if _, err := format.Parse("", tmpl); err != nil {
			var pe *format.ParseError
			if errors.As(err, &pe) {
				return &StatusError{Status: "template parsing error: " + pe.Err.Error(), Code: exitTemplate}
			}
			return err
		}
		tpl = true
	}
	var errs []error
	var raws [][]byte
	var out bytes.Buffer
	for _, ref := range refs {
		kind, raw, err := get(ref)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !tpl {
			raws = append(raws, raw)
			continue
		}
		typed, err := apitypes.Decode(kind, raw)
		if err != nil {
			// docker's client fails to read such an answer.
			errs = append(errs, err)
			continue
		}
		if err := format.ExecuteInspect(&out, tmpl, typed, raw); err != nil {
			errs = append(errs, err)
		}
	}
	switch {
	case tpl:
		if out.Len() == 0 {
			out.WriteString("\n")
		}
	case len(raws) == 0:
		out.WriteString("[]\n")
	default:
		joined := append([]byte("["), bytes.Join(raws, []byte(","))...)
		joined = append(joined, ']')
		if tmpl == "json" {
			if err := json.Compact(&out, joined); err != nil {
				return err
			}
		} else if err := json.Indent(&out, joined, "", "    "); err != nil {
			return err
		}
		out.WriteString("\n")
	}
	_, _ = c.streams.Out.Write(out.Bytes())
	if err := joinErrors(errs); err != nil {
		return &StatusError{Status: err.Error(), Code: exitFailure}
	}
	return nil
}

func rawGetter(c *CLI, cmd *cobra.Command, kind string, path func(ref string) string, query url.Values) (getRaw, error) {
	client, ctx, err := c.api(cmd)
	if err != nil {
		return nil, err
	}
	return func(ref string) (string, []byte, error) {
		if ref = strings.TrimSpace(ref); ref == "" {
			return "", nil, emptyRefError(path(""))
		}
		var raw json.RawMessage
		if err := client.JSON(ctx, "GET", path(ref), query, nil, &raw); err != nil {
			return "", nil, err
		}
		return kind, raw, nil
	}, nil
}

// emptyRefError is the moby client's error for an empty name (an image's
// is a not-found error).
func emptyRefError(path string) error {
	kind := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 2)[0]
	kind = strings.TrimSuffix(kind, "s")
	if kind == "image" {
		return notFoundError("Error: No such image: ")
	}
	return errors.New("invalid " + kind + " name or ID: value is empty")
}

func containerPath(ref string) string { return "/containers/" + ref + "/json" }
func imagePath(ref string) string     { return "/images/" + ref + "/json" }
func networkPath(ref string) string   { return "/networks/" + ref }
func volumePath(ref string) string    { return "/volumes/" + ref }
func pluginPath(ref string) string    { return "/plugins/" + ref + "/json" }

const inspectFormatHelp = "Format output using a custom template:\n'json':             Print in JSON format\n'TEMPLATE':         Print output using the given Go template.\nRefer to https://docs.docker.com/go/formatting/ for more information about formatting output with templates"

var inspectTypes = []string{"config", "container", "image", "network", "node", "plugin", "secret", "service", "task", "volume"}

func (c *CLI) inspectCommand() *cobra.Command {
	var f, typ string
	var size bool
	cmd := &cobra.Command{
		Use:   "inspect [OPTIONS] NAME|ID [NAME|ID...]",
		Short: "Return low-level information on Docker objects",
		Args:  requireArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			known := false
			for _, t := range inspectTypes {
				known = known || t == typ
			}
			if typ != "" && !known {
				return fmt.Errorf(`unknown type: %q: must be one of "%s"`, typ, strings.Join(inspectTypes, `", "`))
			}
			switch typ {
			case "config", "node", "secret", "service", "task":
				return &StatusError{Status: fmt.Sprintf("micropod docker: `docker inspect --type %s` is not available: %s",
					typ, noSwarm), Code: exitFailure}
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			kinds := []struct {
				kind string
				path func(string) string
				size bool
			}{
				{"container", containerPath, true}, {"image", imagePath, false}, {"network", networkPath, false},
				{"volume", volumePath, false}, {"plugin", pluginPath, false},
			}
			get := func(ref string) (string, []byte, error) {
				for _, k := range kinds {
					if typ != "" && k.kind != typ {
						continue
					}
					if strings.TrimSpace(ref) == "" {
						err := emptyRefError(k.path(""))
						if typ == "" && skippable(err) {
							continue
						}
						return "", nil, err
					}
					var q url.Values
					if size && k.size {
						q = url.Values{"size": {"1"}}
					}
					var raw json.RawMessage
					err := client.JSON(ctx, "GET", k.path(ref), q, nil, &raw)
					if err != nil {
						if typ == "" && skippable(err) {
							continue
						}
						return "", nil, err
					}
					if size && !k.size {
						fmt.Fprintln(c.streams.Err, "WARNING: --size ignored for", k.kind)
					}
					return k.kind, raw, nil
				}
				return "", nil, fmt.Errorf("error: no such object: %s", ref)
			}
			return c.inspectRefs(args, f, get)
		},
	}
	cmd.Flags().StringVarP(&f, "format", "f", "", inspectFormatHelp)
	cmd.Flags().StringVar(&typ, "type", "", "Only inspect objects of the given type")
	cmd.Flags().BoolVarP(&size, "size", "s", false, "Display total file sizes if the type is container")
	return cmd
}

// skippable is docker's isErrSkippable: not found, not supported, or not
// a reference.
func skippable(err error) bool {
	return isNotFound(err) || strings.Contains(err.Error(), "not supported") ||
		strings.Contains(err.Error(), "invalid reference format")
}

// objectInspect is `docker <object> inspect`.
func (c *CLI) objectInspect(use, short, kind string, path func(string) string, extra func(*cobra.Command) url.Values) *cobra.Command {
	var f string
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  requireArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var q url.Values
			if extra != nil {
				q = extra(cmd)
			}
			if cmd.Flags().Changed("platform") {
				return &engine.UnsupportedError{What: "`docker image inspect --platform`"}
			}
			get, err := rawGetter(c, cmd, kind, path, q)
			if err != nil {
				return err
			}
			return c.inspectRefs(args, f, get)
		},
	}
	cmd.Flags().StringVarP(&f, "format", "f", "", inspectFormatHelp)
	return cmd
}

func (c *CLI) containerInspectCommand() *cobra.Command {
	var size bool
	cmd := c.objectInspect("inspect [OPTIONS] CONTAINER [CONTAINER...]", "Display detailed information on one or more containers",
		"container", containerPath, func(*cobra.Command) url.Values {
			if size {
				return url.Values{"size": {"1"}}
			}
			return nil
		})
	cmd.Flags().BoolVarP(&size, "size", "s", false, "Display total file sizes")
	return cmd
}

func (c *CLI) imageInspectCommand() *cobra.Command {
	cmd := c.objectInspect("inspect [OPTIONS] IMAGE [IMAGE...]", "Display detailed information on one or more images",
		"image", imagePath, nil)
	cmd.Flags().String("platform", "", "Inspect a specific platform of the multi-platform image.\nIf the image or the server is not multi-platform capable, the command will error out if the platform does not match.\n'os[/arch[/variant]]': Explicit platform (eg. linux/amd64)")
	_ = cmd.Flags().SetAnnotation("platform", "version", []string{"1.49"})
	return cmd
}

func (c *CLI) networkInspectCommand() *cobra.Command {
	var verbose bool
	cmd := c.objectInspect("inspect [OPTIONS] NETWORK [NETWORK...]", "Display detailed information on one or more networks",
		"network", networkPath, func(*cobra.Command) url.Values {
			if verbose {
				return url.Values{"verbose": {"true"}}
			}
			return nil
		})
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Verbose output for diagnostics")
	return cmd
}

func (c *CLI) volumeInspectCommand() *cobra.Command {
	return c.objectInspect("inspect [OPTIONS] VOLUME [VOLUME...]", "Display detailed information on one or more volumes",
		"volume", volumePath, nil)
}
