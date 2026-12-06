package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/distribution/reference"
	"github.com/docker/go-units"
	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/engine"
	"github.com/castlemilk/micropod/dockercli/internal/format"
	"github.com/castlemilk/micropod/dockercli/internal/opts"
	"github.com/castlemilk/micropod/dockercli/internal/stream"
)

type imageSummary struct {
	ID          string `json:"Id"`
	RepoTags    []string
	RepoDigests []string
	Created     int64
	Size        int64
	SharedSize  int64
	Containers  int64
	Manifests   []struct {
		ID        string
		Kind      string
		Available bool
		Size      struct{ Total, Content int64 }
		ImageData *struct {
			Containers []string
			Platform   struct {
				Architecture string `json:"architecture"`
				OS           string `json:"os"`
				Variant      string `json:"variant"`
			}
		}
	}
}

// pullImage pulls an image with docker's display of the progress messages
// on out (a terminal gets progress bars).
func (c *CLI) pullImage(ctx context.Context, client *engine.Client, image, platform string, out io.Writer) error {
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("fromImage", named.Name())
	q.Set("tag", apiTag(named))
	if platform != "" {
		q.Set("platform", platform)
	}
	resp, err := client.Request(ctx, "POST", "/images/create", q, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return stream.DisplayMessages(resp.Body, out, stream.IsTerminal(out), stream.Width(out), nil)
}

// apiTag is the tag (or digest) query value of a reference, "latest" for
// a bare name.
func apiTag(ref reference.Named) string {
	if d, ok := ref.(reference.Digested); ok {
		return d.Digest().String()
	}
	if t, ok := ref.(reference.Tagged); ok {
		return t.Tag()
	}
	return "latest"
}

func (c *CLI) pullCommand(name string) *cobra.Command {
	var all, quiet bool
	var platform string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] NAME[:TAG|@DIGEST]",
		Short: "Download an image from a registry",
		Args:  exactly(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			ref, err := reference.ParseNormalizedNamed(args[0])
			switch {
			case err != nil:
				return err
			case all && !reference.IsNameOnly(ref):
				return errors.New("tag can't be used with --all-tags/-a")
			case !all && reference.IsNameOnly(ref):
				ref = reference.TagNameOnly(ref)
				if t, ok := ref.(reference.Tagged); ok && !quiet {
					fmt.Fprintln(c.streams.Out, "Using default tag:", t.Tag())
				}
			}
			q := url.Values{}
			q.Set("fromImage", ref.Name())
			if !all {
				q.Set("tag", apiTag(ref))
			}
			if platform != "" {
				q.Set("platform", platform)
			}
			resp, err := client.Request(ctx, "POST", "/images/create", q, nil, nil)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			var out io.Writer = c.streams.Out
			if quiet {
				out = io.Discard
			}
			if err := stream.DisplayMessages(resp.Body, out, stream.IsTerminal(out), stream.Width(out), nil); err != nil {
				return err
			}
			fmt.Fprintln(c.streams.Out, ref.String())
			return nil
		},
	}
	cmd.Flags().BoolVarP(&all, "all-tags", "a", false, "Download all tagged images in the repository")
	cmd.Flags().StringVar(&platform, "platform", "", "Set platform if server is multi-platform capable")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "Suppress verbose output")
	cmd.Flags().Bool("disable-content-trust", true, "Skip image verification")
	_ = cmd.Flags().MarkHidden("disable-content-trust")
	return cmd
}

const (
	defaultImageTable       = "table {{.Repository}}\t{{.Tag}}\t{{.ID}}\t{{if .CreatedSince }}{{.CreatedSince}}{{else}}N/A{{end}}\t{{.Size}}"
	defaultImageTableDigest = "table {{.Repository}}\t{{.Tag}}\t{{.Digest}}\t{{.ID}}\t{{if .CreatedSince }}{{.CreatedSince}}{{else}}N/A{{end}}\t{{.Size}}"
)

var imageHeader = map[string]string{
	"ID": "IMAGE ID", "Repository": "REPOSITORY", "Tag": "TAG", "Digest": "DIGEST", "CreatedSince": "CREATED",
	"CreatedAt": "CREATED AT", "Size": "SIZE", "Containers": "CONTAINERS", "SharedSize": "SHARED SIZE",
	"UniqueSize": "UNIQUE SIZE",
}

type imageRow struct {
	trunc                bool
	i                    imageSummary
	repo, tag, digestVal string
}

func (r *imageRow) MarshalJSON() ([]byte, error) { return format.MethodsJSON(r) }
func (r *imageRow) ID() string {
	if r.trunc {
		return truncateID(r.i.ID)
	}
	return r.i.ID
}
func (r *imageRow) Repository() string { return r.repo }
func (r *imageRow) Tag() string        { return r.tag }
func (r *imageRow) Digest() string     { return r.digestVal }
func (r *imageRow) CreatedSince() string {
	t := time.Unix(r.i.Created, 0)
	if t.IsZero() {
		return ""
	}
	return since(t)
}
func (r *imageRow) CreatedAt() string { return time.Unix(r.i.Created, 0).String() }
func (r *imageRow) Size() string      { return humanSize(r.i.Size) }
func (r *imageRow) Containers() string {
	if r.i.Containers == -1 {
		return "N/A"
	}
	return strconv.FormatInt(r.i.Containers, 10)
}
func (r *imageRow) SharedSize() string {
	if r.i.SharedSize == -1 {
		return "N/A"
	}
	return units.HumanSize(float64(r.i.SharedSize))
}
func (r *imageRow) UniqueSize() string {
	if r.i.Size == -1 || r.i.SharedSize == -1 {
		return "N/A"
	}
	return units.HumanSize(float64(r.i.Size - r.i.SharedSize))
}

func isDangling(i imageSummary) bool {
	if len(i.RepoTags) == 0 {
		return true
	}
	return len(i.RepoTags) == 1 && i.RepoTags[0] == "<none>:<none>" && len(i.RepoDigests) == 1 &&
		i.RepoDigests[0] == "<none>@<none>"
}

// imageRows are docker's rows for an image: one per repository and tag
// (and digest when digests are shown).
func imageRows(i imageSummary, trunc, showDigest, needDigest bool) []*imageRow {
	if isDangling(i) {
		return []*imageRow{{trunc: trunc, i: i, repo: "<none>", tag: "<none>", digestVal: "<none>"}}
	}
	tags := map[string][]string{}
	digests := map[string][]string{}
	for _, s := range i.RepoTags {
		ref, err := reference.ParseNormalizedNamed(s)
		if err != nil {
			continue
		}
		if nt, ok := ref.(reference.NamedTagged); ok {
			name := reference.FamiliarName(ref)
			tags[name] = append(tags[name], nt.Tag())
		}
	}
	for _, s := range i.RepoDigests {
		ref, err := reference.ParseNormalizedNamed(s)
		if err != nil {
			continue
		}
		if cn, ok := ref.(reference.Canonical); ok {
			name := reference.FamiliarName(ref)
			digests[name] = append(digests[name], cn.Digest().String())
		}
	}
	var rows []*imageRow
	for _, repo := range sortedKeys(tags) {
		ds := digests[repo]
		delete(digests, repo)
		if !needDigest {
			ds = nil
		}
		for _, tag := range tags[repo] {
			if len(ds) == 0 {
				rows = append(rows, &imageRow{trunc: trunc, i: i, repo: repo, tag: tag, digestVal: "<none>"})
				continue
			}
			for _, d := range ds {
				rows = append(rows, &imageRow{trunc: trunc, i: i, repo: repo, tag: tag, digestVal: d})
			}
		}
	}
	for _, repo := range sortedKeys(digests) {
		if showDigest {
			for _, d := range digests[repo] {
				rows = append(rows, &imageRow{trunc: trunc, i: i, repo: repo, tag: "<none>", digestVal: d})
			}
		} else {
			rows = append(rows, &imageRow{trunc: trunc, i: i, repo: repo, tag: "<none>"})
		}
	}
	return rows
}

func sortedKeys(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (c *CLI) imagesCommand(name string) *cobra.Command {
	var all, quiet, noTrunc, digests, tree bool
	filters := opts.NewFilterValue()
	var f string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] [REPOSITORY[:TAG]]",
		Short: "List images",
		Args:  maxArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if tree {
				switch {
				case quiet:
					return errors.New("--quiet is not yet supported with --tree")
				case noTrunc:
					return errors.New("--no-trunc is not yet supported with --tree")
				case digests:
					return errors.New("--show-digest is not yet supported with --tree")
				case f != "":
					return errors.New("--format is not yet supported with --tree")
				}
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			flt, err := filters.Parsed()
			if err != nil {
				return err
			}
			if len(args) == 1 {
				flt.Add("reference", args[0])
			}
			useTree := !quiet && !noTrunc && !digests && f == ""
			if f == "" && !quiet {
				if f = c.configFormat("", "imagesFormat", false); f != "" {
					useTree = false
				}
			}
			q := url.Values{}
			if all {
				q.Set("all", "1")
			}
			filterQuery(q, flt.Encode())
			if useTree {
				q.Set("manifests", "1")
			}
			var list []imageSummary
			if err := client.GetJSON(ctx, "/images/json", q, &list); err != nil {
				return err
			}
			if !all {
				if dangling, ok := flt["dangling"]; !ok || dangling["false"] {
					kept := list[:0]
					for _, i := range list {
						if !isDangling(i) {
							kept = append(kept, i)
						}
					}
					list = kept
				}
			}
			if useTree {
				n := c.printImageTree(list, tree)
				if n == 0 && len(args) == 1 && cmd.CalledAs() == "images" {
					imagesHint(c, args[0])
				}
				return nil
			}
			var tmpl string
			switch {
			case (f == "" || f == format.TableKey) && quiet:
				tmpl = "{{.ID}}"
			case f == "" || f == format.TableKey:
				tmpl = defaultImageTable
				if digests {
					tmpl = defaultImageTableDigest
				}
			default:
				tmpl = f
				if format.IsTable(f) && digests && !strings.Contains(f, "{{.Digest}}") {
					tmpl += `\t{{.Digest}}`
				}
			}
			need := digests || strings.Contains(tmpl, "{{.Digest}}")
			var rows []any
			for _, i := range list {
				for _, r := range imageRows(i, !noTrunc, digests, need) {
					rows = append(rows, r)
				}
			}
			if err := format.Write(c.streams.Out, "", tmpl, imageHeader, rows); err != nil {
				return err
			}
			if len(list) == 0 && len(args) == 1 && cmd.CalledAs() == "images" {
				imagesHint(c, args[0])
			}
			return nil
		},
	}
	fl := cmd.Flags()
	fl.BoolVarP(&all, "all", "a", false, "Show all images (default hides intermediate and dangling images)")
	fl.BoolVar(&digests, "digests", false, "Show digests")
	fl.VarP(filters, "filter", "f", "Filter output based on conditions provided")
	fl.StringVar(&f, "format", "", "Format output using a custom template")
	fl.BoolVar(&noTrunc, "no-trunc", false, "Don't truncate output")
	fl.BoolVarP(&quiet, "quiet", "q", false, "Only show image IDs")
	fl.BoolVar(&tree, "tree", false, "List multi-platform images as a tree (EXPERIMENTAL)")
	return cmd
}

// imagesHint is docker's note for `docker images ls` and the like.
func imagesHint(c *CLI, match string) {
	switch match {
	case "build", "history", "import", "inspect", "list", "load", "ls", "prune", "pull", "push", "rm", "save", "tag":
		fmt.Fprintf(c.streams.Err, "No images found matching %q: did you mean \"docker image %s\"?\n", match, match)
	}
}

// treeDetails are one tree row's columns.
type treeDetails struct {
	id, disk, content string
	inUse             bool
}

type treeImage struct {
	names    []string
	details  treeDetails
	children []treeChild
}

type treeChild struct {
	platform string
	details  treeDetails
}

// printImageTree is docker 29's `docker images` tree, as it prints it to a
// pipe: one row per tag (every tag on one image with --tree, its
// platforms under it), the disk usage and content size, and an in-use
// mark. A terminal gets the same text without docker's colours and
// legend.
func (c *CLI) printImageTree(list []imageSummary, expanded bool) int {
	var view []treeImage
	spacing := false
	for _, i := range list {
		top := treeDetails{id: i.ID, disk: units.HumanSizeWithPrecision(float64(i.Size), 3), inUse: i.Containers > 0}
		var content int64
		var children []treeChild
		for _, m := range i.Manifests {
			content += m.Size.Content
			if m.Kind != "image" || m.ImageData == nil {
				continue
			}
			inUse := len(m.ImageData.Containers) > 0
			top.inUse = top.inUse || inUse
			if !expanded {
				continue
			}
			p := m.ImageData.Platform
			platform := "unknown"
			if p.OS != "" {
				platform = path.Join(p.OS, p.Architecture, p.Variant)
			}
			children = append(children, treeChild{platform: platform, details: treeDetails{id: m.ID,
				disk: units.HumanSizeWithPrecision(float64(m.Size.Total), 3), inUse: inUse,
				content: units.HumanSizeWithPrecision(float64(m.Size.Content), 3)}})
			spacing = true
		}
		top.content = units.HumanSizeWithPrecision(float64(content), 3)
		tags := append([]string(nil), i.RepoTags...)
		sort.Strings(tags)
		if expanded {
			view = append(view, treeImage{names: tags, details: top, children: children})
			continue
		}
		if len(tags) == 0 {
			view = append(view, treeImage{details: top})
		}
		for _, t := range tags {
			view = append(view, treeImage{names: []string{t}, details: top})
		}
	}
	first := func(t treeImage) string {
		if len(t.names) > 0 {
			return t.names[0]
		}
		return ""
	}
	sort.SliceStable(view, func(a, b int) bool {
		na, nb := first(view[a]), first(view[b])
		if (na == "") != (nb == "") {
			return nb == ""
		}
		return na < nb
	})
	anyInUse := false
	nameWidth := len("Image")
	for _, t := range view {
		anyInUse = anyInUse || t.details.inUse
		names := t.names
		if len(names) == 0 {
			names = []string{"<untagged>"}
		}
		for _, n := range names {
			nameWidth = max(nameWidth, len(n))
		}
		for _, ch := range t.children {
			anyInUse = anyInUse || ch.details.inUse
			nameWidth = max(nameWidth, len(ch.platform)+len("└─ "))
		}
	}
	width := func(s string) int { return utf8.RuneCountInString(s) }
	pad := func(s string, w int, right bool) string {
		if width(s) >= w {
			return s
		}
		if right {
			return strings.Repeat(" ", w-width(s)) + s
		}
		return s + strings.Repeat(" ", w-width(s))
	}
	extraWidth := len("Extra")
	details := func(d treeDetails) string {
		extra := ""
		if anyInUse {
			extra = " "
			if d.inUse {
				extra = "U"
			}
		}
		return "   " + pad(truncateID(d.id), 12, false) + "   " + pad(d.disk, 10, true) + "   " + pad(d.content, 12, true) +
			"   " + pad(extra, extraWidth, false)
	}
	var b strings.Builder
	b.WriteString(pad("IMAGE", nameWidth, false) + "   " + pad("ID", 12, false) + "   " + pad("DISK USAGE", 10, true) +
		"   " + pad("CONTENT SIZE", 12, true) + "   " + pad("EXTRA", extraWidth, false) + "\n")
	for _, t := range view {
		if len(t.names) == 0 {
			b.WriteString(pad("<untagged>", nameWidth, false))
		}
		for i, n := range t.names {
			b.WriteString(pad(n, nameWidth, false))
			if i < len(t.names)-1 {
				b.WriteString("\n")
			}
		}
		b.WriteString(details(t.details))
		if len(t.children) > 0 || spacing {
			b.WriteString("\n")
		}
		for i, ch := range t.children {
			branch := "├─ "
			if i == len(t.children)-1 {
				branch = "└─ "
			}
			b.WriteString(pad(branch+ch.platform, nameWidth, false) + details(ch.details) + "\n")
		}
		b.WriteString("\n")
	}
	_, _ = io.WriteString(c.streams.Out, b.String())
	return len(view)
}

func (c *CLI) rmiCommand(name string) *cobra.Command {
	var force, noPrune bool
	var platforms []string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] IMAGE [IMAGE...]",
		Short: "Remove one or more images",
		Args:  requireArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			if len(platforms) > 0 {
				return &engine.UnsupportedError{What: "`docker rmi --platform`"}
			}
			fatal := false
			var errs []error
			for _, img := range args {
				q := url.Values{}
				if force {
					q.Set("force", "1")
				}
				if noPrune {
					q.Set("noprune", "1")
				}
				var items []struct{ Untagged, Deleted string }
				if err := client.JSON(ctx, "DELETE", "/images/"+img, q, nil, &items); err != nil {
					if !isNotFound(err) {
						fatal = true
					}
					errs = append(errs, err)
					continue
				}
				for _, it := range items {
					if it.Deleted != "" {
						fmt.Fprintln(c.streams.Out, "Deleted:", it.Deleted)
					} else {
						fmt.Fprintln(c.streams.Out, "Untagged:", it.Untagged)
					}
				}
			}
			if err := joinErrors(errs); err != nil {
				if !force || fatal {
					return err
				}
				fmt.Fprintln(c.streams.Err, err)
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Force removal of the image")
	cmd.Flags().BoolVar(&noPrune, "no-prune", false, "Do not delete untagged parents")
	cmd.Flags().StringArrayVar(&platforms, "platform", nil, "Remove only the given platform variant")
	return cmd
}

func (c *CLI) tagCommand(name string) *cobra.Command {
	return &cobra.Command{
		Use:   name + " SOURCE_IMAGE[:TAG] TARGET_IMAGE[:TAG]",
		Short: "Create a tag TARGET_IMAGE that refers to SOURCE_IMAGE",
		Args:  exactly(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			if _, err := reference.ParseAnyReference(args[0]); err != nil {
				return fmt.Errorf("error parsing reference: %q is not a valid repository/tag: %w", args[0], err)
			}
			ref, err := reference.ParseNormalizedNamed(args[1])
			if err != nil {
				return fmt.Errorf("error parsing reference: %q is not a valid repository/tag: %w", args[1], err)
			}
			if _, ok := ref.(reference.Digested); ok {
				return errors.New("refusing to create a tag with a digest reference")
			}
			ref = reference.TagNameOnly(ref)
			q := url.Values{}
			q.Set("repo", ref.Name())
			if t, ok := ref.(reference.Tagged); ok {
				q.Set("tag", t.Tag())
			}
			return client.JSON(ctx, "POST", "/images/"+args[0]+"/tag", q, nil, nil)
		},
	}
}

func (c *CLI) imagePruneCommand() *cobra.Command {
	var all, force bool
	filters := opts.NewFilterValue()
	cmd := &cobra.Command{
		Use:   "prune [OPTIONS]",
		Short: "Remove unused images",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			flt, err := c.pruneFilters(filters)
			if err != nil {
				return err
			}
			warning := "WARNING! This will remove all dangling images.\nAre you sure you want to continue?"
			if all {
				warning = "WARNING! This will remove all images without at least one container associated to them.\nAre you sure you want to continue?"
			}
			if !force && !c.confirm(warning) {
				return cancelled()
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			reclaimed, out, err := c.pruneImages(ctx, client, flt, all)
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
	cmd.Flags().BoolVarP(&all, "all", "a", false, "Remove all unused images, not just dangling ones")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Do not prompt for confirmation")
	cmd.Flags().Var(filters, "filter", "Provide filter values (e.g. \"until=<timestamp>\")")
	return cmd
}
