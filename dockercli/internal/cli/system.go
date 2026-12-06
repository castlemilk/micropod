package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/docker/go-units"
	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/engine"
	"github.com/castlemilk/micropod/dockercli/internal/format"
	"github.com/castlemilk/micropod/dockercli/internal/opts"
)

// Prunes, as docker's pruners run them: the output docker prints for
// each, and the space reclaimed.

func (c *CLI) pruneContainers(ctx context.Context, client *engine.Client, flt opts.Filters) (uint64, string, error) {
	var rep pruneReport
	if err := client.JSON(ctx, "POST", "/containers/prune", filterValues(flt), nil, &rep); err != nil {
		return 0, "", err
	}
	if len(rep.ContainersDeleted) == 0 {
		return 0, "", nil
	}
	return rep.SpaceReclaimed, "Deleted Containers:\n" + strings.Join(rep.ContainersDeleted, "\n") + "\n", nil
}

func (c *CLI) pruneNetworks(ctx context.Context, client *engine.Client, flt opts.Filters) (string, error) {
	var rep pruneReport
	if err := client.JSON(ctx, "POST", "/networks/prune", filterValues(flt), nil, &rep); err != nil {
		return "", err
	}
	if len(rep.NetworksDeleted) == 0 {
		return "", nil
	}
	return "Deleted Networks:\n" + strings.Join(rep.NetworksDeleted, "\n") + "\n", nil
}

func (c *CLI) pruneVolumes(ctx context.Context, client *engine.Client, flt opts.Filters) (uint64, string, error) {
	var rep pruneReport
	if err := client.JSON(ctx, "POST", "/volumes/prune", filterValues(flt), nil, &rep); err != nil {
		return 0, "", err
	}
	if len(rep.VolumesDeleted) == 0 {
		return 0, "", nil
	}
	return rep.SpaceReclaimed, "Deleted Volumes:\n" + strings.Join(rep.VolumesDeleted, "\n") + "\n", nil
}

func (c *CLI) pruneImages(ctx context.Context, client *engine.Client, flt opts.Filters, all bool) (uint64, string, error) {
	flt = flt.Clone()
	flt.Add("dangling", strconv.FormatBool(!all))
	var rep pruneReport
	if err := client.JSON(ctx, "POST", "/images/prune", filterValues(flt), nil, &rep); err != nil {
		return 0, "", err
	}
	var b strings.Builder
	if len(rep.ImagesDeleted) > 0 {
		b.WriteString("Deleted Images:\n")
		for _, it := range rep.ImagesDeleted {
			if it.Untagged != "" {
				b.WriteString("untagged: " + it.Untagged + "\n")
			} else {
				b.WriteString("deleted: " + it.Deleted + "\n")
			}
		}
	}
	return rep.SpaceReclaimed, b.String(), nil
}

func (c *CLI) pruneBuildCache(ctx context.Context, client *engine.Client, flt opts.Filters, all bool) (uint64, string, error) {
	q := url.Values{}
	if all {
		q.Set("all", "1")
	}
	filterQuery(q, flt.Encode())
	var rep struct {
		CachesDeleted  []string
		SpaceReclaimed uint64
	}
	if err := client.JSON(ctx, "POST", "/build/prune", q, nil, &rep); err != nil {
		return 0, "", err
	}
	if len(rep.CachesDeleted) == 0 {
		return rep.SpaceReclaimed, "", nil
	}
	return rep.SpaceReclaimed, "Deleted build cache objects:\n" + strings.Join(rep.CachesDeleted, "\n") + "\n", nil
}

func filterValues(flt opts.Filters) url.Values {
	q := url.Values{}
	filterQuery(q, flt.Encode())
	return q
}

const systemPruneConfirmation = `WARNING! This will remove:
{{- range $_, $warning := .warnings }}
  - {{ $warning }}
{{- end }}
{{if .filters}}
  Items to be pruned will be filtered with:
{{- range $_, $filters := .filters }}
  - {{ $filters }}
{{- end }}
{{end}}
Are you sure you want to continue?`

func (c *CLI) systemPruneCommand() *cobra.Command {
	var force, all, volumes bool
	filters := opts.NewFilterValue()
	cmd := &cobra.Command{
		Use:   "prune [OPTIONS]",
		Short: "Remove unused data",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			flt, err := c.pruneFilters(filters)
			if err != nil {
				return err
			}
			if _, ok := flt["until"]; ok && volumes {
				return errors.New(`ERROR: The "until" filter is not supported with "--volumes"`)
			}
			warnings := []string{"all stopped containers", "all networks not used by at least one container"}
			if volumes {
				warnings = append(warnings, "all anonymous volumes not used by at least one container")
			}
			if all {
				warnings = append(warnings, "all images without at least one container associated to them", "all build cache")
			} else {
				warnings = append(warnings, "all dangling images", "unused build cache")
			}
			var shown []string
			for _, name := range []string{"label", "label!", "until"} {
				for v := range flt[name] {
					shown = append(shown, name+"="+v)
				}
			}
			sort.Slice(shown, func(a, b int) bool { return naturalCompare(shown[a], shown[b]) < 0 })
			var msg bytes.Buffer
			t := template.Must(template.New("confirmation message").Parse(systemPruneConfirmation))
			_ = t.Execute(&msg, map[string][]string{"warnings": warnings, "filters": shown})
			if !force {
				ok, err := c.confirmOn(cmd, msg.String())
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
			var total uint64
			show := func(out string) {
				if out != "" {
					fmt.Fprintln(c.streams.Out, out)
				}
			}
			n, out, err := c.pruneContainers(ctx, client, flt)
			if err != nil {
				return err
			}
			total += n
			show(out)
			out, err = c.pruneNetworks(ctx, client, flt)
			if err != nil {
				return err
			}
			show(out)
			if volumes {
				if n, out, err = c.pruneVolumes(ctx, client, flt); err != nil {
					return err
				}
				total += n
				show(out)
			}
			if n, out, err = c.pruneImages(ctx, client, flt, all); err != nil {
				return err
			}
			total += n
			show(out)
			if n, out, err = c.pruneBuildCache(ctx, client, flt, all); err != nil && !isNotImplemented(err) {
				return err
			}
			total += n
			show(out)
			fmt.Fprintln(c.streams.Out, "Total reclaimed space:", units.HumanSize(float64(total)))
			return nil
		},
	}
	fl := cmd.Flags()
	fl.BoolVarP(&all, "all", "a", false, "Remove all unused images not just dangling ones")
	fl.BoolVarP(&force, "force", "f", false, "Do not prompt for confirmation")
	fl.BoolVar(&volumes, "volumes", false, "Prune anonymous volumes")
	fl.Var(filters, "filter", "Provide filter values (e.g. \"label=<key>=<value>\")")
	return cmd
}

// isNotImplemented is an engine 501.
func isNotImplemented(err error) bool {
	var api *engine.APIError
	return errors.As(err, &api) && api.Status == 501
}

// Disk usage.

type diskUsage struct {
	LayersSize int64
	Images     []imageSummary
	Containers []containerSummary
	Volumes    []volumeSummary
	BuildCache []buildCacheRecord
}

type buildCacheRecord struct {
	ID string
	// Parents is never read: docker 29's type spells its JSON key
	// " Parents" (with a space), so docker shows no parent; so does this.
	Parents     []string `json:" Parents,omitempty"`
	Type        string
	Description string
	InUse       bool
	Shared      bool
	Size        int64
	CreatedAt   time.Time
	LastUsedAt  *time.Time
	UsageCount  int
}

// buildCacheRow is a build cache record as docker prints one.
type buildCacheRow struct {
	trunc bool
	v     buildCacheRecord
}

func (r *buildCacheRow) MarshalJSON() ([]byte, error) { return format.MethodsJSON(r) }
func (r *buildCacheRow) ID() string {
	id := r.v.ID
	if r.trunc {
		id = truncateID(id)
	}
	if r.v.InUse {
		return id + "*"
	}
	return id
}
func (r *buildCacheRow) Parent() string {
	p := strings.Join(r.v.Parents, ", ")
	if r.trunc {
		return truncateID(p)
	}
	return p
}
func (r *buildCacheRow) CacheType() string   { return r.v.Type }
func (r *buildCacheRow) Description() string { return r.v.Description }
func (r *buildCacheRow) Size() string        { return humanSize(r.v.Size) }
func (r *buildCacheRow) CreatedAt() string   { return r.v.CreatedAt.String() }
func (r *buildCacheRow) CreatedSince() string {
	return units.HumanDuration(Now().UTC().Sub(r.v.CreatedAt)) + " ago"
}
func (r *buildCacheRow) LastUsedAt() string {
	if r.v.LastUsedAt == nil {
		return ""
	}
	return r.v.LastUsedAt.String()
}
func (r *buildCacheRow) LastUsedSince() string {
	if r.v.LastUsedAt == nil {
		return ""
	}
	return units.HumanDuration(Now().UTC().Sub(*r.v.LastUsedAt)) + " ago"
}
func (r *buildCacheRow) UsageCount() string { return strconv.Itoa(r.v.UsageCount) }
func (r *buildCacheRow) InUse() string      { return strconv.FormatBool(r.v.InUse) }
func (r *buildCacheRow) Shared() string     { return strconv.FormatBool(r.v.Shared) }

var buildCacheHeader = map[string]string{
	"ID": "CACHE ID", "Parent": "PARENT", "CacheType": "CACHE TYPE", "Size": "SIZE", "CreatedSince": "CREATED",
	"LastUsedSince": "LAST USED", "UsageCount": "USAGE", "InUse": "IN USE", "Shared": "SHARED", "Description": "DESCRIPTION",
}

// dfVerbose is what `system df -v --format` templates see.
type dfVerbose struct {
	Images     []*imageRow
	Containers []*containerRow
	Volumes    []*volumeRow
	BuildCache []*buildCacheRow
}

// writeDfVerbose is docker's verbose disk usage: four tables, or a
// template over all four lists.
func (c *CLI) writeDfVerbose(du diskUsage, f string) error {
	trunc := f == "" || format.IsTable(f)
	v := dfVerbose{}
	for _, i := range du.Images {
		repo, tag := "<none>", "<none>"
		if len(i.RepoTags) > 0 && !isDangling(i) {
			if rows := imageRows(imageSummary{RepoTags: i.RepoTags[:1]}, false, false, false); len(rows) > 0 {
				repo, tag = rows[0].repo, rows[0].tag
			}
		}
		v.Images = append(v.Images, &imageRow{trunc: trunc, i: i, repo: repo, tag: tag})
	}
	for _, ct := range du.Containers {
		ct.SizeRootFs = 0
		v.Containers = append(v.Containers, &containerRow{trunc: trunc, c: ct})
	}
	for _, vol := range du.Volumes {
		v.Volumes = append(v.Volumes, &volumeRow{v: vol})
	}
	cache := append([]buildCacheRecord(nil), du.BuildCache...)
	sort.SliceStable(cache, func(a, b int) bool {
		x, y := cache[a], cache[b]
		switch {
		case x.LastUsedAt == nil && y.LastUsedAt == nil:
			return x.ID < y.ID
		case x.LastUsedAt == nil:
			return true
		case y.LastUsedAt == nil:
			return false
		case !x.LastUsedAt.Equal(*y.LastUsedAt):
			return x.LastUsedAt.Before(*y.LastUsedAt)
		}
		return x.ID < y.ID
	})
	var total int64
	for _, b := range cache {
		v.BuildCache = append(v.BuildCache, &buildCacheRow{trunc: trunc, v: b})
	}
	for _, b := range du.BuildCache {
		if !b.Shared {
			total += b.Size
		}
	}
	if f != "" && f != format.TableKey {
		return format.ExecuteList(c.streams.Out, f, v)
	}
	out := c.streams.Out
	section := func(title, table string, header map[string]string, rows []any) error {
		fmt.Fprint(out, title)
		return format.Write(out, "", table, header, rows)
	}
	var images, containers, volumes, caches []any
	for _, r := range v.Images {
		images = append(images, r)
	}
	for _, r := range v.Containers {
		containers = append(containers, r)
	}
	for _, r := range v.Volumes {
		volumes = append(volumes, r)
	}
	for _, r := range v.BuildCache {
		caches = append(caches, r)
	}
	if err := section("Images space usage:\n\n",
		"table {{.Repository}}\t{{.Tag}}\t{{.ID}}\t{{.CreatedSince}}\t{{.Size}}\t{{.SharedSize}}\t{{.UniqueSize}}\t{{.Containers}}",
		imageHeader, images); err != nil {
		return err
	}
	if err := section("\nContainers space usage:\n\n",
		"table {{.ID}}\t{{.Image}}\t{{.Command}}\t{{.LocalVolumes}}\t{{.Size}}\t{{.RunningFor}}\t{{.Status}}\t{{.Names}}",
		containerHeader, containers); err != nil {
		return err
	}
	if err := section("\nLocal Volumes space usage:\n\n", "table {{.Name}}\t{{.Links}}\t{{.Size}}", volumeHeader,
		volumes); err != nil {
		return err
	}
	return section(fmt.Sprintf("\nBuild cache usage: %s\n\n", units.HumanSize(float64(total))),
		"table {{.ID}}\t{{.CacheType}}\t{{.Size}}\t{{.CreatedSince}}\t{{.LastUsedSince}}\t{{.UsageCount}}\t{{.Shared}}",
		buildCacheHeader, caches)
}

type dfRow struct {
	typ                              string
	total, active, size, reclaimable int64
}

func (r *dfRow) MarshalJSON() ([]byte, error) { return format.MethodsJSON(r) }
func (r *dfRow) Type() string                 { return r.typ }
func (r *dfRow) TotalCount() string           { return strconv.FormatInt(r.total, 10) }
func (r *dfRow) Active() string               { return strconv.FormatInt(r.active, 10) }
func (r *dfRow) Size() string                 { return units.HumanSize(float64(r.size)) }
func (r *dfRow) Reclaimable() string {
	if r.size > 0 && r.typ != "Build Cache" {
		return fmt.Sprintf("%s (%v%%)", units.HumanSize(float64(r.reclaimable)), (r.reclaimable*100)/r.size)
	}
	return units.HumanSize(float64(r.reclaimable))
}

var dfHeader = map[string]string{"Type": "TYPE", "TotalCount": "TOTAL", "Active": "ACTIVE", "Size": "SIZE",
	"Reclaimable": "RECLAIMABLE"}

// dfRows are the moby client's totals from the API 1.47 answer.
func dfRows(du diskUsage) []any {
	images := &dfRow{typ: "Images", total: int64(len(du.Images)), size: du.LayersSize}
	for _, i := range du.Images {
		switch {
		case i.Containers < 0:
		case i.Containers > 0:
			images.active++
		case i.Size != -1 && i.SharedSize != -1:
			images.reclaimable += i.Size - i.SharedSize
		}
	}
	containers := &dfRow{typ: "Containers", total: int64(len(du.Containers))}
	var used int64
	for _, ct := range du.Containers {
		containers.size += ct.SizeRw
		switch ct.State {
		case "running", "paused", "restarting":
			containers.active++
			used += ct.SizeRw
		}
	}
	containers.reclaimable = containers.size - used
	volumes := &dfRow{typ: "Local Volumes", total: int64(len(du.Volumes))}
	used = 0
	for _, v := range du.Volumes {
		if v.UsageData != nil {
			if v.UsageData.RefCount > 0 {
				volumes.active++
				used += v.UsageData.Size
			}
			if v.UsageData.Size > 0 {
				volumes.size += v.UsageData.Size
			}
		}
	}
	volumes.reclaimable = volumes.size - used
	cache := &dfRow{typ: "Build Cache", total: int64(len(du.BuildCache))}
	used = 0
	for _, b := range du.BuildCache {
		if !b.Shared {
			cache.size += b.Size
		}
		if b.InUse {
			cache.active++
			if !b.Shared {
				used += b.Size
			}
		}
	}
	cache.reclaimable = cache.size - used
	return []any{images, containers, volumes, cache}
}

func (c *CLI) systemDfCommand() *cobra.Command {
	var verbose bool
	var f string
	cmd := &cobra.Command{
		Use:   "df [OPTIONS]",
		Short: "Show docker disk usage",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			var q url.Values
			if verbose {
				q = url.Values{"verbose": {"1"}}
			}
			var du diskUsage
			if err := client.GetJSON(ctx, "/system/df", q, &du); err != nil {
				return err
			}
			if verbose {
				return c.writeDfVerbose(du, f)
			}
			tmpl := f
			if tmpl == "" || tmpl == format.TableKey {
				tmpl = "table {{.Type}}\t{{.TotalCount}}\t{{.Active}}\t{{.Size}}\t{{.Reclaimable}}"
			}
			return format.Write(c.streams.Out, "", tmpl, dfHeader, dfRows(du))
		},
	}
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show detailed information on space usage")
	cmd.Flags().StringVar(&f, "format", "", "Format output using a custom template")
	return cmd
}

// Events.

type eventActor struct {
	ID         string
	Attributes map[string]string
}

// eventMessage is docker 29's events.Message: what a template sees.
type eventMessage struct {
	Type     string
	Action   string
	Actor    eventActor
	Scope    string `json:"scope,omitempty"`
	Time     int64  `json:"time,omitempty"`
	TimeNano int64  `json:"timeNano,omitempty"`
}

const rfc3339NanoFixed = "2006-01-02T15:04:05.000000000Z07:00"

func printEvent(out io.Writer, e eventMessage) {
	if e.TimeNano != 0 {
		fmt.Fprintf(out, "%s ", time.Unix(0, e.TimeNano).Format(rfc3339NanoFixed))
	} else if e.Time != 0 {
		fmt.Fprintf(out, "%s ", time.Unix(e.Time, 0).Format(rfc3339NanoFixed))
	}
	fmt.Fprintf(out, "%s %s %s", e.Type, e.Action, e.Actor.ID)
	if len(e.Actor.Attributes) > 0 {
		keys := make([]string, 0, len(e.Actor.Attributes))
		for k := range e.Actor.Attributes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		attrs := make([]string, 0, len(keys))
		for _, k := range keys {
			attrs = append(attrs, k+"="+e.Actor.Attributes[k])
		}
		fmt.Fprintf(out, " (%s)", strings.Join(attrs, ", "))
	}
	fmt.Fprintln(out)
}

func (c *CLI) eventsCommand(name string) *cobra.Command {
	var since, until, f string
	filters := opts.NewFilterValue()
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS]",
		Short: "Get real time events from the server",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var tmpl *template.Template
			if f != "" {
				text := f
				if text == format.JSONKey {
					text = format.JSONTemplate
				}
				t, err := template.New("").Funcs(format.Funcs()).Parse(text)
				if err == nil {
					err = t.Execute(io.Discard, &eventMessage{})
				}
				if err != nil {
					return &StatusError{Status: "Error parsing format: " + err.Error(), Code: exitTemplate}
				}
				tmpl = t
			}
			flt, err := filters.Parsed()
			if err != nil {
				return err
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			q := url.Values{}
			now := time.Now()
			if since != "" {
				ts, err := timestamp(since, now)
				if err != nil {
					return err
				}
				q.Set("since", ts)
			}
			if until != "" {
				ts, err := timestamp(until, now)
				if err != nil {
					return err
				}
				q.Set("until", ts)
			}
			filterQuery(q, flt.Encode())
			resp, err := client.Request(ctx, "GET", "/events", q, nil, nil)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			dec := json.NewDecoder(resp.Body)
			for {
				var e eventMessage
				if err := dec.Decode(&e); err != nil {
					if errors.Is(err, io.EOF) {
						return nil
					}
					return err
				}
				if tmpl == nil {
					printEvent(c.streams.Out, e)
					continue
				}
				if err := tmpl.Execute(c.streams.Out, e); err != nil {
					return err
				}
				fmt.Fprintln(c.streams.Out)
			}
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&since, "since", "", "Show all events created since timestamp")
	fl.StringVar(&until, "until", "", "Stream events until this timestamp")
	fl.VarP(filters, "filter", "f", "Filter output based on conditions provided")
	fl.StringVar(&f, "format", "", inspectFormatHelp)
	return cmd
}

// Stats.

type statsEntry struct {
	container                       string
	name, id                        string
	cpu, mem, memLimit, memPerc     float64
	netRx, netTx, blkRead, blkWrite float64
	pids                            uint64
	invalid                         bool
	err                             error
}

type statsRow struct {
	s     statsEntry
	trunc bool
	os    string
}

func (r *statsRow) MarshalJSON() ([]byte, error) { return format.MethodsJSON(r) }
func (r *statsRow) Container() string            { return r.s.container }
func (r *statsRow) Name() string {
	if n := strings.TrimPrefix(r.s.name, "/"); n != "" {
		return n
	}
	return "--"
}
func (r *statsRow) ID() string {
	if r.trunc {
		return truncateID(r.s.id)
	}
	return r.s.id
}
func (r *statsRow) CPUPerc() string {
	if r.s.invalid {
		return "--"
	}
	return strconv.FormatFloat(r.s.cpu, 'f', 2, 64) + "%"
}
func (r *statsRow) MemUsage() string {
	if r.s.invalid {
		return "-- / --"
	}
	if r.os == "windows" {
		return units.BytesSize(r.s.mem)
	}
	return units.BytesSize(r.s.mem) + " / " + units.BytesSize(r.s.memLimit)
}
func (r *statsRow) MemPerc() string {
	if r.s.invalid || r.os == "windows" {
		return "--"
	}
	return strconv.FormatFloat(r.s.memPerc, 'f', 2, 64) + "%"
}
func (r *statsRow) NetIO() string {
	if r.s.invalid {
		return "--"
	}
	return units.HumanSizeWithPrecision(r.s.netRx, 3) + " / " + units.HumanSizeWithPrecision(r.s.netTx, 3)
}
func (r *statsRow) BlockIO() string {
	if r.s.invalid {
		return "--"
	}
	return units.HumanSizeWithPrecision(r.s.blkRead, 3) + " / " + units.HumanSizeWithPrecision(r.s.blkWrite, 3)
}
func (r *statsRow) PIDs() string {
	if r.s.invalid || r.os == "windows" {
		return "--"
	}
	return strconv.FormatUint(r.s.pids, 10)
}

var statsHeader = map[string]string{
	"Container": "CONTAINER", "Name": "NAME", "ID": "CONTAINER ID", "CPUPerc": "CPU %", "MemUsage": "MEM USAGE / LIMIT",
	"MemPerc": "MEM %", "NetIO": "NET I/O", "BlockIO": "BLOCK I/O", "PIDs": "PIDS",
}

type statsSample struct {
	Name string `json:"name"`
	ID   string `json:"id"`
	CPU  struct {
		Usage struct {
			Total  uint64   `json:"total_usage"`
			PerCPU []uint64 `json:"percpu_usage"`
		} `json:"cpu_usage"`
		System uint64 `json:"system_cpu_usage"`
		Online uint32 `json:"online_cpus"`
	} `json:"cpu_stats"`
	PreCPU struct {
		Usage struct {
			Total uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		System uint64 `json:"system_cpu_usage"`
	} `json:"precpu_stats"`
	Memory struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		Rx uint64 `json:"rx_bytes"`
		Tx uint64 `json:"tx_bytes"`
	} `json:"networks"`
	Blkio struct {
		Bytes []struct {
			Op    string `json:"op"`
			Value uint64 `json:"value"`
		} `json:"io_service_bytes_recursive"`
	} `json:"blkio_stats"`
	Pids struct {
		Current uint64 `json:"current"`
	} `json:"pids_stats"`
}

func (s statsSample) entry(container string) statsEntry {
	e := statsEntry{container: container, name: s.Name, id: s.ID}
	cpuDelta := float64(s.CPU.Usage.Total) - float64(s.PreCPU.Usage.Total)
	sysDelta := float64(s.CPU.System) - float64(s.PreCPU.System)
	online := float64(s.CPU.Online)
	if online == 0 {
		online = float64(len(s.CPU.Usage.PerCPU))
	}
	if sysDelta > 0 && cpuDelta > 0 {
		e.cpu = cpuDelta / sysDelta * online * 100
	}
	mem := float64(s.Memory.Usage)
	if v, ok := s.Memory.Stats["total_inactive_file"]; ok && v < s.Memory.Usage {
		mem = float64(s.Memory.Usage - v)
	} else if v := s.Memory.Stats["inactive_file"]; v < s.Memory.Usage {
		mem = float64(s.Memory.Usage - v)
	}
	e.mem, e.memLimit = mem, float64(s.Memory.Limit)
	if s.Memory.Limit != 0 {
		e.memPerc = mem / float64(s.Memory.Limit) * 100
	}
	for _, n := range s.Networks {
		e.netRx += float64(n.Rx)
		e.netTx += float64(n.Tx)
	}
	for _, b := range s.Blkio.Bytes {
		if b.Op == "" {
			continue
		}
		switch b.Op[0] {
		case 'r', 'R':
			e.blkRead += float64(b.Value)
		case 'w', 'W':
			e.blkWrite += float64(b.Value)
		}
	}
	e.pids = s.Pids.Current
	return e
}

// statsTarget is one container's figures as the stream updates them.
type statsTarget struct {
	mu sync.Mutex
	e  statsEntry
}

func (t *statsTarget) get() statsEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.e
}

// statsSet is the containers shown, in the order they were added.
type statsSet struct {
	mu   sync.Mutex
	list []*statsTarget
}

func (s *statsSet) add(id string) (*statsTarget, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.list {
		if t.e.container == id {
			return t, false
		}
	}
	t := &statsTarget{e: statsEntry{container: id}}
	s.list = append(s.list, t)
	return t, true
}

func (s *statsSet) remove(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, t := range s.list {
		if t.e.container == id {
			s.list = append(s.list[:i], s.list[i+1:]...)
			return
		}
	}
}

func (s *statsSet) snapshot() []statsEntry {
	s.mu.Lock()
	list := append([]*statsTarget(nil), s.list...)
	s.mu.Unlock()
	out := make([]statsEntry, 0, len(list))
	for _, t := range list {
		out = append(out, t.get())
	}
	return out
}

// collect reads a container's samples, as docker's does: one with
// --no-stream (with the engine's previous sample, for CPU %), else every
// one; 2 s without one marks it invalid. first is called once.
func (c *CLI) collect(ctx context.Context, client *engine.Client, t *statsTarget, streaming bool, first func()) {
	var once sync.Once
	done := func() { once.Do(first) }
	defer done()
	q := url.Values{}
	q.Set("stream", strconv.FormatBool(streaming))
	resp, err := client.Request(ctx, "GET", "/containers/"+t.e.container+"/stats", q, nil, nil)
	if err != nil {
		t.mu.Lock()
		t.e.err, t.e.invalid = err, true
		t.mu.Unlock()
		return
	}
	samples := make(chan error, 1)
	go func() {
		defer resp.Body.Close()
		dec := json.NewDecoder(resp.Body)
		for {
			var s statsSample
			if err := dec.Decode(&s); err != nil {
				samples <- err
				return
			}
			e := s.entry(t.e.container)
			t.mu.Lock()
			t.e = e
			t.mu.Unlock()
			samples <- nil
			if !streaming {
				return
			}
		}
	}()
	for {
		select {
		case <-time.After(2 * time.Second):
			t.mu.Lock()
			t.e = statsEntry{container: t.e.container, name: t.e.name, id: t.e.id, invalid: true,
				err: errors.New("timeout waiting for stats")}
			t.mu.Unlock()
			done()
		case err := <-samples:
			if err != nil {
				t.mu.Lock()
				t.e.err, t.e.invalid = err, true
				t.mu.Unlock()
				return
			}
			done()
			if !streaming {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func (c *CLI) statsCommand(name string) *cobra.Command {
	var all, noStream, noTrunc bool
	var f string
	filters := opts.NewFilterValue()
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] [CONTAINER...]",
		Short: "Display a live stream of container(s) resource usage statistics",
		RunE: func(cmd *cobra.Command, args []string) error {
			flt, err := filters.Parsed()
			if err != nil {
				return err
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			osType := ""
			if p, err := client.Ping(ctx); err == nil {
				osType = p.OSType
			}
			set := &statsSet{}
			var wg sync.WaitGroup
			start := func(id string) {
				if t, added := set.add(id); added {
					wg.Add(1)
					go c.collect(ctx, client, t, !noStream, wg.Done)
				}
			}
			showAll := len(args) == 0
			eventsErr := make(chan error, 1)
			if showAll {
				for k := range flt {
					if k != "label" {
						return errors.New("invalid filter '" + k + "'")
					}
				}
				ef := flt.Clone()
				ef.Add("type", "container")
				q := url.Values{}
				filterQuery(q, ef.Encode())
				resp, err := client.Request(ctx, "GET", "/events", q, nil, nil)
				if err != nil {
					return err
				}
				go func() {
					defer resp.Body.Close()
					dec := json.NewDecoder(resp.Body)
					for {
						var e eventMessage
						if err := dec.Decode(&e); err != nil {
							eventsErr <- err
							return
						}
						if e.Actor.ID == "" {
							continue
						}
						switch e.Action {
						case "start":
							start(e.Actor.ID)
						case "create":
							if all {
								start(e.Actor.ID)
							}
						case "destroy":
							set.remove(e.Actor.ID)
						case "die":
							if !all {
								set.remove(e.Actor.ID)
							}
						}
					}
				}()
				q = url.Values{}
				if all {
					q.Set("all", "1")
				}
				filterQuery(q, flt.Encode())
				var list []containerSummary
				if err := client.GetJSON(ctx, "/containers/json", q, &list); err != nil {
					return err
				}
				for _, ct := range list {
					start(ct.ID)
				}
				wg.Wait()
			} else {
				if len(flt) > 0 {
					return errors.New("filtering is not supported when specifying a list of containers")
				}
				for _, a := range args {
					start(a)
				}
				wg.Wait()
				var errs []error
				for _, e := range set.snapshot() {
					if e.err != nil {
						errs = append(errs, e.err)
					}
				}
				if err := joinErrors(errs); err != nil {
					return err
				}
			}
			tmpl := f
			if tmpl == "" {
				if cfg, err := c.Config(); err == nil {
					tmpl = cfg.String("statsFormat")
				}
			}
			if tmpl == "" || tmpl == format.TableKey {
				tmpl = "table {{.ID}}\t{{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}\t{{.MemPerc}}\t{{.NetIO}}\t{{.BlockIO}}\t{{.PIDs}}"
				if osType == "windows" {
					tmpl = "table {{.ID}}\t{{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}\t{{.NetIO}}\t{{.BlockIO}}"
				}
			}
			header := statsHeader
			if osType == "windows" {
				header = map[string]string{}
				for k, v := range statsHeader {
					header[k] = v
				}
				header["MemUsage"] = "PRIV WORKING SET"
			}
			render := func(w io.Writer, entries []statsEntry) error {
				rows := make([]any, 0, len(entries))
				for _, e := range entries {
					rows = append(rows, &statsRow{s: e, trunc: !noTrunc, os: osType})
				}
				return format.Write(w, "", tmpl, header, rows)
			}
			if noStream {
				entries := set.snapshot()
				if len(entries) == 0 {
					return nil
				}
				var buf bytes.Buffer
				if err := render(&buf, entries); err != nil {
					return err
				}
				_, _ = c.streams.Out.Write(buf.Bytes())
				return nil
			}
			ticker := time.NewTicker(500 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					entries := set.snapshot()
					if len(entries) == 0 && !showAll {
						_, _ = io.WriteString(c.streams.Out, "\033[H\033[J")
						return nil
					}
					var buf, frame bytes.Buffer
					if err := render(&buf, entries); err != nil {
						return err
					}
					frame.WriteString("\033[H")
					for _, line := range bytes.Split(buf.Bytes(), []byte{'\n'}) {
						frame.Write(line)
						frame.WriteString("\033[K\n")
					}
					frame.WriteString("\033[J")
					_, _ = c.streams.Out.Write(frame.Bytes())
				case err := <-eventsErr:
					if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
						return nil
					}
					return err
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		},
	}
	fl := cmd.Flags()
	fl.BoolVarP(&all, "all", "a", false, "Show all containers (default shows just running)")
	fl.VarP(filters, "filter", "f", "Filter output based on conditions provided")
	fl.BoolVar(&noStream, "no-stream", false, "Disable streaming stats and only pull the first result")
	fl.BoolVar(&noTrunc, "no-trunc", false, "Do not truncate output")
	fl.StringVar(&f, "format", "", "Format output using a custom template")
	return cmd
}
