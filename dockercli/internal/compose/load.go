// Package compose is `docker compose` on the Micropod engine: Compose files
// loaded by compose-go (the Compose specification's reference loader, the
// one docker compose uses), and Micropod's own orchestration of them over
// the Engine API, with docker compose's labels so that each tool sees and
// manages what the other made.
package compose

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
)

// Version is the Compose version Micropod's compose writes in its labels
// (com.docker.compose.version) and reports: that of the docker compose
// release it is checked against.
const Version = "5.8.1"

// Labels docker compose writes and reads.
const (
	ProjectLabel         = "com.docker.compose.project"
	ServiceLabel         = "com.docker.compose.service"
	ConfigHashLabel      = "com.docker.compose.config-hash"
	ContainerNumberLabel = "com.docker.compose.container-number"
	VolumeLabel          = "com.docker.compose.volume"
	NetworkLabel         = "com.docker.compose.network"
	WorkingDirLabel      = "com.docker.compose.project.working_dir"
	ConfigFilesLabel     = "com.docker.compose.project.config_files"
	EnvironmentFileLabel = "com.docker.compose.project.environment_file"
	OneoffLabel          = "com.docker.compose.oneoff"
	ImageDigestLabel     = "com.docker.compose.image"
	DependenciesLabel    = "com.docker.compose.depends_on"
	VersionLabel         = "com.docker.compose.version"
	ReplaceLabel         = "com.docker.compose.replace"
)

// Options are the project options every compose command takes.
type Options struct {
	Files         []string
	ProjectName   string
	ProjectDir    string
	EnvFiles      []string
	Profiles      []string
	Compatibility bool
	AllResources  bool
	// Env is the environment the project is loaded in: the process's
	// (os.Environ) when nil.
	Env []string
}

// Load is the project as docker compose loads it: the process
// environment first, then the env files (or .env), COMPOSE_FILE or the
// compose file found from the working directory upwards, the env files
// again from the project directory, COMPOSE_PROFILES, and the name (-p,
// COMPOSE_PROJECT_NAME, the top-level name:, the directory, normalised).
// services selects services (with what they depend on); extra are the
// command's own loader options.
func Load(ctx context.Context, o Options, services []string, extra ...cli.ProjectOptionsFn) (_ *types.Project, err error) {
	defer func() { err = withoutEnvFileText(err) }()
	po, err := o.projectOptions(extra...)
	if err != nil {
		return nil, err
	}
	if o.Compatibility || truthy(po.Environment["COMPOSE_COMPATIBILITY"]) {
		Separator = "_"
	}
	project, err := po.LoadProject(ctx)
	if err != nil {
		return nil, err
	}
	if project.Name == "" {
		return nil, errors.New("project name can't be empty. Use ProjectName option to set a valid name")
	}
	if project, err = project.WithServicesEnabled(services...); err != nil {
		return nil, err
	}
	for name, s := range project.Services {
		s.CustomLabels = map[string]string{
			ProjectLabel:     project.Name,
			ServiceLabel:     name,
			VersionLabel:     Version,
			WorkingDirLabel:  project.WorkingDir,
			ConfigFilesLabel: strings.Join(project.ComposeFiles, ","),
			OneoffLabel:      "False",
		}
		if len(o.EnvFiles) != 0 {
			s.CustomLabels[EnvironmentFileLabel] = strings.Join(o.EnvFiles, ",")
		}
		project.Services[name] = s
	}
	if project, err = project.WithSelectedServices(services); err != nil {
		return nil, err
	}
	if !o.AllResources {
		project = project.WithoutUnnecessaryResources()
	}
	return project, nil
}

// LoadModel is the project's model before it is read into compose-go's
// types (config --no-interpolate, --variables).
func LoadModel(ctx context.Context, o Options, extra ...cli.ProjectOptionsFn) (_ map[string]any, err error) {
	defer func() { err = withoutEnvFileText(err) }()
	po, err := o.projectOptions(extra...)
	if err != nil {
		return nil, err
	}
	return po.LoadModel(ctx)
}

func (o Options) projectOptions(extra ...cli.ProjectOptionsFn) (*cli.ProjectOptions, error) {
	env := o.Env
	if env == nil {
		env = os.Environ()
	}
	fns := []cli.ProjectOptionsFn{cli.WithWorkingDirectory(o.ProjectDir), cli.WithEnv(env)}
	if !slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "PWD=") }) {
		pwd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		fns = append(fns, cli.WithEnv([]string{"PWD=" + pwd}))
	}
	// An include (or extends) from git or an OCI registry is not served:
	// docker compose's loaders for them run git, and fetch. It is refused
	// by name.
	fns = append(fns,
		cli.WithResourceLoader(remoteRefusal{}),
		cli.WithEnvFiles(o.EnvFiles...),
		cli.WithDotEnv,
		cli.WithConfigFileEnv,
		cli.WithDefaultConfigPath,
		// The project directory may differ from the working directory: its
		// env files are read again from there.
		cli.WithEnvFiles(o.EnvFiles...),
		cli.WithDotEnv,
		cli.WithDefaultProfiles(o.Profiles...),
		cli.WithName(o.ProjectName),
	)
	return cli.NewProjectOptions(o.Files, append(extra, fns...)...)
}

// Separator joins a container name's parts: "-", or "_" in compatibility
// mode (COMPOSE_COMPATIBILITY), as docker compose v1 named containers.
var Separator = "-"

func truthy(s string) bool {
	switch strings.ToLower(s) {
	case "1", "t", "true":
		return true
	}
	return false
}

// remoteRefusal claims the remote resources docker compose would fetch (a
// git repository, an OCI artifact) and refuses each by name.
type remoteRefusal struct{}

func (remoteRefusal) Accept(path string) bool {
	for _, prefix := range []string{"oci://", "git@", "git://", "ssh://", "https://", "http://"} {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func (remoteRefusal) Load(_ context.Context, path string) (string, error) {
	return "", fmt.Errorf("%s: an include or extends from a git repository or an OCI registry is not supported yet", path)
}

func (remoteRefusal) Dir(path string) string { return path }
