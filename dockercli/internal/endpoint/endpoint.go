// Package endpoint decides which engine a command talks to.
//
// First the endpoint is resolved exactly as the docker CLI resolves it:
// --context, else -H, else DOCKER_HOST, else DOCKER_CONTEXT, else the
// configuration's current context, else the default. Then Micropod's rule,
// which never replaces an engine someone configured:
//
//   - MICROPOD_DOCKER_PASSTHROUGH=1: the resolved endpoint, untouched,
//     unless docker would reach it over TLS (below).
//   - Nothing chose one (the default): the Micropod machine's socket.
//   - An endpoint that answers as a Micropod engine (the machine's socket,
//     its canonical link, a family socket, or a proxy in front of one such
//     as a Cuttlefish runner's): used, silently.
//   - An ambient choice (DOCKER_HOST, DOCKER_CONTEXT, the current context)
//     that is a local unix socket which is missing or refuses connections
//     (a dead runtime's socket, a stale context): for a command that
//     changes nothing (ps, images, inspect, logs, …), replaced by the
//     machine's socket, with one stderr line naming what was replaced; for
//     every other command, docker's own failure to connect, with one line
//     saying how to address the Micropod engine. A command that can change
//     or remove something never lands on an engine nobody addressed (on a
//     rig, the shared CI engine).
//   - Every other endpoint (any tcp://, any unix socket that answers,
//     another runtime): used as configured. Named explicitly (-H,
//     --context), silently, as docker would; chosen by the environment or
//     the current context, with one stderr line saying it is not the
//     Micropod engine, on a terminal only, so a script that reads stderr
//     sees what docker prints.
//   - An endpoint this command cannot reach at all (ssh://, npipe://, TLS):
//     an error naming it. Nothing falls back to the local engine, and a TLS
//     endpoint is refused under passthrough too: plain HTTP to it would
//     carry what docker sends encrypted (a registry login among it).
//   - A context that does not exist: docker's error.
//
// "Answers as a Micropod engine" is the Micropod-Engine header on /_ping:
// the ping docker's client makes anyway, so no endpoint is asked anything
// docker would not ask it.
package endpoint

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"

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
	// TLS is an endpoint that needs TLS: a context with TLS material or
	// skip-tls-verify, or a tcp:// host with DOCKER_TLS_VERIFY set.
	TLS bool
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
		return Resolved{Context: config.DefaultContext, Host: host, Source: SourceFlagHost, Value: in.FlagHosts[0],
			TLS: tlsEnv(getenv, host)}, nil
	case getenv(EnvHost) != "":
		v := getenv(EnvHost)
		host, err := ParseHost(v)
		if err != nil {
			return Resolved{Context: config.DefaultContext, Source: SourceEnvHost, Value: v, Err: err}, nil
		}
		return Resolved{Context: config.DefaultContext, Host: host, Source: SourceEnvHost, Value: v,
			TLS: tlsEnv(getenv, host)}, nil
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
		// The default context is DOCKER_HOST with docker's TLS settings.
		r.TLS = tlsEnv(in.Getenv, r.Host)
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
	r.TLS = c.Endpoints["docker"].SkipTLSVerify || len(in.Store.TLSFiles(name)) > 0
	return r
}

// tlsEnv is DOCKER_TLS_VERIFY (or DOCKER_TLS) for a tcp:// host, which
// docker then reaches over TLS.
func tlsEnv(getenv func(string) string, host string) bool {
	return strings.HasPrefix(host, "tcp://") && (getenv("DOCKER_TLS_VERIFY") != "" || getenv("DOCKER_TLS") != "")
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
	// Notice is the one stderr line, or "": the endpoint was replaced.
	Notice string
	// Aside is a stderr line for a terminal only, or "": an ambient
	// endpoint that is not the Micropod engine, used as configured.
	Aside string
	// Identity is the identification of Host when one was made.
	Identity *engine.Identity
}

// Identifier identifies the engine at a host.
type Identifier func(ctx context.Context, host string) (engine.Identity, error)

// Decide applies Micropod's rule to a resolved endpoint. readOnly says the
// command cannot change or remove anything: only then may a configured
// endpoint that is not answering be replaced by the machine's socket.
func Decide(ctx context.Context, r Resolved, passthrough, readOnly bool, machine string, identify Identifier) (Decision, error) {
	if r.Err != nil {
		return Decision{}, initError(r.Err)
	}
	// Before passthrough: it keeps docker's endpoint, never docker's TLS
	// to it, so it would send in plain text what docker sends encrypted.
	if r.TLS {
		return Decision{}, &TLSError{Err: &engine.UnsupportedError{What: describe(r) + ": TLS to the engine"},
			Hint: "micropod docker: this command speaks no TLS and sends nothing in plain text to an endpoint docker " +
				"reaches over TLS, MICROPOD_DOCKER_PASSTHROUGH=1 or not; use a docker CLI that speaks TLS for it, or " +
				tlsWayBack(r) + " for the Micropod engine"}
	}
	if passthrough {
		return Decision{Host: r.Host, Context: r.Context}, nil
	}
	if r.Source == SourceDefault {
		return Decision{Host: machine, Context: config.DefaultContext}, nil
	}
	d := Decision{Host: r.Host, Context: r.Context}
	id, err := identify(ctx, r.Host)
	var unsupported *engine.UnsupportedError
	switch {
	case errors.As(err, &unsupported):
		// Nothing else is tried: this is not the endpoint asked for.
		return Decision{}, &engine.UnsupportedError{What: describe(r) + ": " + unsupported.What}
	case err == nil && id.Micropod:
		d.Identity = &id
		return d, nil
	case !r.Source.Explicit() && strings.HasPrefix(r.Host, "unix://") && dead(err) != "" && !readOnly:
		return Decision{}, &NotAnsweringError{Err: connectError(r.Host, err), Hint: fmt.Sprintf("micropod docker: "+
			"%s is not answering (%s); this command can change what it acts on, so it is not sent to the Micropod "+
			"engine instead (%s addresses the Micropod engine)", describe(r), dead(err), wayBack(r.Source))}
	case !r.Source.Explicit() && strings.HasPrefix(r.Host, "unix://") && dead(err) != "":
		return Decision{
			Host: machine, Context: config.DefaultContext,
			Notice: fmt.Sprintf("micropod docker: %s is not answering (%s); using the Micropod engine at %s instead "+
				"(MICROPOD_DOCKER_PASSTHROUGH=1 keeps it)", describe(r), dead(err), machine),
		}, nil
	}
	if err == nil {
		d.Identity = &id
	}
	if !r.Source.Explicit() {
		hint := wayBack(r.Source) + " for the Micropod engine"
		if r.Source == SourceConfig {
			hint = "`docker context use default` switches to the Micropod engine"
		}
		d.Aside = fmt.Sprintf("micropod docker: %s does not answer as a Micropod engine; using it as configured "+
			"(%s; MICROPOD_DOCKER_PASSTHROUGH=1 silences this)", describe(r), hint)
	}
	return d, nil
}

// wayBack is how to address the Micropod engine instead of what source
// chose.
func wayBack(source Source) string {
	if source == SourceConfig {
		return "`docker context use micropod`"
	}
	return "unset " + string(source)
}

// tlsWayBack is how to address the Micropod engine instead of the TLS
// endpoint r.
func tlsWayBack(r Resolved) string {
	switch {
	case r.Source == SourceFlagHost:
		return "leave out -H"
	case r.Context == config.DefaultContext:
		// The default context's endpoint is DOCKER_HOST.
		return "unset " + EnvHost
	case r.Source == SourceFlagContext:
		return "leave out --context"
	}
	return wayBack(r.Source)
}

// TLSError refuses an endpoint docker reaches over TLS (a context with TLS
// material, a tcp:// host under DOCKER_TLS_VERIFY), and says what to do.
type TLSError struct {
	Err  *engine.UnsupportedError
	Hint string
}

func (e *TLSError) Error() string { return e.Err.Error() + "\n" + e.Hint }
func (e *TLSError) Unwrap() error { return e.Err }

// NotAnsweringError is docker's failure to connect to a configured
// endpoint that is not answering, and the line that says how to address
// the Micropod engine.
type NotAnsweringError struct {
	Err  error
	Hint string
}

func (e *NotAnsweringError) Error() string { return e.Err.Error() + "\n" + e.Hint }
func (e *NotAnsweringError) Unwrap() error { return e.Err }

// connectError is err as docker reports a failure to reach host.
func connectError(host string, err error) error {
	var connect *engine.ConnectError
	if errors.As(err, &connect) {
		return connect
	}
	return &engine.ConnectError{Host: host, Err: err}
}

// dead says why a unix socket cannot serve: missing, not a socket, or
// refusing connections ("" when it is none of those).
func dead(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, syscall.ENOENT):
		return "no such socket"
	case errors.Is(err, syscall.ENOTSOCK):
		return "not a socket"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "it refuses connections"
	}
	return ""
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
