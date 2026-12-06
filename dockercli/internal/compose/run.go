package compose

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
)

// SlugLabel is a one-off container's random slug (its name's suffix).
const SlugLabel = "com.docker.compose.slug"

// RunOptions are a one-off run's.
type RunOptions struct {
	Name        string
	Remove      bool
	AttachStdin bool
	UseAliases  bool
	Labels      map[string]string
	NoDeps      bool
	// Pull is run's --pull, the policy for its image.
	Pull string
}

// Slug is a one-off container's random slug: 64 hex digits.
func Slug() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// StartDependencies brings up what service depends on (not the service),
// as run does before its one-off container.
// up carries run's options for its dependencies: --no-recreate,
// --remove-orphans, --pull.
func (s *Service) StartDependencies(ctx context.Context, p *types.Project, service string, noDeps bool, up UpOptions) error {
	svc := p.Services[service]
	var deps []string
	for _, name := range order(p, sortedKeys(svc.DependsOn)) {
		if name != service && !noDeps {
			deps = append(deps, name)
		}
	}
	up.Services, up.NetworksOnly = deps, len(deps) == 0
	if err := s.Up(ctx, p, up); err != nil || len(deps) == 0 {
		return err
	}
	// As docker compose's run, the containers are read again once its
	// dependencies are up.
	_, err := containers(ctx, s.Engine, true, ConfigHashLabel, projectFilter(p.Name))
	return err
}

// CreateOneOff creates service's one-off container (svc carries run's
// overrides), named <project>-<service>-run-<slug> unless o.Name says.
func (s *Service) CreateOneOff(ctx context.Context, p *types.Project, svc types.ServiceConfig, o RunOptions) (id, name string, err error) {
	images, err := s.ensureImages(ctx, p, o.Pull)
	if err != nil {
		return "", "", err
	}
	if _, err := containers(ctx, s.Engine, true, ConfigHashLabel, projectFilter(p.Name)); err != nil {
		return "", "", err
	}
	if _, err := s.list(ctx, p.Name, true, true); err != nil {
		return "", "", err
	}
	slug := Slug()
	name = o.Name
	if name == "" {
		name = strings.Join([]string{p.Name, svc.Name, "run", slug[:12]}, Separator)
	}
	labels := map[string]string{OneoffLabel: "True", SlugLabel: slug}
	for k, v := range o.Labels {
		labels[k] = v
	}
	svc.ContainerName = name
	body, err := createBody(p, svc, createOptions{imageID: images[ImageName(svc, p.Name)], autoRemove: o.Remove,
		attachStdin: o.AttachStdin, aliases: o.UseAliases, labels: labels})
	if err != nil {
		return "", "", err
	}
	ev := "Container " + name
	s.event(ev, "Creating")
	var resp struct {
		ID string `json:"Id"`
	}
	if err := s.Engine.JSON(ctx, "POST", "/containers/create", url.Values{"name": {name}}, body, &resp); err != nil {
		return "", "", err
	}
	var inspect json.RawMessage
	if err := s.Engine.GetJSON(ctx, "/containers/"+resp.ID+"/json", nil, &inspect); err != nil {
		return "", "", err
	}
	s.event(ev, "Created")
	return resp.ID, name, nil
}
