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
			if !force && !c.confirm(msg.String()) {
				return cancelled()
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
	BuildCache []struct {
		Size          int64
		InUse, Shared bool
	}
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
			if verbose {
				return &engine.UnsupportedError{What: "`docker system df --verbose`"}
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			var du diskUsage
			if err := client.GetJSON(ctx, "/system/df", nil, &du); err != nil {
				return err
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

func (c *CLI) statsCommand(name string) *cobra.Command {
	var all, noStream, noTrunc bool
	var f string
	filters := opts.NewFilterValue()
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] [CONTAINER...]",
		Short: "Display a live stream of container(s) resource usage statistics",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !noStream {
				return &engine.UnsupportedError{What: "`docker stats` without --no-stream"}
			}
			flt, err := filters.Parsed()
			if err != nil {
				return err
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			targets := args
			if len(args) == 0 {
				for k := range flt {
					if k != "label" {
						return errors.New("invalid filter '" + k + "'")
					}
				}
				q := url.Values{}
				if all {
					q.Set("all", "1")
				}
				filterQuery(q, flt.Encode())
				var list []containerSummary
				if err := client.GetJSON(ctx, "/containers/json", q, &list); err != nil {
					return err
				}
				for _, ct := range list {
					targets = append(targets, ct.ID)
				}
			} else if len(flt) > 0 {
				return errors.New("filtering is not supported when specifying a list of containers")
			}
			entries := make([]statsEntry, len(targets))
			var wg sync.WaitGroup
			for i, target := range targets {
				wg.Add(1)
				go func() {
					defer wg.Done()
					entries[i] = c.statsOnce(ctx, client, target)
				}()
			}
			wg.Wait()
			if len(args) > 0 {
				var errs []error
				for _, e := range entries {
					if e.err != nil {
						errs = append(errs, e.err)
					}
				}
				if err := joinErrors(errs); err != nil {
					return err
				}
			}
			if len(entries) == 0 {
				return nil
			}
			tmpl := f
			if tmpl == "" {
				if cfg, err := c.Config(); err == nil {
					tmpl = cfg.String("statsFormat")
				}
			}
			osType := ""
			if p, err := client.Ping(ctx); err == nil {
				osType = p.OSType
			}
			if tmpl == "" || tmpl == format.TableKey {
				tmpl = "table {{.ID}}\t{{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}\t{{.MemPerc}}\t{{.NetIO}}\t{{.BlockIO}}\t{{.PIDs}}"
				if osType == "windows" {
					tmpl = "table {{.ID}}\t{{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}\t{{.NetIO}}\t{{.BlockIO}}"
				}
			}
			rows := make([]any, 0, len(entries))
			for _, e := range entries {
				rows = append(rows, &statsRow{s: e, trunc: !noTrunc, os: osType})
			}
			header := statsHeader
			if osType == "windows" {
				header = map[string]string{}
				for k, v := range statsHeader {
					header[k] = v
				}
				header["MemUsage"] = "PRIV WORKING SET"
			}
			return format.Write(c.streams.Out, "", tmpl, header, rows)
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

// statsOnce is one sample (with the engine's previous one, for CPU %),
// as docker's --no-stream asks for it; 2 seconds at most.
func (c *CLI) statsOnce(ctx context.Context, client *engine.Client, target string) statsEntry {
	e := statsEntry{container: target}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	q := url.Values{}
	q.Set("stream", "false")
	var s statsSample
	if err := client.JSON(ctx, "GET", "/containers/"+target+"/stats", q, nil, &s); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = errors.New("timeout waiting for stats")
		}
		e.err, e.invalid = err, true
		return e
	}
	return s.entry(target)
}
