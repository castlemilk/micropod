// Package endpoint decides which engine a command talks to.
//
// First the endpoint is resolved exactly as the docker CLI resolves it:
// --context, else -H, else DOCKER_HOST, else DOCKER_CONTEXT, else the
// configuration's current context, else the default. Then Micropod's rule:
//
//   - MICROPOD_DOCKER_PASSTHROUGH=1: the resolved endpoint, untouched.
//   - Nothing chose one (the default): the Micropod machine's socket.
//   - An explicit -H or --context: honoured. When it does not answer as a
//     Micropod engine, one stderr line says so.
//   - An ambient choice (DOCKER_HOST, DOCKER_CONTEXT, the current context):
//     used silently when it answers as a Micropod engine (the machine's
//     socket, its canonical link, a family socket, or a proxy in front of
//     one such as a Cuttlefish runner's); otherwise replaced by the
//     machine's socket, with one stderr line naming what was replaced.
//
// "Answers as a Micropod engine" is the Micropod-Engine header on /_ping,
// or, from an engine older than the header, Platform.Name "Micropod" in
// GET /version.
package endpoint

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/castlemilk/micropod/dockercli/internal/config"
	"github.com/castlemilk/micropod/dockercli/internal/engine"
)

// Environment variables this package reads.
const (
	EnvHost        = "DOCKER_HOST"
	EnvContext     = "DOCKER_CONTEXT"
	EnvPassthrough = "MICROPOD_DOCKER_PASSTHROUGH"
	EnvMachineRoot = "MICROPOD_HVF_ROOT"
	// DockerDefaultHost is where docker goes when nothing is set.
	DockerDefaultHost = "unix:///var/run/docker.sock"
)

// Source is what chose the endpoint.
type Source string

const (
	SourceFlagHost    Source = "--host"
	SourceFlagContext Source = "--context"
	SourceEnvHost     Source = EnvHost
	SourceEnvContext  Source = EnvContext
	SourceConfig      Source = "current context"
	SourceDefault     Source = "default"
)

// Explicit reports a choice made on the command line.
func (s Source) Explicit() bool { return s == SourceFlagHost || s == SourceFlagContext }

// Inputs are what resolution reads.
type Inputs struct {
	FlagHosts   []string
	FlagContext string
	Getenv      func(string) string
	Config      *config.File
	Store       *config.Store
}

// Resolved is the endpoint the docker CLI would use.
type Resolved struct {
	// Context is the context name in effect ("default" when host based).
	Context string
	// Host is the docker host; "" when Err is set.
	Host   string
	Source Source
	// Value is what the source said: the -H or DOCKER_HOST value, or the
	// context name.
	Value string
	// Err is a context that could not be read.
	Err error
}

// ConflictError is -H with --context.
var ConflictError = errors.New("conflicting options: cannot specify both --host and --context")

// Resolve applies docker's precedence. It fails only on conflicting flags
// or more than one -H; a context that cannot be read is Resolved.Err.
func Resolve(in Inputs) (Resolved, error) {
	if len(in.FlagHosts) > 0 && in.FlagContext != "" {
		return Resolved{}, ConflictError
	}
	if len(in.FlagHosts) > 1 {
		return Resolved{}, errors.New("specify only one -H")
	}
	getenv := in.Getenv
	switch {
	case in.FlagContext != "":
		return fromContext(in, in.FlagContext, SourceFlagContext), nil
	case len(in.FlagHosts) == 1:
		host, err := ParseHost(in.FlagHosts[0])
		if err != nil {
			return Resolved{}, err
		}
		return Resolved{Context: config.DefaultContext, Host: host, Source: SourceFlagHost, Value: in.FlagHosts[0]}, nil
	case getenv(EnvHost) != "":
		v := getenv(EnvHost)
		host, err := ParseHost(v)
		if err != nil {
			return Resolved{Context: config.DefaultContext, Source: SourceEnvHost, Value: v, Err: err}, nil
		}
		return Resolved{Context: config.DefaultContext, Host: host, Source: SourceEnvHost, Value: v}, nil
	case getenv(EnvContext) != "":
		return fromContext(in, getenv(EnvContext), SourceEnvContext), nil
	case in.Config != nil && in.Config.CurrentContext != "" && in.Config.CurrentContext != config.DefaultContext:
		return fromContext(in, in.Config.CurrentContext, SourceConfig), nil
	}
	return Resolved{Context: config.DefaultContext, Host: DockerDefaultHost, Source: SourceDefault}, nil
}

func fromContext(in Inputs, name string, source Source) Resolved {
	r := Resolved{Context: name, Source: source, Value: name}
	if name == config.DefaultContext {
		r.Host = DockerDefaultHost
		if v := in.Getenv(EnvHost); v != "" {
			if host, err := ParseHost(v); err == nil {
				r.Host = host
			}
		}
		return r
	}
	c, err := in.Store.Get(name)
	if err != nil {
		r.Err = err
		return r
	}
	host := c.DockerHost()
	if host == "" {
		r.Err = fmt.Errorf("context %q has no docker endpoint", name)
		return r
	}
	r.Host = host
	return r
}

// ParseHost normalises a -H or DOCKER_HOST value as docker does: a bare
// path is a unix socket; tcp without a port gets 2375.
func ParseHost(v string) (string, error) {
	v = strings.TrimSpace(v)
	switch {
	case v == "":
		return DockerDefaultHost, nil
	case strings.HasPrefix(v, "/"):
		return "unix://" + v, nil
	case strings.HasPrefix(v, "unix://"), strings.HasPrefix(v, "ssh://"), strings.HasPrefix(v, "npipe://"),
		strings.HasPrefix(v, "fd://"):
		return v, nil
	case strings.HasPrefix(v, "tcp://"):
		rest := strings.TrimPrefix(v, "tcp://")
		if !strings.Contains(strings.TrimSuffix(rest, "/"), ":") {
			return "tcp://" + strings.TrimSuffix(rest, "/") + ":2375", nil
		}
		return v, nil
	case strings.Contains(v, "://"):
		return "", fmt.Errorf("Invalid bind address format: %s", v)
	}
	return "tcp://" + v, nil
}

// MachineHost is the Micropod machine's Docker socket:
// <MICROPOD_HVF_ROOT, else ~/.micropod/hvf>/run/docker.sock.
func MachineHost(getenv func(string) string, home string) string {
	root := getenv(EnvMachineRoot)
	if root == "" {
		root = filepath.Join(home, ".micropod", "hvf")
	} else if strings.HasPrefix(root, "~/") {
		root = filepath.Join(home, root[2:])
	}
	return "unix://" + filepath.Join(root, "run", "docker.sock")
}

// Decision is the endpoint a command uses.
type Decision struct {
	Host    string
	Context string
	// Notice is the one stderr line, or "".
	Notice string
	// Identity is the identification of Host when one was made.
	Identity *engine.Identity
}

// Identifier identifies the engine at a host.
type Identifier func(ctx context.Context, host string) (engine.Identity, error)

// Decide applies Micropod's rule to a resolved endpoint.
func Decide(ctx context.Context, r Resolved, passthrough bool, machine string, identify Identifier) (Decision, error) {
	if passthrough {
		if r.Err != nil {
			return Decision{}, initError(r.Err)
		}
		return Decision{Host: r.Host, Context: r.Context}, nil
	}
	if r.Source == SourceDefault {
		return Decision{Host: machine, Context: config.DefaultContext}, nil
	}
	if r.Source.Explicit() {
		if r.Err != nil {
			return Decision{}, initError(r.Err)
		}
		d := Decision{Host: r.Host, Context: r.Context}
		id, err := identify(ctx, r.Host)
		if err == nil {
			d.Identity = &id
		}
		if err != nil || !id.Micropod {
			d.Notice = fmt.Sprintf("micropod docker: %s does not answer as a Micropod engine; using it because it was "+
				"given explicitly", describe(r))
		}
		return d, nil
	}
	if r.Err == nil {
		id, err := identify(ctx, r.Host)
		if err == nil && id.Micropod {
			return Decision{Host: r.Host, Context: r.Context, Identity: &id}, nil
		}
	}
	why := "does not answer as a Micropod engine"
	if r.Err != nil {
		why = "cannot be used (" + r.Err.Error() + ")"
	}
	hint := " (MICROPOD_DOCKER_PASSTHROUGH=1 keeps it)"
	if r.Source == SourceConfig {
		hint = " (`docker context use default` stops this; MICROPOD_DOCKER_PASSTHROUGH=1 keeps it)"
	}
	return Decision{
		Host: machine, Context: config.DefaultContext,
		Notice: fmt.Sprintf("micropod docker: %s %s; using the Micropod engine at %s instead%s",
			describe(r), why, machine, hint),
	}, nil
}

func describe(r Resolved) string {
	switch r.Source {
	case SourceFlagHost:
		return "-H " + r.Value
	case SourceFlagContext:
		return fmt.Sprintf("--context %s (%s)", r.Value, r.Host)
	case SourceEnvHost:
		return EnvHost + "=" + r.Value
	case SourceEnvContext:
		if r.Host != "" {
			return fmt.Sprintf("%s=%s (%s)", EnvContext, r.Value, r.Host)
		}
		return EnvContext + "=" + r.Value
	case SourceConfig:
		if r.Host != "" {
			return fmt.Sprintf("the current context %q (%s)", r.Value, r.Host)
		}
		return fmt.Sprintf("the current context %q", r.Value)
	}
	return r.Host
}

// InitError is docker's "Failed to initialize" for an endpoint that cannot
// be resolved.
type InitError struct{ Err error }

func (e *InitError) Error() string {
	return "Failed to initialize: unable to resolve docker endpoint: " + e.Err.Error()
}

func (e *InitError) Unwrap() error { return e.Err }

func initError(err error) error { return &InitError{Err: err} }
