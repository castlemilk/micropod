package compose

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/compose-spec/compose-go/v2/types"
	"go.yaml.in/yaml/v4"
)

// ImageName is the image a service runs: its image:, or the one its build
// makes, <project>-<service>.
func ImageName(s types.ServiceConfig, project string) string {
	if s.Image != "" {
		return s.Image
	}
	return project + Separator + s.Name
}

// HookImages are the images a service's pre_start hooks run, besides its
// own.
func HookImages(s types.ServiceConfig, project string) []string {
	own := ImageName(s, project)
	var images []string
	for _, hook := range s.PreStart {
		if hook.Image != "" && hook.Image != own {
			images = append(images, hook.Image)
		}
	}
	return images
}

// ApplyPlatforms gives each service that builds the platform it runs on
// (DOCKER_DEFAULT_PLATFORM unless it names its own), and its build that
// platform when it builds for one (single, or none named).
func ApplyPlatforms(p *types.Project, single bool) error {
	def := p.Environment["DOCKER_DEFAULT_PLATFORM"]
	for name, s := range p.Services {
		if s.Build == nil {
			continue
		}
		if def != "" && s.Platform == "" {
			if len(s.Build.Platforms) > 0 && !slices.Contains(s.Build.Platforms, def) {
				return fmt.Errorf("service %q build.platforms does not support value set by DOCKER_DEFAULT_PLATFORM: %s", name, def)
			}
			s.Platform = def
		}
		if s.Platform != "" {
			if len(s.Build.Platforms) > 0 && !slices.Contains(s.Build.Platforms, s.Platform) {
				return fmt.Errorf("service %q build configuration does not support platform: %s", name, s.Platform)
			}
			if single || len(s.Build.Platforms) == 0 {
				s.Build.Platforms = []string{s.Platform}
			}
		}
		p.Services[name] = s
	}
	return nil
}

// FormatModel is a raw model (not interpolated) as config prints it.
func FormatModel(model map[string]any, format string) ([]byte, error) {
	switch format {
	case "json":
		return json.MarshalIndent(model, "", "  ")
	case "yaml":
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(model); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	return nil, fmt.Errorf("unsupported format %q", format)
}
