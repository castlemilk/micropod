package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/distribution/reference"
)

// Event is one step of a compose operation, as docker compose's progress
// shows it: "Container demo-web-1 Started".
type Event struct {
	ID, Text, Details string
}

// Progress shows a compose operation's events.
type Progress interface {
	Event(Event)
}

// Plain is docker compose's plain progress: one line per event, " ID Text
// Details", to w.
type Plain struct {
	W  io.Writer
	mu sync.Mutex
}

func (p *Plain) Event(e Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprintln(p.W, "", e.ID, e.Text, e.Details)
}

// Quiet shows nothing.
type Quiet struct{}

func (Quiet) Event(Event) {}

// Service runs compose operations against an engine.
type Service struct {
	Engine   Engine
	Progress Progress
	// Warn prints a warning as docker compose logs one.
	Warn func(format string, args ...any)
	// Pull pulls an image for a service (the CLI's pull, with its registry
	// login rule); Micropod's progress shows its steps.
	Pull func(ctx context.Context, image, platform string) error
	// Build builds a service's image (the CLI's build), when up needs it.
	Build func(ctx context.Context, service string) error
	// Info is where docker compose prints its notes ("No container to
	// kill"): stderr, or stdout with COMPOSE_STATUS_STDOUT.
	Info io.Writer

	// imageVolumes are the images up found to declare VOLUMEs.
	imageVolumes map[string]bool
}

func (s *Service) event(id, text string) { s.Progress.Event(Event{ID: id, Text: text}) }

func (s *Service) warn(format string, args ...any) {
	if s.Warn != nil {
		s.Warn(format, args...)
	}
}

// UpOptions are up's and create's.
type UpOptions struct {
	Services []string
	// ForceRecreate recreates the services named (all when none is);
	// AlwaysRecreateDeps the services they depend on too.
	ForceRecreate      bool
	AlwaysRecreateDeps bool
	NoRecreate         bool
	// RenewAnonVolumes (-V) recreates the services named with new
	// anonymous volumes, not the ones their containers had.
	RenewAnonVolumes bool
	RemoveOrphans    bool
	// IgnoreOrphans (COMPOSE_IGNORE_ORPHANS) does not warn of orphans.
	IgnoreOrphans bool
	NoStart       bool
	Timeout       *int
	// Pull is the pull policy: "" (missing), "always", "never", "missing".
	Pull string
	// NetworksOnly makes the networks and volumes, and no container.
	NetworksOnly bool
}

// Specified is docker compose's getSpecifiedContainer: the service's
// container numbered index (the engine asked for that number), or with
// index 0 its first by number, one-offs last.
func (s *Service) Specified(ctx context.Context, project, service string, oneoffs, all bool, index int) (Container, error) {
	labels := []string{projectFilter(project), ConfigHashLabel, ServiceLabel + "=" + service}
	if !oneoffs {
		labels = append(labels, OneoffLabel+"=False")
	}
	if index > 0 {
		labels = append(labels, ContainerNumberLabel+"="+strconv.Itoa(index))
	}
	list, err := containers(ctx, s.Engine, all, labels...)
	if err != nil {
		return Container{}, err
	}
	if len(list) == 0 {
		if index > 0 {
			return Container{}, fmt.Errorf("service %q is not running container #%d", service, index)
		}
		return Container{}, fmt.Errorf("service %q is not running", service)
	}
	slices.SortStableFunc(list, func(a, b Container) int {
		x, y := a.Labels[OneoffLabel] == "True", b.Labels[OneoffLabel] == "True"
		if x || y {
			switch {
			case !x && y:
				return -1
			case x && !y:
				return 1
			}
			return 0
		}
		n, _ := strconv.Atoi(a.Number())
		m, _ := strconv.Atoi(b.Number())
		return n - m
	})
	return list[0], nil
}

// List is list, for the commands that address a service's containers.
func (s *Service) List(ctx context.Context, project string, all, exclude bool, services ...string) ([]Container, error) {
	return s.list(ctx, project, all, exclude, services...)
}

// list is the project's containers as docker compose asks for them: with a
// config hash, without one-offs when exclude says so, of one service when
// one is named (several are picked out of the answer).
func (s *Service) list(ctx context.Context, project string, all, exclude bool, services ...string) ([]Container, error) {
	labels := []string{projectFilter(project), ConfigHashLabel}
	if len(services) == 1 {
		labels = append(labels, ServiceLabel+"="+services[0])
	}
	if exclude {
		labels = append(labels, OneoffLabel+"=False")
	}
	list, err := containers(ctx, s.Engine, all, labels...)
	if err != nil || len(services) < 2 {
		return list, err
	}
	return slices.DeleteFunc(list, func(c Container) bool { return !slices.Contains(services, c.Service()) }), nil
}

// Up creates the project's networks, volumes and containers that are
// missing or changed, and starts them, each service after those it depends
// on are as its depends_on asks.
func (s *Service) Up(ctx context.Context, p *types.Project, o UpOptions) error {
	only := p
	if len(o.Services) > 0 || o.NetworksOnly {
		var err error
		if only, err = p.WithSelectedServices(o.Services); err != nil {
			return err
		}
		if o.NetworksOnly {
			only.Services = types.Services{}
		}
	}
	images, err := s.ensureImages(ctx, only, o.Pull)
	if err != nil {
		return err
	}
	observed, err := containers(ctx, s.Engine, true, ConfigHashLabel, projectFilter(p.Name))
	if err != nil {
		return err
	}
	var nets []networkSummary
	if err := s.Engine.GetJSON(ctx, "/networks", labelFilter(false, projectFilter(p.Name)), &nets); err != nil {
		return err
	}
	var vols struct{ Volumes []volumeSummary }
	if err := s.Engine.GetJSON(ctx, "/volumes", labelFilter(false, projectFilter(p.Name)), &vols); err != nil {
		return err
	}
	if err := s.orphans(ctx, p, observed, o.RemoveOrphans, o.IgnoreOrphans); err != nil {
		return err
	}
	if !o.NetworksOnly {
		if err := s.runningEvents(only, observed, images, o); err != nil {
			return err
		}
	}
	if err := s.ensureNetworks(ctx, p, nets); err != nil {
		return err
	}
	if err := s.ensureVolumes(ctx, p, vols.Volumes); err != nil {
		return err
	}
	if o.NetworksOnly {
		return nil
	}
	return s.ensureServices(ctx, p, observed, images, o)
}

// ensureImages finds each service's image (pulling what is missing, as the
// pull policy says) and returns its ID by image name.
func (s *Service) ensureImages(ctx context.Context, p *types.Project, policy string) (map[string]string, error) {
	ids := map[string]string{}
	for _, name := range p.ServiceNames() {
		svc := p.Services[name]
		image := ImageName(svc, p.Name)
		if _, done := ids[image]; done {
			continue
		}
		pull := svc.PullPolicy
		if policy != "" && policy != "policy" {
			pull = policy
		}
		var inspect struct {
			ID     string `json:"Id"`
			Config *struct {
				Volumes map[string]json.RawMessage
			}
		}
		// Noted once the image is known (pulled or built below, too).
		defer func() {
			if inspect.Config != nil && len(inspect.Config.Volumes) > 0 {
				if s.imageVolumes == nil {
					s.imageVolumes = map[string]bool{}
				}
				s.imageVolumes[image] = true
			}
		}()
		err := s.Engine.GetJSON(ctx, "/images/"+image+"/json", nil, &inspect)
		switch {
		case err == nil && pull != types.PullPolicyAlways:
		case err == nil || notFound(err):
			if pull == types.PullPolicyNever {
				return nil, fmt.Errorf("image %s not found and pull_policy is never", image)
			}
			if svc.Build != nil && pull != types.PullPolicyAlways {
				if s.Build == nil {
					return nil, fmt.Errorf("service %q has neither an image nor a build to make it", name)
				}
				if err := s.Build(ctx, name); err != nil {
					return nil, err
				}
				if err := s.Engine.GetJSON(ctx, "/images/"+image+"/json", nil, &inspect); err != nil {
					return nil, err
				}
				ids[image] = inspect.ID
				continue
			}
			if s.Pull == nil {
				return nil, fmt.Errorf("pull %s: no puller", image)
			}
			if err := s.Pull(ctx, image, svc.Platform); err != nil {
				return nil, err
			}
			if err := s.Engine.GetJSON(ctx, "/images/"+image+"/json", nil, &inspect); err != nil {
				return nil, err
			}
		default:
			return nil, err
		}
		ids[image] = inspect.ID
	}
	return ids, nil
}

func (s *Service) orphans(ctx context.Context, p *types.Project, observed []Container, remove, ignore bool) error {
	var orphans []Container
	for _, c := range observed {
		if orphaned(p, c) {
			orphans = append(orphans, c)
		}
	}
	if len(orphans) == 0 {
		return nil
	}
	if !remove {
		if ignore {
			return nil
		}
		var names []string
		for _, c := range orphans {
			names = append(names, c.Name())
		}
		s.warn("Found orphan containers (%s) for this project. If you removed or renamed this service in your compose file, you can run this command with the --remove-orphans flag to clean it up.", strings.Join(names, ", "))
		return nil
	}
	for _, c := range orphans {
		if err := s.removeContainer(ctx, c, nil, true); err != nil {
			return err
		}
	}
	return nil
}

// removeVolume is docker compose's: a volume not labelled as the project's
// (made by hand, by another tool, or another project's under the same
// name) is skipped, never removed.
func (s *Service) removeVolume(ctx context.Context, name, project string) error {
	id := "Volume " + name
	var got volumeSummary
	if err := s.Engine.GetJSON(ctx, "/volumes/"+name, nil, &got); err != nil {
		if notFound(err) {
			return nil
		}
		return fmt.Errorf("failed to inspect volume %s: %w", name, err)
	}
	if owner := got.Labels[ProjectLabel]; owner != project {
		reason := fmt.Sprintf("Volume belongs to project %q", owner)
		if owner == "" {
			reason = "Volume was not created by Docker Compose"
		}
		s.Progress.Event(Event{ID: id, Text: "Skipped", Details: reason})
		return nil
	}
	s.event(id, "Removing")
	// force=1 as docker compose sends it: the engine still refuses a
	// volume a container uses, and answers a gone one as removed.
	if err := s.Engine.JSON(ctx, "DELETE", "/volumes/"+name, url.Values{"force": {"1"}}, nil, nil); err != nil {
		switch {
		case conflict(err):
			s.event(id, "Resource is still in use")
			return nil
		case notFound(err):
			s.event(id, "Warning: No resource found to remove")
			return nil
		}
		return err
	}
	s.event(id, "Removed")
	return nil
}

// usedByOthers says whether a service that does not go down (enabled or
// not) mounts the project's volume key.
func usedByOthers(p *types.Project, key string, down map[string]bool) bool {
	all := maps.Clone(p.DisabledServices)
	if all == nil {
		all = types.Services{}
	}
	maps.Copy(all, p.Services)
	for name, svc := range all {
		if down[name] {
			continue
		}
		for _, v := range svc.Volumes {
			if v.Type == types.VolumeTypeVolume && v.Source == key {
				return true
			}
		}
	}
	return false
}

// orphaned is docker compose's isOrphaned: a one-off that finished, or a
// container of a service the project does not define (enabled or not).
func orphaned(p *types.Project, c Container) bool {
	if c.Labels[OneoffLabel] == "True" {
		return c.State == "exited" || c.State == "dead"
	}
	_, enabled := p.Services[c.Service()]
	_, disabled := p.DisabledServices[c.Service()]
	return !enabled && !disabled
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (s *Service) ensureNetworks(ctx context.Context, p *types.Project, observed []networkSummary) error {
	for _, key := range sortedKeys(p.Networks) {
		n := p.Networks[key]
		if slices.ContainsFunc(observed, func(o networkSummary) bool { return o.Labels[NetworkLabel] == key }) {
			continue
		}
		if bool(n.External) {
			var got networkSummary
			if err := s.Engine.GetJSON(ctx, "/networks/"+n.Name, nil, &got); err != nil {
				if notFound(err) {
					return fmt.Errorf("network %s declared as external, but could not be found", n.Name)
				}
				return err
			}
			continue
		}
		var got networkSummary
		err := s.Engine.GetJSON(ctx, "/networks/"+n.Name, nil, &got)
		if err == nil {
			if got.Labels[ProjectLabel] != p.Name {
				s.warn("a network with name %s exists but was not created by compose.\nSet `external: true` to use an existing network", n.Name)
			}
			continue
		}
		if !notFound(err) {
			return err
		}
		id := "Network " + n.Name
		s.event(id, "Creating")
		labels := map[string]string{}
		for k, v := range n.Labels {
			labels[k] = v
		}
		hash, err := networkHash(n)
		if err != nil {
			return err
		}
		labels[ConfigHashLabel] = hash
		labels[NetworkLabel] = key
		labels[ProjectLabel] = p.Name
		labels[VersionLabel] = Version
		body := networkCreate{Name: n.Name, Driver: n.Driver, Options: n.DriverOpts, Internal: n.Internal,
			Attachable: n.Attachable, Labels: labels, EnableIPv4: n.EnableIPv4, EnableIPv6: n.EnableIPv6}
		if n.Ipam.Driver != "" || len(n.Ipam.Config) > 0 || len(n.Ipam.Options) > 0 {
			body.IPAM = &ipam{Driver: n.Ipam.Driver, Options: n.Ipam.Options}
			for _, pool := range n.Ipam.Config {
				body.IPAM.Config = append(body.IPAM.Config, ipamConfig{Subnet: pool.Subnet, IPRange: pool.IPRange,
					Gateway: pool.Gateway, AuxAddress: pool.AuxiliaryAddresses})
			}
		}
		if err := s.Engine.JSON(ctx, "POST", "/networks/create", nil, body, nil); err != nil && !conflict(err) {
			return fmt.Errorf("failed to create network %s: %w", n.Name, err)
		}
		s.event(id, "Created")
	}
	return nil
}

// networkHash is a network's com.docker.compose.config-hash: the SHA-256 of
// its definition's JSON, with the labels compose adds.
func networkHash(n types.NetworkConfig) (string, error) {
	return jsonHash(n)
}

func volumeHash(v types.VolumeConfig) (string, error) {
	if v.Driver == "" {
		v.Driver = "local"
	}
	return jsonHash(v)
}

func (s *Service) ensureVolumes(ctx context.Context, p *types.Project, observed []volumeSummary) error {
	for _, key := range sortedKeys(p.Volumes) {
		v := p.Volumes[key]
		if slices.ContainsFunc(observed, func(o volumeSummary) bool { return o.Labels[VolumeLabel] == key }) {
			continue
		}
		var got volumeSummary
		err := s.Engine.GetJSON(ctx, "/volumes/"+v.Name, nil, &got)
		if bool(v.External) {
			if err != nil {
				if notFound(err) {
					return fmt.Errorf("external volume %q not found", v.Name)
				}
				return err
			}
			continue
		}
		if err == nil {
			switch owner := got.Labels[ProjectLabel]; owner {
			case p.Name:
			case "":
				s.warn("volume %q already exists but was not created by Docker Compose. Use `external: true` to use an existing volume", v.Name)
			default:
				s.warn("volume %q already exists but was created for project %q (expected %q). Use `external: true` to use an existing volume", v.Name, owner, p.Name)
			}
			continue
		}
		if !notFound(err) {
			return err
		}
		id := "Volume " + v.Name
		s.event(id, "Creating")
		labels := map[string]string{}
		for k, val := range v.Labels {
			labels[k] = val
		}
		hash, err := volumeHash(v)
		if err != nil {
			return err
		}
		labels[ConfigHashLabel] = hash
		labels[VolumeLabel] = key
		labels[ProjectLabel] = p.Name
		labels[VersionLabel] = Version
		body := volumeCreate{Name: v.Name, Driver: v.Driver, DriverOpts: v.DriverOpts, Labels: labels}
		if err := s.Engine.JSON(ctx, "POST", "/volumes/create", nil, body, nil); err != nil {
			return err
		}
		s.event(id, "Created")
	}
	return nil
}

// scale is how many containers a service runs.
func scale(svc types.ServiceConfig) int {
	if svc.Scale != nil {
		return *svc.Scale
	}
	if svc.Deploy != nil && svc.Deploy.Replicas != nil {
		return *svc.Deploy.Replicas
	}
	return 1
}

// order is the project's services, each after what it depends on.
func order(p *types.Project, names []string) []string {
	var out []string
	seen := map[string]bool{}
	var visit func(string)
	visit = func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		svc, ok := p.Services[name]
		if !ok {
			return
		}
		for _, dep := range sortedKeys(svc.DependsOn) {
			visit(dep)
		}
		out = append(out, name)
	}
	for _, name := range names {
		visit(name)
	}
	return out
}

// replicas are a service's observed containers, by number.
func replicas(observed []Container, service string) []Container {
	var have []Container
	for _, c := range observed {
		if c.Service() == service && c.Labels[OneoffLabel] != "True" {
			have = append(have, c)
		}
	}
	slices.SortFunc(have, func(a, b Container) int {
		x, _ := strconv.Atoi(a.Number())
		y, _ := strconv.Atoi(b.Number())
		return x - y
	})
	return have
}

// recreates says whether up replaces c: as docker compose's strategies,
// the services named (all, when none is) are recreated when changed, or
// always with --force-recreate or -V; the services they depend on when
// changed, or always with --always-recreate-deps; none with --no-recreate.
func recreates(c Container, hash, image string, o UpOptions) bool {
	if o.NoRecreate {
		return false
	}
	named := len(o.Services) == 0 || slices.Contains(o.Services, c.Service())
	if named && (o.ForceRecreate || o.RenewAnonVolumes) || !named && o.AlwaysRecreateDeps {
		return true
	}
	return c.Labels[ConfigHashLabel] != hash || image != "" && c.Labels[ImageDigestLabel] != image
}

// runningEvents shows Running for each running container up leaves as it
// is, before it changes anything, as docker compose does.
func (s *Service) runningEvents(p *types.Project, observed []Container, images map[string]string, o UpOptions) error {
	for _, name := range p.ServiceNames() {
		svc := p.Services[name]
		hash, err := ServiceHash(svc)
		if err != nil {
			return err
		}
		for i, c := range replicas(observed, name) {
			if c.State == "running" && i < scale(svc) && !recreates(c, hash, images[ImageName(svc, p.Name)], o) {
				s.event("Container "+c.Name(), "Running")
			}
		}
	}
	return nil
}

// ensureServices creates (or recreates) every service's containers, in
// dependency order, and then starts them in that order, each service once
// what it depends on is as its depends_on asks.
func (s *Service) ensureServices(ctx context.Context, p *types.Project, observed []Container, images map[string]string, o UpOptions) error {
	names := p.ServiceNames()
	if len(o.Services) > 0 {
		names = o.Services
	}
	type pending struct{ id, name string }
	starts := map[string][]pending{}
	// current are each service's containers once created: what a
	// dependency's condition is checked on.
	current := map[string][]Container{}
	known := func(name, id, cname string) {
		current[name] = append(current[name], Container{ID: id, Names: []string{"/" + cname},
			Labels: map[string]string{ServiceLabel: name}})
	}
	services := order(p, names)
	for _, name := range services {
		svc := p.Services[name]
		hash, err := ServiceHash(svc)
		if err != nil {
			return err
		}
		want := scale(svc)
		have := replicas(observed, name)
		for i, c := range have {
			if i >= want {
				if err := s.removeContainer(ctx, c, o.Timeout, true); err != nil {
					return err
				}
				continue
			}
			id := "Container " + c.Name()
			if recreates(c, hash, images[ImageName(svc, p.Name)], o) {
				s.event(id, "Recreate")
				newID, err := s.recreate(ctx, p, svc, c, images, o.Timeout, !o.RenewAnonVolumes)
				if err != nil {
					return err
				}
				s.event(id, "Recreated")
				starts[name] = append(starts[name], pending{newID, c.Name()})
				known(name, newID, c.Name())
				continue
			}
			known(name, c.ID, c.Name())
			if c.State == "running" {
				continue
			}
			starts[name] = append(starts[name], pending{c.ID, c.Name()})
		}
		for n := len(have) + 1; n <= want; n++ {
			cid, err := s.createContainer(ctx, p, svc, n, images, true)
			if err != nil {
				return err
			}
			starts[name] = append(starts[name], pending{cid, ContainerName(p.Name, svc, n)})
			known(name, cid, ContainerName(p.Name, svc, n))
		}
	}
	if o.NoStart {
		return nil
	}
	waited := map[string]bool{}
	for _, name := range services {
		if err := s.waitDependencies(ctx, p, p.Services[name], current, waited); err != nil {
			return err
		}
		for _, c := range starts[name] {
			if err := s.startContainer(ctx, c.id, c.name); err != nil {
				return err
			}
		}
	}
	return nil
}

// removeImages is down --rmi, as docker compose chooses the images: with
// all, the images services name; the project's labelled images of its
// services; the images compose names for services without an image:; and
// then the project's dangling images.
func (s *Service) removeImages(ctx context.Context, p *types.Project, all, orphans bool) error {
	exists := func(name string) bool {
		var img json.RawMessage
		return s.Engine.GetJSON(ctx, "/images/"+name+"/json", nil, &img) == nil
	}
	var names []string
	if all {
		for _, name := range p.ServiceNames() {
			if image := p.Services[name].Image; image != "" && exists(image) {
				names = append(names, image)
			}
		}
	}
	type summary struct {
		ID       string `json:"Id"`
		RepoTags []string
		Labels   map[string]string
	}
	list := func(dangling bool) ([]summary, error) {
		data, _ := json.Marshal(map[string]map[string]bool{"dangling": {strconv.FormatBool(dangling): true},
			"label": {projectFilter(p.Name): true}})
		var out []summary
		err := s.Engine.GetJSON(ctx, "/images/json", url.Values{"filters": {string(data)}}, &out)
		return out, err
	}
	labelled, err := list(false)
	if err != nil {
		return err
	}
	for _, img := range labelled {
		if len(img.RepoTags) == 0 {
			continue
		}
		if _, ok := p.Services[img.Labels[ServiceLabel]]; ok || orphans {
			names = append(names, img.RepoTags[0])
		}
	}
	for _, name := range p.ServiceNames() {
		if svc := p.Services[name]; svc.Image == "" {
			if image := ImageName(svc, p.Name); exists(image) {
				names = append(names, image)
			}
		}
	}
	var unique []string
	for _, n := range names {
		if ref, err := reference.ParseNormalizedNamed(n); err == nil {
			n = reference.FamiliarString(reference.TagNameOnly(ref))
		}
		if !slices.Contains(unique, n) {
			unique = append(unique, n)
		}
	}
	slices.Sort(unique)
	for _, image := range unique {
		id := "Image " + image
		s.event(id, "Removing")
		err := s.Engine.JSON(ctx, "DELETE", "/images/"+image, url.Values{"noprune": {"1"}}, nil, nil)
		switch {
		case err == nil:
			s.event(id, "Removed")
		case notFound(err):
			s.event(id, "Not Found")
		case conflict(err):
			s.event(id, "Resource is still in use")
		default:
			return err
		}
	}
	dangling, err := list(true)
	if err != nil {
		return err
	}
	for _, img := range dangling {
		_ = s.Engine.JSON(ctx, "DELETE", "/images/"+img.ID, nil, nil, nil)
	}
	return nil
}

// Start is compose start: the stopped containers of the project's
// services, in dependency order, each service once what it depends on is
// ready. A project without any container has none to start.
func (s *Service) Start(ctx context.Context, p *types.Project) error {
	all, err := s.list(ctx, p.Name, true, false)
	if err != nil {
		return err
	}
	var list []Container
	for _, c := range all {
		if c.Labels[OneoffLabel] != "True" {
			list = append(list, c)
		}
	}
	if len(list) == 0 {
		for _, name := range order(p, p.ServiceNames()) {
			if scale(p.Services[name]) > 0 {
				return fmt.Errorf("service %q has no container to start", name)
			}
		}
	}
	return s.startIn(ctx, p, p.ServiceNames(), list)
}

// StartCreated starts the project's created containers of services, in
// dependency order, each service once what it depends on is ready.
func (s *Service) StartCreated(ctx context.Context, p *types.Project, services []string) error {
	list, err := s.list(ctx, p.Name, true, true)
	if err != nil {
		return err
	}
	return s.startIn(ctx, p, services, list)
}

func (s *Service) startIn(ctx context.Context, p *types.Project, services []string, list []Container) error {
	current := map[string][]Container{}
	for _, c := range list {
		current[c.Service()] = append(current[c.Service()], c)
	}
	waited := map[string]bool{}
	for _, name := range order(p, services) {
		var mine []Container
		for _, c := range list {
			if c.Service() == name && c.State != "running" {
				mine = append(mine, c)
			}
		}
		if err := s.waitDependencies(ctx, p, p.Services[name], current, waited); err != nil {
			return err
		}
		for _, c := range mine {
			if err := s.startContainer(ctx, c.ID, c.Name()); err != nil {
				return err
			}
		}
	}
	return nil
}

// recreate replaces old as docker compose does: the new container is
// created under a temporary name (<old id>_<name>), the old one stopped and
// removed, and the new one renamed.
func (s *Service) recreate(ctx context.Context, p *types.Project, svc types.ServiceConfig, old Container,
	images map[string]string, timeout *int, inherit bool) (string, error) {
	n, _ := strconv.Atoi(old.Number())
	name := old.Name()
	var inherited []mountOption
	if inherit {
		var err error
		if inherited, err = s.inherited(ctx, p, svc, old); err != nil {
			return "", err
		}
	}
	// docker compose labels the replacement with what it replaces only
	// when it inherits from it (not with -V).
	var labels map[string]string
	if inherit {
		labels = map[string]string{ReplaceLabel: strings.TrimPrefix(name, p.Name+Separator)}
	}
	body, err := createBody(p, svc, createOptions{number: n, imageID: images[ImageName(svc, p.Name)], aliases: true,
		labels: labels, inherit: inherited})
	if err != nil {
		return "", err
	}
	short := old.ID
	if len(short) > 12 {
		short = short[:12]
	}
	var resp struct {
		ID string `json:"Id"`
	}
	if err := s.Engine.JSON(ctx, "POST", "/containers/create", url.Values{"name": {short + "_" + name}}, body, &resp); err != nil {
		return "", err
	}
	if err := s.stopContainer(ctx, old.ID, timeout); err != nil && !notFound(err) {
		return "", err
	}
	if err := s.deleteContainer(ctx, old.ID, false); err != nil && !notFound(err) {
		return "", err
	}
	if err := s.Engine.JSON(ctx, "POST", "/containers/"+resp.ID+"/rename", url.Values{"name": {name}}, nil, nil); err != nil {
		return "", err
	}
	var inspect json.RawMessage
	if err := s.Engine.GetJSON(ctx, "/containers/"+resp.ID+"/json", nil, &inspect); err != nil {
		return "", err
	}
	return resp.ID, nil
}

// inherited are the anonymous volumes the replacement of old takes over,
// as docker compose's recreate does: each of old's mounts (not a tmpfs) at
// a path its image declares a VOLUME for, or where the service mounts an
// anonymous volume, the same volume (or source) at the same path. The old
// container is removed without its volumes, so their data stays.
func (s *Service) inherited(ctx context.Context, p *types.Project, svc types.ServiceConfig, old Container) ([]mountOption, error) {
	// An engine whose container list carries no mounts (Micropod engines
	// before 0.15) would make docker compose drop the anonymous volumes'
	// data on every recreate. Where there can be anonymous volumes (the
	// service mounts one, or its image declares a VOLUME), Micropod's
	// compose reads the mounts from the container's inspection instead.
	if len(old.Mounts) == 0 && (s.imageVolumes[ImageName(svc, p.Name)] ||
		slices.ContainsFunc(svc.Volumes, func(v types.ServiceVolumeConfig) bool {
			return v.Type == types.VolumeTypeVolume && v.Source == ""
		})) {
		var inspect struct{ Mounts json.RawMessage }
		if err := s.Engine.GetJSON(ctx, "/containers/"+old.ID+"/json", nil, &inspect); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(inspect.Mounts, &old.Mounts); err != nil {
			return nil, err
		}
	}
	byTarget := map[string]mountOption{}
	for _, m := range old.Mounts {
		if m.Type == "tmpfs" {
			continue
		}
		source := m.Source
		if m.Type == "volume" {
			source = m.Name
		}
		// docker compose inspects the service's image for each mount.
		var img struct {
			Config *struct {
				Volumes map[string]json.RawMessage
			}
		}
		if err := s.Engine.GetJSON(ctx, "/images/"+ImageName(svc, p.Name)+"/json", nil, &img); err != nil {
			return nil, err
		}
		keep := false
		if img.Config != nil {
			_, keep = img.Config.Volumes[m.Destination]
		}
		for _, v := range svc.Volumes {
			if v.Target == m.Destination && v.Source == "" {
				keep = true
			}
		}
		if keep {
			byTarget[m.Destination] = mountOption{Type: m.Type, Source: source, Target: m.Destination, ReadOnly: !m.RW}
		}
	}
	var out []mountOption
	for _, target := range sortedKeys(byTarget) {
		out = append(out, byTarget[target])
	}
	return out, nil
}

func (s *Service) createContainer(ctx context.Context, p *types.Project, svc types.ServiceConfig, number int,
	images map[string]string, events bool) (string, error) {
	name := ContainerName(p.Name, svc, number)
	id := "Container " + name
	if events {
		s.event(id, "Creating")
	}
	body, err := createBody(p, svc, createOptions{number: number, imageID: images[ImageName(svc, p.Name)], aliases: true})
	if err != nil {
		return "", err
	}
	var resp struct {
		ID string `json:"Id"`
	}
	if err := s.Engine.JSON(ctx, "POST", "/containers/create", url.Values{"name": {name}}, body, &resp); err != nil {
		s.event(id, err.Error())
		return "", err
	}
	var inspect json.RawMessage
	if err := s.Engine.GetJSON(ctx, "/containers/"+resp.ID+"/json", nil, &inspect); err != nil {
		return "", err
	}
	if events {
		s.event(id, "Created")
	}
	return resp.ID, nil
}

func (s *Service) startContainer(ctx context.Context, id, name string) error {
	ev := "Container " + name
	s.event(ev, "Starting")
	if err := s.Engine.JSON(ctx, "POST", "/containers/"+id+"/start", nil, nil, nil); err != nil {
		return err
	}
	s.event(ev, "Started")
	return nil
}

func (s *Service) stopContainer(ctx context.Context, id string, timeout *int) error {
	q := url.Values{}
	if timeout != nil {
		q.Set("t", strconv.Itoa(*timeout))
	}
	return s.Engine.JSON(ctx, "POST", "/containers/"+id+"/stop", q, nil, nil)
}

func (s *Service) deleteContainer(ctx context.Context, id string, volumes bool) error {
	q := url.Values{"force": {"1"}}
	if volumes {
		q.Set("v", "1")
	}
	return s.Engine.JSON(ctx, "DELETE", "/containers/"+id, q, nil, nil)
}

func (s *Service) removeContainer(ctx context.Context, c Container, timeout *int, stop bool) error {
	id := "Container " + c.Name()
	if stop && c.State == "running" {
		s.event(id, "Stopping")
		if err := s.stopContainer(ctx, c.ID, timeout); err != nil {
			return err
		}
		s.event(id, "Stopped")
	}
	s.event(id, "Removing")
	if err := s.deleteContainer(ctx, c.ID, false); err != nil && !notFound(err) {
		return err
	}
	s.event(id, "Removed")
	return nil
}

// waitDependencies waits until each service svc depends on is as its
// condition asks (healthy, or completed successfully), as docker compose's
// plan does: one wait per dependency and condition in an up (waited), even
// for a service with nothing to start.
func (s *Service) waitDependencies(ctx context.Context, p *types.Project, svc types.ServiceConfig, current map[string][]Container, waited map[string]bool) error {
	var waits []wait
	for _, dep := range sortedKeys(svc.DependsOn) {
		d := svc.DependsOn[dep]
		if !shouldWait(p, dep, d.Condition) || waited[dep+":"+d.Condition] {
			continue
		}
		waited[dep+":"+d.Condition] = true
		waits = append(waits, wait{dep: dep, cond: d.Condition, required: d.Required, list: current[dep]})
	}
	return s.waitAll(ctx, svc.Name, waits)
}

// runningOrHealthy is the condition up --wait waits for: healthy where a
// healthcheck is defined, running where none is.
const runningOrHealthy = "running_or_healthy"

// wait is a wait for a service's containers (list) to meet a condition.
type wait struct {
	dep, cond string
	required  bool
	list      []Container
}

// shouldWait is docker compose's gate: a condition other than started, on
// a service the project has (not one it leaves out) with replicas.
func shouldWait(p *types.Project, dep, cond string) bool {
	if cond == "" || cond == types.ServiceConditionStarted {
		return false
	}
	svc, ok := p.Services[dep]
	return ok && scale(svc) > 0
}

// waitAll is docker compose's waitDependencies: Waiting for every wait
// first, then each checked every half second until its condition is met
// (Healthy, or Exited); the first failure ends them all. As in compose, a
// healthy or completed condition is checked at once, running_or_healthy only
// after the first half second (a container that exits at once does not
// pass). The waits are checked in turn, not at once: what is shown does not
// depend on which check ends first. A wait on a service without containers
// fails for dependant (or, when not required, warns).
func (s *Service) waitAll(ctx context.Context, dependant string, waits []wait) error {
	var pending []wait
	for _, w := range waits {
		for _, c := range w.list {
			s.event("Container "+c.Name(), "Waiting")
		}
		if len(w.list) == 0 {
			if w.required {
				return fmt.Errorf("%s is missing dependency %s", dependant, w.dep)
			}
			s.warn("%s is missing dependency %s", dependant, w.dep)
			continue
		}
		pending = append(pending, w)
	}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for first := true; len(pending) > 0; first = false {
		if !first {
			select {
			case <-ticker.C:
			case <-ctx.Done():
			}
		}
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return errors.New("timeout waiting for dependencies")
			}
			return err
		}
		var still []wait
		for _, w := range pending {
			onEntry := w.cond == types.ServiceConditionHealthy || w.cond == types.ServiceConditionCompletedSuccessfully
			if first && !onEntry {
				still = append(still, w)
				continue
			}
			done, err := s.check(ctx, w.dep, w.list, w.cond)
			if err != nil {
				return err
			}
			if !done {
				still = append(still, w)
				continue
			}
			text := "Healthy"
			if w.cond == types.ServiceConditionCompletedSuccessfully {
				text = "Exited"
			}
			for _, c := range w.list {
				s.event("Container "+c.Name(), text)
			}
		}
		pending = still
	}
	return nil
}

func (s *Service) check(ctx context.Context, dep string, list []Container, cond string) (bool, error) {
	pending := false
	for _, c := range list {
		var inspect struct {
			Name  string
			State struct {
				Status   string
				ExitCode int
				Health   *struct{ Status string }
			}
			Config struct {
				Healthcheck *struct{ Test []string }
			}
		}
		if err := s.Engine.GetJSON(ctx, "/containers/"+c.ID+"/json", nil, &inspect); err != nil {
			return false, err
		}
		name := strings.TrimPrefix(inspect.Name, "/")
		st := inspect.State
		if cond == types.ServiceConditionCompletedSuccessfully {
			if st.Status != "exited" {
				pending = true
				continue
			}
			if st.ExitCode != 0 {
				return false, fmt.Errorf("service %q didn't complete successfully: exit %d", dep, st.ExitCode)
			}
			continue
		}
		if st.Status == "exited" {
			err := fmt.Errorf("container %s exited (%d)", name, st.ExitCode)
			if cond == types.ServiceConditionHealthy {
				return false, fmt.Errorf("dependency failed to start: %w", err)
			}
			return false, err
		}
		hc := inspect.Config.Healthcheck
		if (hc == nil || len(hc.Test) > 0 && hc.Test[0] == "NONE") && cond == runningOrHealthy {
			if st.Status != "running" {
				pending = true
			}
			continue
		}
		var err error
		switch {
		case st.Health == nil:
			err = fmt.Errorf("container %s has no healthcheck configured", name)
		case st.Health.Status == "healthy":
		case st.Health.Status == "unhealthy":
			err = fmt.Errorf("container %s is unhealthy", name)
		case st.Health.Status == "starting":
			pending = true
		default:
			err = fmt.Errorf("container %s had unexpected health status %q", name, st.Health.Status)
		}
		if err != nil {
			if cond == types.ServiceConditionHealthy {
				return false, fmt.Errorf("dependency failed to start: %w", err)
			}
			return false, err
		}
	}
	return !pending, nil
}

// Wait is up --wait: every service of names healthy (or running, without a
// healthcheck), and one that another depends on to complete, completed;
// within timeout when it is not 0.
func (s *Service) Wait(ctx context.Context, p *types.Project, names []string, timeout time.Duration) error {
	all, err := s.list(ctx, p.Name, true, true)
	if err != nil {
		return err
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var waits []wait
	for _, name := range names {
		cond := runningOrHealthy
		for _, other := range p.Services {
			if d, ok := other.DependsOn[name]; ok && d.Condition == types.ServiceConditionCompletedSuccessfully {
				cond = types.ServiceConditionCompletedSuccessfully
			}
		}
		if !shouldWait(p, name, cond) {
			continue
		}
		var mine []Container
		for _, c := range all {
			if c.Service() == name {
				mine = append(mine, c)
			}
		}
		waits = append(waits, wait{dep: name, cond: cond, required: true, list: mine})
	}
	if err := s.waitAll(ctx, p.Name, waits); err != nil {
		if timeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("application not healthy after %s", timeout)
		}
		return err
	}
	return nil
}

// DownOptions are down's.
type DownOptions struct {
	RemoveOrphans bool
	Volumes       bool
	Timeout       *int
	// Images is --rmi: "all" (every service's image) or "local" (the
	// images compose names, of services without an image:).
	Images string
	// Services are down's arguments: those services (and what depends on
	// them in the project) go down, not the whole project.
	Services []string
}

// Down stops and removes the project's containers, then its networks (and
// with Volumes its volumes). p may hold only a name (no compose file).
func (s *Service) Down(ctx context.Context, p *types.Project, o DownOptions) error {
	// With --remove-orphans the one-offs go down too, running ones
	// included, as in docker compose.
	list, err := s.list(ctx, p.Name, true, !o.RemoveOrphans)
	if err != nil {
		return err
	}
	known := len(p.Services) > 0
	// The services that go down: all the project's, or those named that
	// it has (a name it lacks is an error with a compose file, skipped
	// without one), with what depends on them.
	down := map[string]bool{}
	if len(o.Services) == 0 {
		for name := range p.Services {
			down[name] = true
		}
	} else {
		for _, name := range o.Services {
			if _, ok := p.Services[name]; ok {
				down[name] = true
			} else if known {
				return fmt.Errorf("no such service: %s", name)
			}
		}
		if len(down) == 0 && known {
			return nil
		}
		for grew := true; grew; {
			grew = false
			for name, svc := range p.Services {
				for dep := range svc.DependsOn {
					if down[dep] && !down[name] {
						down[name], grew = true, true
					}
				}
			}
		}
	}
	var remove []Container
	for _, c := range list {
		switch {
		case !known && len(o.Services) == 0:
		case !known:
			if !slices.Contains(o.Services, c.Service()) {
				continue
			}
		case down[c.Service()]:
		case o.RemoveOrphans && orphaned(p, c):
		default:
			continue
		}
		remove = append(remove, c)
	}
	// Dependents first: the reverse of the start order.
	rank := map[string]int{}
	for i, name := range order(p, p.ServiceNames()) {
		rank[name] = i
	}
	slices.SortStableFunc(remove, func(a, b Container) int { return rank[b.Service()] - rank[a.Service()] })
	for _, c := range remove {
		id := "Container " + c.Name()
		s.event(id, "Stopping")
		if err := s.stopContainer(ctx, c.ID, o.Timeout); err != nil && !notFound(err) {
			return err
		}
		s.event(id, "Stopped")
		s.event(id, "Removing")
		if err := s.deleteContainer(ctx, c.ID, o.Volumes); err != nil && !notFound(err) {
			return err
		}
		s.event(id, "Removed")
	}
	hooks := []string{"com.docker.compose.hook=pre_start", projectFilter(p.Name)}
	if len(o.Services) == 1 {
		hooks = append(hooks, ServiceLabel+"="+o.Services[0])
	}
	if _, err := containers(ctx, s.Engine, true, hooks...); err != nil {
		return err
	}
	var relay []networkSummary
	if err := s.Engine.GetJSON(ctx, "/networks", labelFilter(false, projectFilter(p.Name), "com.docker.compose.relay-network"), &relay); err != nil {
		return err
	}
	keys := sortedKeys(p.Networks)
	if !known {
		var nets []networkSummary
		if err := s.Engine.GetJSON(ctx, "/networks", labelFilter(false, projectFilter(p.Name)), &nets); err != nil {
			return err
		}
		keys = nil
		for _, n := range nets {
			keys = append(keys, n.Labels[NetworkLabel])
		}
		sort.Strings(keys)
	}
	for _, key := range keys {
		if n, ok := p.Networks[key]; ok && bool(n.External) {
			continue
		}
		var nets []networkSummary
		if err := s.Engine.GetJSON(ctx, "/networks", labelFilter(false, NetworkLabel+"="+key, projectFilter(p.Name)), &nets); err != nil {
			return err
		}
		if len(nets) == 0 {
			continue
		}
		// As docker compose's removeNetwork: a network a container is
		// still attached to (a one-off down leaves) stays.
		name := nets[0].Name
		if n, ok := p.Networks[key]; ok && known && n.Name != "" {
			name = n.Name
		}
		id := "Network " + name
		s.event(id, "Removing")
		found := 0
		for _, n := range nets {
			if n.Name != name {
				continue
			}
			var got networkSummary
			if err := s.Engine.GetJSON(ctx, "/networks/"+n.ID, nil, &got); err != nil {
				if notFound(err) {
					s.event(id, "No resource found to remove")
					found = -1
					break
				}
				return err
			}
			found++
			if len(got.Containers) > 0 {
				s.event(id, "Resource is still in use")
				continue
			}
			if err := s.Engine.JSON(ctx, "DELETE", "/networks/"+n.ID, nil, nil, nil); err != nil {
				if notFound(err) {
					continue
				}
				s.event(id, err.Error())
				return fmt.Errorf("failed to remove network %s: %w", name, err)
			}
			s.event(id, "Removed")
		}
		if found == 0 {
			s.event(id, "No resource found to remove")
		}
	}
	// The volumes down -v removes: the project's (by the names its file
	// gives them, with services named those no other service uses), or
	// without a file those labelled for the project. Each is removed only
	// when it is labelled as this project's, as docker compose does.
	var volumes []string
	if known {
		if o.Volumes {
			for _, key := range sortedKeys(p.Volumes) {
				v := p.Volumes[key]
				if bool(v.External) || len(o.Services) > 0 && usedByOthers(p, key, down) {
					continue
				}
				volumes = append(volumes, v.Name)
			}
		}
	} else {
		var vols struct{ Volumes []volumeSummary }
		if err := s.Engine.GetJSON(ctx, "/volumes", labelFilter(false, projectFilter(p.Name)), &vols); err != nil {
			return err
		}
		for _, v := range vols.Volumes {
			volumes = append(volumes, v.Name)
		}
		sort.Strings(volumes)
		if len(remove) == 0 && len(keys) == 0 && (!o.Volumes || len(volumes) == 0) {
			s.warn("Warning: No resource found to remove for project %q.", p.Name)
		}
		if !o.Volumes {
			volumes = nil
		}
	}
	for _, name := range volumes {
		if err := s.removeVolume(ctx, name, p.Name); err != nil {
			return err
		}
	}
	if o.Images != "" {
		images := p
		if len(o.Services) > 0 && known {
			if images, err = p.WithSelectedServices(o.Services, types.IncludeDependents); err != nil {
				return err
			}
		}
		return s.removeImages(ctx, images, o.Images == "all", o.RemoveOrphans)
	}
	return nil
}

// Lifecycle runs action (stop, start, restart, kill, pause, unpause) on the
// project's containers of services (all when empty), with the listing and
// order docker compose uses for each: stop and kill dependents first.
// LifecycleOptions are restart's --no-deps and kill's --remove-orphans.
type LifecycleOptions struct {
	NoDeps, RemoveOrphans bool
}

func (s *Service) Lifecycle(ctx context.Context, p *types.Project, services []string, action string, q url.Values, o LifecycleOptions) error {
	var list []Container
	var err error
	switch action {
	case "start":
		list, err = s.list(ctx, p.Name, true, false)
	case "stop", "restart":
		list, err = s.list(ctx, p.Name, true, true)
	case "kill":
		list, err = s.list(ctx, p.Name, false, false, services...)
	default: // pause, unpause
		list, err = s.list(ctx, p.Name, false, true, services...)
	}
	if err != nil {
		return err
	}
	if action == "restart" {
		return s.restart(ctx, p, services, list, q, o.NoDeps)
	}
	// kill, as docker compose's: the project's services' containers (one-offs
	// of them included), orphans too only with --remove-orphans; with
	// nothing to kill, it says so.
	if action == "kill" {
		known := len(p.Services) > 0
		if known && !o.RemoveOrphans {
			list = slices.DeleteFunc(list, func(c Container) bool { _, ok := p.Services[c.Service()]; return !ok })
		}
		if len(list) == 0 {
			fmt.Fprintln(s.Info, "No container to kill")
			return nil
		}
	}
	rank := map[string]int{}
	for i, name := range order(p, p.ServiceNames()) {
		rank[name] = i
	}
	reverse := action == "stop" || action == "kill"
	slices.SortStableFunc(list, func(a, b Container) int {
		if reverse {
			return rank[b.Service()] - rank[a.Service()]
		}
		return rank[a.Service()] - rank[b.Service()]
	})
	verbs := map[string][2]string{
		"stop": {"Stopping", "Stopped"}, "start": {"Starting", "Started"}, "restart": {"Restarting", "Started"},
		"kill": {"Killing", "Killed"}, "pause": {"", "Paused"}, "unpause": {"", "Unpaused"},
	}
	for _, c := range list {
		if len(services) > 0 && !slices.Contains(services, c.Service()) {
			continue
		}
		switch action {
		case "start":
			if c.State == "running" || c.Labels[OneoffLabel] == "True" {
				continue
			}
		case "unpause":
			if c.State != "paused" {
				continue
			}
		}
		id := "Container " + c.Name()
		if v := verbs[action][0]; v != "" {
			s.event(id, v)
		}
		if err := s.Engine.JSON(ctx, "POST", "/containers/"+c.ID+"/"+action, q, nil, nil); err != nil {
			return err
		}
		s.event(id, verbs[action][1])
	}
	return nil
}

// restart is docker compose's: the services (all, or those named and,
// unless noDeps, what depends on them with restart: true), in dependency
// order, each once what it depends on with restart: true meets its
// condition again. Without a compose file the services and their
// depends_on are the containers' labels.
func (s *Service) restart(ctx context.Context, p *types.Project, services []string, list []Container, q url.Values, noDeps bool) error {
	if len(p.Services) == 0 {
		p = fromLabels(p.Name, list)
	}
	var err error
	if noDeps && len(services) > 0 {
		if p, err = p.WithSelectedServices(services, types.IgnoreDependencies); err != nil {
			return err
		}
	}
	if p, err = p.WithServicesTransform(func(_ string, svc types.ServiceConfig) (types.ServiceConfig, error) {
		for name, d := range svc.DependsOn {
			if !d.Restart {
				delete(svc.DependsOn, name)
			}
		}
		return svc, nil
	}); err != nil {
		return err
	}
	if len(services) > 0 {
		if p, err = p.WithSelectedServices(services, types.IncludeDependents); err != nil {
			return err
		}
	}
	current := map[string][]Container{}
	for _, c := range list {
		current[c.Service()] = append(current[c.Service()], c)
	}
	for _, name := range order(p, p.ServiceNames()) {
		svc := p.Services[name]
		var waits []wait
		for _, dep := range sortedKeys(svc.DependsOn) {
			if d := svc.DependsOn[dep]; shouldWait(p, dep, d.Condition) {
				waits = append(waits, wait{dep: dep, cond: d.Condition, required: d.Required, list: current[dep]})
			}
		}
		if err := s.waitAll(ctx, name, waits); err != nil {
			return err
		}
		for _, c := range current[name] {
			id := "Container " + c.Name()
			s.event(id, "Restarting")
			if err := s.Engine.JSON(ctx, "POST", "/containers/"+c.ID+"/restart", q, nil, nil); err != nil {
				return err
			}
			s.event(id, "Started")
		}
	}
	return nil
}

// fromLabels is the project its containers' labels describe (no compose
// file): each service with the depends_on its label records.
func fromLabels(name string, list []Container) *types.Project {
	p := &types.Project{Name: name, Services: types.Services{}}
	for _, c := range list {
		service := c.Service()
		if _, ok := p.Services[service]; ok || service == "" {
			continue
		}
		deps := types.DependsOnConfig{}
		for _, entry := range strings.Split(c.Labels[DependenciesLabel], ",") {
			parts := strings.Split(entry, ":")
			if len(parts) < 2 || parts[0] == "" {
				continue
			}
			restart := len(parts) > 2 && parts[2] == "true"
			deps[parts[0]] = types.ServiceDependency{Condition: parts[1], Restart: restart, Required: true}
		}
		svc := types.ServiceConfig{Name: service}
		svc.DependsOn = deps
		p.Services[service] = svc
	}
	return p
}

// Removal are the project's containers rm would remove: its stopped ones
// (and running ones too, with stop), as each one's inspection says.
func (s *Service) Removal(ctx context.Context, project string, services []string, stop bool) ([]Container, error) {
	list, err := s.list(ctx, project, true, true, services...)
	if err != nil {
		return nil, err
	}
	var gone []Container
	for _, c := range list {
		var inspect struct{ State struct{ Status string } }
		if err := s.Engine.GetJSON(ctx, "/containers/"+c.ID+"/json", nil, &inspect); err != nil {
			return nil, err
		}
		c.State = inspect.State.Status
		if c.State == "running" && !stop {
			continue
		}
		gone = append(gone, c)
	}
	return gone, nil
}

// Remove removes containers (from Removal), stopping a running one; force
// as rm -f asks the engine.
func (s *Service) Remove(ctx context.Context, gone []Container, volumes, force bool, timeout *int) error {
	for _, c := range gone {
		id := "Container " + c.Name()
		if c.State == "running" {
			s.event(id, "Stopping")
			if err := s.stopContainer(ctx, c.ID, timeout); err != nil {
				return err
			}
			s.event(id, "Stopped")
		}
		s.event(id, "Removing")
		q := url.Values{}
		if force {
			q.Set("force", "1")
		}
		if volumes {
			q.Set("v", "1")
		}
		if err := s.Engine.JSON(ctx, "DELETE", "/containers/"+c.ID, q, nil, nil); err != nil {
			return err
		}
		s.event(id, "Removed")
	}
	return nil
}

// Projects are the projects on the engine: name, status and config files.
type ProjectSummary struct {
	Name, Status, ConfigFiles string
}

// Projects lists the compose projects the engine's containers belong to.
func (s *Service) Projects(ctx context.Context, all bool) ([]ProjectSummary, error) {
	list, err := containers(ctx, s.Engine, all, ConfigHashLabel, ProjectLabel)
	if err != nil {
		return nil, err
	}
	states := map[string]map[string]int{}
	files := map[string]string{}
	var names []string
	for _, c := range list {
		name := c.Labels[ProjectLabel]
		if _, ok := states[name]; !ok {
			states[name] = map[string]int{}
			names = append(names, name)
		}
		states[name][c.State]++
		if f := c.Labels[ConfigFilesLabel]; f != "" {
			files[name] = f
		}
	}
	sort.Strings(names)
	var out []ProjectSummary
	for _, name := range names {
		var parts []string
		for _, st := range sortedKeys(states[name]) {
			parts = append(parts, fmt.Sprintf("%s(%d)", st, states[name][st]))
		}
		out = append(out, ProjectSummary{Name: name, Status: strings.Join(parts, ", "), ConfigFiles: files[name]})
	}
	return out, nil
}
