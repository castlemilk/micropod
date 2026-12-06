package compose

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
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
}

func (s *Service) event(id, text string) { s.Progress.Event(Event{ID: id, Text: text}) }

func (s *Service) warn(format string, args ...any) {
	if s.Warn != nil {
		s.Warn(format, args...)
	}
}

// UpOptions are up's and create's.
type UpOptions struct {
	Services      []string
	ForceRecreate bool
	NoRecreate    bool
	RemoveOrphans bool
	NoStart       bool
	Timeout       *int
	// Pull is the pull policy: "" (missing), "always", "never", "missing".
	Pull string
	// NetworksOnly makes the networks and volumes, and no container.
	NetworksOnly bool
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
	if err := s.orphans(ctx, p, observed, o.RemoveOrphans); err != nil {
		return err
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
		if policy != "" {
			pull = policy
		}
		var inspect struct {
			ID string `json:"Id"`
		}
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

func (s *Service) orphans(ctx context.Context, p *types.Project, observed []Container, remove bool) error {
	var orphans []Container
	for _, c := range observed {
		if _, ok := p.Services[c.Service()]; ok {
			continue
		}
		orphans = append(orphans, c)
	}
	if len(orphans) == 0 {
		return nil
	}
	if !remove {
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
			if got.Labels[ProjectLabel] != p.Name {
				s.warn("volume %q already exists but was not created by Docker Compose. Use `external: true` to use an existing volume", v.Name)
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

// ensureServices creates (or recreates) every service's containers, in
// dependency order, and then starts them in that order, each service once
// what it depends on is as its depends_on asks.
func (s *Service) ensureServices(ctx context.Context, p *types.Project, observed []Container, images map[string]string, o UpOptions) error {
	byService := map[string][]Container{}
	for _, c := range observed {
		if c.Labels[OneoffLabel] == "True" {
			continue
		}
		byService[c.Service()] = append(byService[c.Service()], c)
	}
	names := p.ServiceNames()
	if len(o.Services) > 0 {
		names = o.Services
	}
	type pending struct{ id, name string }
	starts := map[string][]pending{}
	services := order(p, names)
	for _, name := range services {
		svc := p.Services[name]
		hash, err := ServiceHash(svc)
		if err != nil {
			return err
		}
		want := scale(svc)
		have := byService[name]
		slices.SortFunc(have, func(a, b Container) int {
			x, _ := strconv.Atoi(a.Number())
			y, _ := strconv.Atoi(b.Number())
			return x - y
		})
		for i, c := range have {
			if i >= want {
				if err := s.removeContainer(ctx, c, o.Timeout, true); err != nil {
					return err
				}
				continue
			}
			id := "Container " + c.Name()
			image := images[ImageName(svc, p.Name)]
			changed := c.Labels[ConfigHashLabel] != hash || image != "" && c.Labels[ImageDigestLabel] != image
			if (changed || o.ForceRecreate) && !o.NoRecreate {
				s.event(id, "Recreate")
				newID, err := s.recreate(ctx, p, svc, c, images, o.Timeout)
				if err != nil {
					return err
				}
				s.event(id, "Recreated")
				starts[name] = append(starts[name], pending{newID, c.Name()})
				continue
			}
			if c.State == "running" {
				s.event(id, "Running")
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
		}
	}
	if o.NoStart {
		return nil
	}
	for _, name := range services {
		if len(starts[name]) == 0 {
			continue
		}
		if err := s.waitDependencies(ctx, p, p.Services[name]); err != nil {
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

// StartCreated starts the project's created containers of services, in
// dependency order, each service once what it depends on is ready.
func (s *Service) StartCreated(ctx context.Context, p *types.Project, services []string) error {
	list, err := s.list(ctx, p.Name, true, true)
	if err != nil {
		return err
	}
	for _, name := range order(p, services) {
		var mine []Container
		for _, c := range list {
			if c.Service() == name && c.State != "running" {
				mine = append(mine, c)
			}
		}
		if len(mine) == 0 {
			continue
		}
		if err := s.waitDependencies(ctx, p, p.Services[name]); err != nil {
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
	images map[string]string, timeout *int) (string, error) {
	n, _ := strconv.Atoi(old.Number())
	name := old.Name()
	body, err := createBody(p, svc, createOptions{number: n, imageID: images[ImageName(svc, p.Name)], aliases: true,
		labels: map[string]string{ReplaceLabel: strings.TrimPrefix(name, p.Name+Separator)}})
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
// condition asks: started (running), healthy, or completed successfully.
func (s *Service) waitDependencies(ctx context.Context, p *types.Project, svc types.ServiceConfig) error {
	for _, dep := range sortedKeys(svc.DependsOn) {
		cond := svc.DependsOn[dep].Condition
		if cond == "" || cond == types.ServiceConditionStarted {
			continue
		}
		if _, ok := p.Services[dep]; !ok {
			continue
		}
		list, err := containers(ctx, s.Engine, true, ProjectLabel+"="+p.Name, ServiceLabel+"="+dep, OneoffLabel+"=False")
		if err != nil {
			return err
		}
		for _, c := range list {
			id := "Container " + c.Name()
			s.event(id, "Waiting")
			if err := s.waitFor(ctx, c, cond); err != nil {
				return err
			}
			switch cond {
			case types.ServiceConditionHealthy:
				s.event(id, "Healthy")
			case types.ServiceConditionCompletedSuccessfully:
				s.event(id, "Exited")
			}
		}
	}
	return nil
}

func (s *Service) waitFor(ctx context.Context, c Container, cond string) error {
	for {
		var inspect struct {
			State struct {
				Status   string
				ExitCode int
				Health   *struct{ Status string }
			}
		}
		if err := s.Engine.GetJSON(ctx, "/containers/"+c.ID+"/json", nil, &inspect); err != nil {
			return err
		}
		st := inspect.State
		switch cond {
		case types.ServiceConditionHealthy:
			if st.Health == nil {
				return fmt.Errorf("container %s has no healthcheck configured", c.Name())
			}
			if st.Health.Status == "healthy" {
				return nil
			}
			if st.Health.Status == "unhealthy" {
				return fmt.Errorf("dependency failed to start: container %s is unhealthy", c.Name())
			}
			if st.Status == "exited" {
				return fmt.Errorf("dependency failed to start: container %s exited (%d)", c.Name(), st.ExitCode)
			}
		case types.ServiceConditionCompletedSuccessfully:
			if st.Status == "exited" {
				if st.ExitCode != 0 {
					return fmt.Errorf("service %q didn't complete successfully: exit %d", c.Service(), st.ExitCode)
				}
				return nil
			}
		default:
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// DownOptions are down's.
type DownOptions struct {
	RemoveOrphans bool
	Volumes       bool
	Timeout       *int
}

// Down stops and removes the project's containers, then its networks (and
// with Volumes its volumes). p may hold only a name (no compose file).
func (s *Service) Down(ctx context.Context, p *types.Project, o DownOptions) error {
	list, err := s.list(ctx, p.Name, true, true)
	if err != nil {
		return err
	}
	known := len(p.Services) > 0
	var remove []Container
	for _, c := range list {
		_, inProject := p.Services[c.Service()]
		if known && !inProject && !o.RemoveOrphans && !slices.Contains(p.DisabledServiceNames(), c.Service()) {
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
	if _, err := containers(ctx, s.Engine, true, "com.docker.compose.hook=pre_start", projectFilter(p.Name)); err != nil {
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
		for _, n := range nets {
			var got networkSummary
			if err := s.Engine.GetJSON(ctx, "/networks/"+n.ID, nil, &got); err != nil {
				if notFound(err) {
					continue
				}
				return err
			}
			id := "Network " + got.Name
			s.event(id, "Removing")
			if err := s.Engine.JSON(ctx, "DELETE", "/networks/"+n.ID, nil, nil, nil); err != nil && !notFound(err) {
				return err
			}
			s.event(id, "Removed")
		}
	}
	var vols struct{ Volumes []volumeSummary }
	if o.Volumes || !known {
		if err := s.Engine.GetJSON(ctx, "/volumes", labelFilter(false, projectFilter(p.Name)), &vols); err != nil {
			return err
		}
	}
	if !known && len(remove) == 0 && len(keys) == 0 && (!o.Volumes || len(vols.Volumes) == 0) {
		s.warn("Warning: No resource found to remove for project %q.", p.Name)
	}
	if o.Volumes {
		sort.Slice(vols.Volumes, func(i, j int) bool { return vols.Volumes[i].Name < vols.Volumes[j].Name })
		for _, v := range vols.Volumes {
			if key := v.Labels[VolumeLabel]; known {
				if def, ok := p.Volumes[key]; ok && bool(def.External) {
					continue
				}
			}
			id := "Volume " + v.Name
			s.event(id, "Removing")
			if err := s.Engine.JSON(ctx, "DELETE", "/volumes/"+v.Name, nil, nil, nil); err != nil && !notFound(err) {
				return err
			}
			s.event(id, "Removed")
		}
	}
	return nil
}

// Lifecycle runs action (stop, start, restart, kill, pause, unpause) on the
// project's containers of services (all when empty), with the listing and
// order docker compose uses for each: stop and kill dependents first.
func (s *Service) Lifecycle(ctx context.Context, p *types.Project, services []string, action string, q url.Values) error {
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
		case "stop":
			if c.State != "running" && c.State != "paused" && c.State != "restarting" {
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

// Remove removes containers (from Removal), stopping a running one.
func (s *Service) Remove(ctx context.Context, gone []Container, volumes bool, timeout *int) error {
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
		if err := s.deleteContainer(ctx, c.ID, volumes); err != nil {
			return err
		}
		s.event(id, "Removed")
	}
	return nil
}

// Containers are the project's containers for ps: running ones without
// one-offs, or with all every one, one-offs included.
func (s *Service) Containers(ctx context.Context, project string, all bool) ([]Container, error) {
	return s.list(ctx, project, all, !all)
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
