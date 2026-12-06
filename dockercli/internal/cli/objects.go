package cli

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/docker/go-units"
	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/format"
	"github.com/castlemilk/micropod/dockercli/internal/opts"
)

// Volumes.

type volumeSummary struct {
	Name, Driver, Mountpoint, Scope string
	Labels                          map[string]string
	UsageData                       *struct{ Size, RefCount int64 }
	ClusterVolume                   *struct{}
}

const defaultVolumeTable = "table {{.Driver}}\t{{.Name}}"

var volumeHeader = map[string]string{
	"ID": "ID", "Name": "VOLUME NAME", "Group": "GROUP", "Driver": "DRIVER", "Scope": "SCOPE",
	"Availability": "AVAILABILITY", "Mountpoint": "MOUNTPOINT", "Labels": "LABELS", "Links": "LINKS", "Size": "SIZE",
	"Status": "STATUS",
}

type volumeRow struct{ v volumeSummary }

func (r *volumeRow) MarshalJSON() ([]byte, error) { return format.MethodsJSON(r) }
func (r *volumeRow) Name() string                 { return r.v.Name }
func (r *volumeRow) Driver() string               { return r.v.Driver }
func (r *volumeRow) Scope() string                { return r.v.Scope }
func (r *volumeRow) Mountpoint() string           { return r.v.Mountpoint }
func (r *volumeRow) Labels() string               { return joinLabels(r.v.Labels) }
func (r *volumeRow) Label(name string) string     { return r.v.Labels[name] }
func (r *volumeRow) Links() string {
	if r.v.UsageData == nil {
		return "N/A"
	}
	return strconv.FormatInt(r.v.UsageData.RefCount, 10)
}
func (r *volumeRow) Size() string {
	if r.v.UsageData == nil {
		return "N/A"
	}
	return units.HumanSize(float64(r.v.UsageData.Size))
}
func (r *volumeRow) Group() string        { return "N/A" }
func (r *volumeRow) Availability() string { return "N/A" }
func (r *volumeRow) Status() string       { return "N/A" }

// joinLabels is docker's k=v list, sorted, comma separated.
func joinLabels(labels map[string]string) string {
	if labels == nil {
		return ""
	}
	out := make([]string, 0, len(labels))
	for k, v := range labels {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func (c *CLI) volumeLsCommand() *cobra.Command {
	var quiet, cluster bool
	filters := opts.NewFilterValue()
	var f string
	cmd := &cobra.Command{
		Use:     "ls [OPTIONS]",
		Aliases: []string{"list"},
		Short:   "List volumes",
		Args:    noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cluster {
				return &StatusError{Status: "micropod docker: `docker volume ls --cluster` is not available: " + noSwarm,
					Code: exitFailure}
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			flt, err := filters.Parsed()
			if err != nil {
				return err
			}
			q := url.Values{}
			filterQuery(q, flt.Encode())
			var res struct{ Volumes []volumeSummary }
			if err := client.GetJSON(ctx, "/volumes", q, &res); err != nil {
				return err
			}
			sort.SliceStable(res.Volumes, func(a, b int) bool {
				return naturalCompare(res.Volumes[a].Name, res.Volumes[b].Name) < 0
			})
			tmpl := listFormat(c.configFormat(f, "volumesFormat", quiet), quiet, defaultVolumeTable, "{{.Name}}")
			rows := make([]any, 0, len(res.Volumes))
			for _, v := range res.Volumes {
				rows = append(rows, &volumeRow{v: v})
			}
			return format.Write(c.streams.Out, "", tmpl, volumeHeader, rows)
		},
	}
	fl := cmd.Flags()
	fl.BoolVarP(&quiet, "quiet", "q", false, "Only display volume names")
	fl.StringVar(&f, "format", "", "Format output using a custom template")
	fl.VarP(filters, "filter", "f", "Provide filter values (e.g. \"dangling=true\")")
	fl.BoolVar(&cluster, "cluster", false, "Display only cluster volumes, and use cluster volume list formatting")
	return cmd
}

func (c *CLI) volumeCreateCommand() *cobra.Command {
	var driver, name string
	var driverOpts, labels []string
	cmd := &cobra.Command{
		Use:   "create [OPTIONS] [VOLUME]",
		Short: "Create a volume",
		Args:  maxArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				if name != "" {
					return errors.New("conflicting options: cannot specify a volume-name through both --name and as a positional arg")
				}
				name = args[0]
			}
			for _, flag := range []string{"group", "scope", "sharing", "availability", "type", "secret", "limit-bytes",
				"required-bytes", "topology-required", "topology-preferred"} {
				if cmd.Flags().Changed(flag) {
					return &StatusError{Status: "micropod docker: cluster volumes (--" + flag + ") are not available: " +
						noSwarm, Code: exitFailure}
				}
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			body := map[string]any{"Driver": driver, "DriverOpts": keyValues(driverOpts), "Name": name,
				"Labels": opts.Labels(labels)}
			var res struct{ Name string }
			if err := client.JSON(ctx, "POST", "/volumes/create", nil, body, &res); err != nil {
				return err
			}
			fmt.Fprintln(c.streams.Out, res.Name)
			return nil
		},
	}
	fl := cmd.Flags()
	fl.StringVarP(&driver, "driver", "d", "local", "Specify volume driver name")
	fl.StringVar(&name, "name", "", "Specify volume name")
	_ = fl.MarkHidden("name")
	fl.StringArrayVarP(&driverOpts, "opt", "o", nil, "Set driver specific options")
	fl.StringArrayVar(&labels, "label", nil, "Set metadata for a volume")
	for _, flag := range []string{"group", "scope", "sharing", "availability", "type", "secret", "limit-bytes",
		"required-bytes", "topology-required", "topology-preferred"} {
		fl.String(flag, "", "Cluster Volume option (not available on Micropod)")
		_ = fl.MarkHidden(flag)
	}
	return cmd
}

// keyValues is docker's map option (k=v; a bare key maps to "").
func keyValues(values []string) map[string]string {
	out := map[string]string{}
	for _, v := range values {
		k, val, _ := strings.Cut(v, "=")
		out[k] = val
	}
	return out
}

func (c *CLI) volumeRmCommand() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:     "rm [OPTIONS] VOLUME [VOLUME...]",
		Aliases: []string{"remove"},
		Short:   "Remove one or more volumes",
		Args:    requireArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			return c.eachName(args, func(name string) error {
				if strings.TrimSpace(name) == "" {
					return errors.New("invalid volume name or ID: value is empty")
				}
				q := url.Values{}
				if force {
					q.Set("force", "1")
				}
				return client.JSON(ctx, "DELETE", "/volumes/"+name, q, nil, nil)
			})
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Force the removal of one or more volumes")
	return cmd
}

func (c *CLI) volumePruneCommand() *cobra.Command {
	var all, force bool
	filters := opts.NewFilterValue()
	cmd := &cobra.Command{
		Use:   "prune [OPTIONS]",
		Short: "Remove unused local volumes",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			flt, err := c.pruneFilters(filters)
			if err != nil {
				return err
			}
			warning := "WARNING! This will remove anonymous local volumes not used by at least one container.\nAre you sure you want to continue?"
			if all {
				if _, ok := flt["all"]; ok {
					return errors.New("conflicting options: cannot specify both --all and --filter all=1")
				}
				flt.Add("all", "true")
				warning = "WARNING! This will remove all local volumes not used by at least one container.\nAre you sure you want to continue?"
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
			reclaimed, out, err := c.pruneVolumes(ctx, client, flt)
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
	cmd.Flags().BoolVarP(&all, "all", "a", false, "Remove all unused volumes, not just anonymous ones")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Do not prompt for confirmation")
	cmd.Flags().Var(filters, "filter", "Provide filter values (e.g. \"label=<label>\")")
	return cmd
}

// Networks.

type networkSummary struct {
	Name, ID, Driver, Scope          string `json:",omitempty"`
	Created                          string
	EnableIPv4, EnableIPv6, Internal bool
	Labels                           map[string]string
}

const defaultNetworkTable = "table {{.ID}}\t{{.Name}}\t{{.Driver}}\t{{.Scope}}"

var networkHeader = map[string]string{
	"ID": "NETWORK ID", "Name": "NAME", "Driver": "DRIVER", "Scope": "SCOPE", "IPv4": "IPV4", "IPv6": "IPV6",
	"Internal": "INTERNAL", "Labels": "LABELS", "CreatedAt": "CREATED AT",
}

type networkRow struct {
	trunc bool
	n     networkSummary
}

func (r *networkRow) MarshalJSON() ([]byte, error) { return format.MethodsJSON(r) }
func (r *networkRow) ID() string {
	if r.trunc {
		return truncateID(r.n.ID)
	}
	return r.n.ID
}
func (r *networkRow) Name() string             { return r.n.Name }
func (r *networkRow) Driver() string           { return r.n.Driver }
func (r *networkRow) Scope() string            { return r.n.Scope }
func (r *networkRow) IPv4() string             { return strconv.FormatBool(r.n.EnableIPv4) }
func (r *networkRow) IPv6() string             { return strconv.FormatBool(r.n.EnableIPv6) }
func (r *networkRow) Internal() string         { return strconv.FormatBool(r.n.Internal) }
func (r *networkRow) Labels() string           { return joinLabels(r.n.Labels) }
func (r *networkRow) Label(name string) string { return r.n.Labels[name] }
func (r *networkRow) CreatedAt() string {
	t, _ := time.Parse(time.RFC3339Nano, r.n.Created)
	return t.String()
}

func (c *CLI) networkLsCommand() *cobra.Command {
	var quiet, noTrunc bool
	filters := opts.NewFilterValue()
	var f string
	cmd := &cobra.Command{
		Use:     "ls [OPTIONS]",
		Aliases: []string{"list"},
		Short:   "List networks",
		Args:    noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			flt, err := filters.Parsed()
			if err != nil {
				return err
			}
			q := url.Values{}
			filterQuery(q, flt.Encode())
			var list []networkSummary
			if err := client.GetJSON(ctx, "/networks", q, &list); err != nil {
				return err
			}
			sort.SliceStable(list, func(a, b int) bool { return naturalCompare(list[a].Name, list[b].Name) < 0 })
			tmpl := listFormat(c.configFormat(f, "networksFormat", quiet), quiet, defaultNetworkTable, "{{.ID}}")
			rows := make([]any, 0, len(list))
			for _, n := range list {
				rows = append(rows, &networkRow{trunc: !noTrunc, n: n})
			}
			return format.Write(c.streams.Out, "", tmpl, networkHeader, rows)
		},
	}
	fl := cmd.Flags()
	fl.BoolVarP(&quiet, "quiet", "q", false, "Only display network IDs")
	fl.BoolVar(&noTrunc, "no-trunc", false, "Do not truncate the output")
	fl.StringVar(&f, "format", "", "Format output using a custom template")
	fl.VarP(filters, "filter", "f", "Provide filter values (e.g. \"driver=bridge\")")
	return cmd
}

func (c *CLI) networkCreateCommand() *cobra.Command {
	var driver, scope, configFrom, ipamDriver string
	var internal, ipv4, ipv6, attachable, ingress, configOnly bool
	var driverOpts, labels, subnets, ipRanges, gateways, auxAddresses, ipamOpts []string
	cmd := &cobra.Command{
		Use:   "create [OPTIONS] NETWORK",
		Short: "Create a network",
		Args:  exactly(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ingress {
				return &StatusError{Status: "micropod docker: `docker network create --ingress` is not available: " + noSwarm,
					Code: exitFailure}
			}
			ipam, err := ipamConfig(ipamDriver, subnets, ipRanges, gateways, auxAddresses, keyValues(ipamOpts))
			if err != nil {
				return err
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			body := map[string]any{
				"Name": args[0], "Driver": driver, "Scope": scope, "Internal": internal, "Attachable": attachable,
				"Ingress": ingress, "ConfigOnly": configOnly, "IPAM": ipam, "Options": keyValues(driverOpts),
				"Labels": opts.Labels(labels),
			}
			if configFrom != "" {
				body["ConfigFrom"] = map[string]string{"Network": configFrom}
			}
			if cmd.Flags().Changed("ipv4") {
				body["EnableIPv4"] = ipv4
			}
			if cmd.Flags().Changed("ipv6") {
				body["EnableIPv6"] = ipv6
			}
			var res struct {
				ID      string `json:"Id"`
				Warning string
			}
			if err := client.JSON(ctx, "POST", "/networks/create", nil, body, &res); err != nil {
				return err
			}
			fmt.Fprintln(c.streams.Out, res.ID)
			return nil
		},
	}
	fl := cmd.Flags()
	fl.StringVarP(&driver, "driver", "d", "bridge", "Driver to manage the Network")
	fl.StringArrayVarP(&driverOpts, "opt", "o", nil, "Set driver specific options")
	fl.StringArrayVar(&labels, "label", nil, "Set metadata on a network")
	fl.BoolVar(&internal, "internal", false, "Restrict external access to the network")
	fl.BoolVar(&ipv4, "ipv4", true, "Enable or disable IPv4 address assignment")
	fl.BoolVar(&ipv6, "ipv6", false, "Enable or disable IPv6 address assignment")
	fl.BoolVar(&attachable, "attachable", false, "Enable manual container attachment")
	fl.BoolVar(&ingress, "ingress", false, "Create swarm routing-mesh network")
	fl.StringVar(&scope, "scope", "", "Control the network's scope")
	fl.BoolVar(&configOnly, "config-only", false, "Create a configuration only network")
	fl.StringVar(&configFrom, "config-from", "", "The network from which to copy the configuration")
	fl.StringVar(&ipamDriver, "ipam-driver", "default", "IP Address Management Driver")
	fl.StringSliceVar(&subnets, "subnet", nil, "Subnet in CIDR format that represents a network segment")
	fl.StringSliceVar(&ipRanges, "ip-range", nil, "Allocate container ip from a sub-range")
	fl.StringSliceVar(&gateways, "gateway", nil, "IPv4 or IPv6 Gateway for the master subnet")
	fl.StringArrayVar(&auxAddresses, "aux-address", nil, "Auxiliary IPv4 or IPv6 addresses used by Network driver")
	fl.StringArrayVar(&ipamOpts, "ipam-opt", nil, "Set IPAM driver specific options")
	return cmd
}

type ipamEntry struct {
	Subnet     string            `json:"Subnet,omitempty"`
	IPRange    string            `json:"IPRange,omitempty"`
	Gateway    string            `json:"Gateway,omitempty"`
	AuxAddress map[string]string `json:"AuxiliaryAddresses,omitempty"`
}

// ipamConfig is docker's createIPAMConfig: every range, gateway and
// auxiliary address placed in the subnet that holds it.
func ipamConfig(driver string, subnets, ranges, gateways, aux []string, options map[string]string) (map[string]any, error) {
	if len(subnets) < len(ranges) || len(subnets) < len(gateways) {
		return nil, errors.New("every ip-range or gateway must have a corresponding subnet")
	}
	entries := map[string]*ipamEntry{}
	var order []string
	for _, s := range subnets {
		for k := range entries {
			a, err := subnetMatches(s, k)
			if err != nil {
				return nil, err
			}
			b, err := subnetMatches(k, s)
			if err != nil {
				return nil, err
			}
			if a || b {
				return nil, errors.New("multiple overlapping subnet configuration is not supported")
			}
		}
		if _, _, err := net.ParseCIDR(s); err != nil {
			return nil, err
		}
		entries[s] = &ipamEntry{Subnet: s, AuxAddress: map[string]string{}}
		order = append(order, s)
	}
	place := func(value, what string, set func(e *ipamEntry, s string) error) error {
		match := false
		for _, s := range subnets {
			ok, err := subnetMatches(s, value)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			if err := set(entries[s], s); err != nil {
				return err
			}
			match = true
		}
		if !match {
			return fmt.Errorf("no matching subnet for %s %s", what, value)
		}
		return nil
	}
	for _, r := range ranges {
		if err := place(r, "range", func(e *ipamEntry, s string) error {
			if e.IPRange != "" {
				return fmt.Errorf("cannot configure multiple ranges (%s, %s) on the same subnet (%s)", r, e.IPRange, s)
			}
			e.IPRange = r
			return nil
		}); err != nil {
			return nil, err
		}
	}
	for _, g := range gateways {
		if err := place(g, "gateway", func(e *ipamEntry, s string) error {
			if e.Gateway != "" {
				return fmt.Errorf("cannot configure multiple gateways (%s, %s) for the same subnet (%s)", g, e.Gateway, s)
			}
			e.Gateway = g
			return nil
		}); err != nil {
			return nil, err
		}
	}
	for name, a := range keyValues(aux) {
		if a == "" {
			continue
		}
		if err := place(a, "aux-address", func(e *ipamEntry, _ string) error {
			e.AuxAddress[name] = a
			return nil
		}); err != nil {
			return nil, err
		}
	}
	config := make([]*ipamEntry, 0, len(order))
	for _, s := range order {
		config = append(config, entries[s])
	}
	return map[string]any{"Driver": driver, "Config": config, "Options": options}, nil
}

func subnetMatches(subnet, data string) (bool, error) {
	_, s, err := net.ParseCIDR(subnet)
	if err != nil {
		return false, fmt.Errorf("invalid subnet: %w", err)
	}
	var ip net.IP
	if strings.Contains(data, "/") {
		if ip, _, err = net.ParseCIDR(data); err != nil {
			return false, err
		}
	} else {
		ip = net.ParseIP(data)
	}
	return s.Contains(ip), nil
}

func (c *CLI) networkRmCommand() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:     "rm NETWORK [NETWORK...]",
		Aliases: []string{"remove"},
		Short:   "Remove one or more networks",
		Args:    requireArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			status := 0
			for _, name := range args {
				var n struct{ Ingress bool }
				if err := client.GetJSON(ctx, "/networks/"+name, nil, &n); err == nil && n.Ingress {
					if !c.confirm("WARNING! Before removing the routing-mesh network, make sure all the nodes in your swarm run the same docker engine version. Otherwise, removal may not be effective and functionality of newly create ingress networks will be impaired.\nAre you sure you want to continue?") {
						continue
					}
				}
				if err := client.JSON(ctx, "DELETE", "/networks/"+name, nil, nil, nil); err != nil {
					if force && isNotFound(err) {
						continue
					}
					fmt.Fprintln(c.streams.Err, err)
					status = 1
					continue
				}
				fmt.Fprintln(c.streams.Out, name)
			}
			if status != 0 {
				return &StatusError{Status: "exit status " + strconv.Itoa(status), Code: status}
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Do not error if the network does not exist")
	return cmd
}

func (c *CLI) networkConnectCommand() *cobra.Command {
	var ip, ip6 string
	var links, aliases, linkLocal, driverOpts []string
	var gwPriority int
	cmd := &cobra.Command{
		Use:   "connect [OPTIONS] NETWORK CONTAINER",
		Short: "Connect a container to a network",
		Args:  exactly(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			ipam := map[string]any{}
			if ip != "" {
				ipam["IPv4Address"] = ip
			}
			if ip6 != "" {
				ipam["IPv6Address"] = ip6
			}
			if len(linkLocal) > 0 {
				ipam["LinkLocalIPs"] = linkLocal
			}
			dopts := map[string]string{}
			for _, o := range driverOpts {
				k, v, ok := strings.Cut(o, "=")
				if !ok {
					return fmt.Errorf("invalid key value pair format in driver options")
				}
				dopts[strings.ToLower(k)] = v
			}
			endpoint := map[string]any{"IPAMConfig": ipam, "Links": links, "Aliases": aliases, "DriverOpts": dopts,
				"GwPriority": gwPriority}
			body := map[string]any{"Container": args[1], "EndpointConfig": endpoint}
			return client.JSON(ctx, "POST", "/networks/"+args[0]+"/connect", nil, body, nil)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&ip, "ip", "", `IPv4 address (e.g., "172.30.100.104")`)
	fl.StringVar(&ip6, "ip6", "", `IPv6 address (e.g., "2001:db8::33")`)
	fl.StringArrayVar(&links, "link", nil, "Add link to another container")
	fl.StringSliceVar(&aliases, "alias", nil, "Add network-scoped alias for the container")
	fl.StringSliceVar(&linkLocal, "link-local-ip", nil, "Add a link-local address for the container")
	fl.StringSliceVar(&driverOpts, "driver-opt", nil, "driver options for the network")
	fl.IntVar(&gwPriority, "gw-priority", 0, "Highest gw-priority provides the default gateway. Accepts positive and negative values.")
	return cmd
}

func (c *CLI) networkDisconnectCommand() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "disconnect [OPTIONS] NETWORK CONTAINER",
		Short: "Disconnect a container from a network",
		Args:  exactly(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			body := map[string]any{"Container": args[1], "Force": force}
			return client.JSON(ctx, "POST", "/networks/"+args[0]+"/disconnect", nil, body, nil)
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Force the container to disconnect from a network")
	return cmd
}

func (c *CLI) networkPruneCommand() *cobra.Command {
	var force bool
	filters := opts.NewFilterValue()
	cmd := &cobra.Command{
		Use:   "prune [OPTIONS]",
		Short: "Remove all unused networks",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			flt, err := c.pruneFilters(filters)
			if err != nil {
				return err
			}
			if !force {
				ok, err := c.confirmOn(cmd, "WARNING! This will remove all custom networks not used by at least one container.\nAre you sure you want to continue?")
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
			out, err := c.pruneNetworks(ctx, client, flt)
			if err != nil {
				return err
			}
			if out != "" {
				fmt.Fprintln(c.streams.Out, out)
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Do not prompt for confirmation")
	cmd.Flags().Var(filters, "filter", "Provide filter values (e.g. \"until=<timestamp>\")")
	return cmd
}
