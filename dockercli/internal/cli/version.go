package cli

import (
	"bytes"
	"context"
	"runtime/debug"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/buildinfo"
	"github.com/castlemilk/micropod/dockercli/internal/engine"
	"github.com/castlemilk/micropod/dockercli/internal/format"
)

type platformInfo struct{ Name string }

// clientVersion is `docker version`'s Client.
type clientVersion struct {
	Platform          platformInfo
	Version           string
	APIVersion        string `json:"ApiVersion"`
	DefaultAPIVersion string `json:"DefaultAPIVersion,omitempty"`
	GitCommit         string
	GoVersion         string
	Os                string
	Arch              string
	BuildTime         string `json:",omitempty"`
	Context           string
}

type componentVersion struct {
	Name    string
	Version string
	Details map[string]string `json:",omitempty"`
}

// serverVersion is `docker version`'s Server, shaped as docker 29 shapes it.
type serverVersion struct {
	Platform      platformInfo
	Version       string
	APIVersion    string `json:"ApiVersion"`
	MinAPIVersion string `json:"MinAPIVersion,omitempty"`
	Os            string
	Arch          string
	Components    []componentVersion `json:",omitempty"`
	GitCommit     string             `json:",omitempty"`
	GoVersion     string             `json:",omitempty"`
	KernelVersion string             `json:",omitempty"`
	Experimental  bool               `json:",omitempty"`
	BuildTime     string             `json:",omitempty"`
}

type versionInfo struct {
	Client clientVersion
	Server *serverVersion
}

// ServerOK is used by the default template.
func (v versionInfo) ServerOK() bool { return v.Server != nil }

// apiVersionResponse is GET /version.
type apiVersionResponse struct {
	Platform      platformInfo
	Components    []componentVersion
	Version       string
	APIVersion    string `json:"ApiVersion"`
	MinAPIVersion string
	GitCommit     string
	GoVersion     string
	Os            string
	Arch          string
	KernelVersion string
	Experimental  bool
	BuildTime     string
}

// toServerVersion is docker's account of an engine's /version: an engine
// without components gets an "Engine" component made of the fields docker
// keeps, and a component's build time is reformatted.
func toServerVersion(r apiVersionResponse) *serverVersion {
	sv := &serverVersion{
		Platform: r.Platform, Version: r.Version, APIVersion: r.APIVersion, MinAPIVersion: r.MinAPIVersion,
		Os: r.Os, Arch: r.Arch,
	}
	if len(r.Components) == 0 {
		details := map[string]string{}
		for k, v := range map[string]string{
			"ApiVersion": r.APIVersion, "Arch": r.Arch, "MinAPIVersion": r.MinAPIVersion, "Os": r.Os,
		} {
			if v != "" {
				details[k] = v
			}
		}
		sv.Components = []componentVersion{{Name: "Engine", Version: r.Version, Details: details}}
		return sv
	}
	for _, comp := range r.Components {
		if bt, ok := comp.Details["BuildTime"]; ok {
			details := map[string]string{}
			for k, v := range comp.Details {
				details[k] = v
			}
			details["BuildTime"] = reformatDate(bt)
			comp.Details = details
		}
		sv.Components = append(sv.Components, comp)
	}
	sv.GitCommit, sv.GoVersion, sv.KernelVersion = r.GitCommit, r.GoVersion, r.KernelVersion
	sv.Experimental, sv.BuildTime = r.Experimental, r.BuildTime
	return sv
}

func reformatDate(s string) string {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.Format(time.ANSIC)
	}
	return s
}

// buildTime is the stamped build time, else the commit time of a
// development build.
func buildTime() string {
	if buildinfo.BuildTime != "" {
		return buildinfo.BuildTime
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.time" {
				return reformatDate(s.Value)
			}
		}
	}
	return ""
}

func (c *CLI) clientVersion(apiVersion, contextName string) clientVersion {
	return clientVersion{
		Platform: platformInfo{Name: buildinfo.PlatformName}, Version: buildinfo.ClientVersion(),
		APIVersion: apiVersion, DefaultAPIVersion: buildinfo.MaxAPIVersion, GitCommit: buildinfo.ShortRevision(),
		GoVersion: buildinfo.GoVersion(), Os: runtimeOS(), Arch: runtimeArch(), BuildTime: buildTime(),
		Context: contextName,
	}
}

const defaultVersionTemplate = `{{with .Client -}}
Client:{{if ne .Platform.Name ""}} {{.Platform.Name}}{{end}}
 Version:	{{.Version}}
 API version:	{{.APIVersion}}{{if ne .APIVersion .DefaultAPIVersion}} (downgraded from {{.DefaultAPIVersion}}){{end}}
 Go version:	{{.GoVersion}}
 Git commit:	{{.GitCommit}}
 Built:	{{.BuildTime}}
 OS/Arch:	{{.Os}}/{{.Arch}}
 Context:	{{.Context}}
{{- end}}

{{- if .ServerOK}}{{with .Server}}

Server:{{if ne .Platform.Name ""}} {{.Platform.Name}}{{end}}
 {{- range $component := .Components}}
 {{$component.Name}}:
  {{- if eq $component.Name "Engine" }}
  Version:	{{.Version}}
  API version:	{{index .Details "ApiVersion"}} (minimum version {{index .Details "MinAPIVersion"}})
  Go version:	{{index .Details "GoVersion"}}
  Git commit:	{{index .Details "GitCommit"}}
  Built:	{{index .Details "BuildTime"}}
  OS/Arch:	{{index .Details "Os"}}/{{index .Details "Arch"}}
  Experimental:	{{index .Details "Experimental"}}
  {{- else }}
  Version:	{{$component.Version}}
  {{- range $key, $value := $component.Details}}
  {{$key}}:	{{$value}}
  {{- end}}
  {{- end}}
 {{- end}}
 {{- end}}{{- end}}`

func (c *CLI) versionCommand() *cobra.Command {
	var formatFlag string
	cmd := &cobra.Command{
		Use:   "version [OPTIONS]",
		Short: "Show the Docker version information",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return c.runVersion(cmd.Context(), formatFlag)
		},
	}
	cmd.Flags().StringVarP(&formatFlag, "format", "f", "", "Format output using a custom template:\n'json':             Print in JSON format\n'TEMPLATE':         Print output using the given Go template.")
	return cmd
}

func (c *CLI) runVersion(ctx context.Context, f string) error {
	text := defaultVersionTemplate
	if f != "" {
		text = format.Prepare(f)
		if format.IsJSON(f) {
			text = format.JSONTemplate
		}
	}
	tmpl, err := format.Parse("version", text)
	if err != nil {
		return err
	}
	d, err := c.Decide(ctx)
	if err != nil {
		return err
	}
	info := versionInfo{}
	client, err := c.Client(ctx)
	var serverErr error
	if err != nil {
		serverErr = err
	} else {
		vctx, cancel := context.WithTimeout(ctx, engine.VersionTimeout)
		var r apiVersionResponse
		serverErr = client.GetJSON(vctx, "/version", nil, &r)
		cancel()
		if serverErr == nil {
			info.Server = toServerVersion(r)
		}
	}
	apiVersion := buildinfo.MaxAPIVersion
	if client != nil {
		if v, ok := client.Negotiated(); ok {
			apiVersion = v
		}
	}
	info.Client = c.clientVersion(apiVersion, d.Context)
	// As docker: what the template wrote is printed even when it failed,
	// and the engine's error, when there is one, is the one reported.
	var buf bytes.Buffer
	var execErr error
	if f == "" {
		tw := tabwriter.NewWriter(&buf, 20, 1, 1, ' ', 0)
		execErr = tmpl.Execute(tw, info)
		_, _ = tw.Write([]byte("\n"))
		_ = tw.Flush()
	} else {
		execErr = tmpl.Execute(&buf, info)
		buf.WriteByte('\n')
	}
	_, _ = c.streams.Out.Write(buf.Bytes())
	if serverErr != nil {
		return serverErr
	}
	return execErr
}

func noArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return &StatusError{
		Status: "\"" + cmd.CommandPath() + "\" accepts no arguments.\nSee '" + cmd.CommandPath() + " --help'.\n\nUsage:  " +
			cmd.UseLine() + "\n\n" + cmd.Short,
		Code: exitFailure,
	}
}
