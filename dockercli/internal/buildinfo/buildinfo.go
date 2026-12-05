// Package buildinfo says what this program is: Micropod's docker command,
// which speaks the docker command line and drives the Micropod engine. It
// is not Docker's CLI and contains none of it.
package buildinfo

import (
	"runtime"
	"runtime/debug"
	"strings"
)

// Set at link time by scripts/package_app.sh (-X). A plain `go build`
// leaves the development values.
var (
	// MicropodVersion is the Micropod release this binary ships in.
	MicropodVersion = "dev"
	// Revision is the source commit.
	Revision = "unknown"
	// BuildTime is when the release was built, in docker's
	// `Mon Jan _2 15:04:05 2006` layout.
	BuildTime = ""
)

const (
	// DockerCompatibility is the docker CLI release whose command grammar,
	// output formats and exit codes this command aims to reproduce, and
	// against which its conformance suite compares it. It is the version
	// part of Client.Version (see ClientVersion): scripts that check
	// `docker version --format '{{.Client.Version}}'` for a minimum
	// docker release compare against it. It claims compatibility of the
	// commands this binary serves, nothing more: commands it does not
	// serve fail with "not supported yet".
	DockerCompatibility = "29.0.0"
	// PlatformName is Client.Platform.Name in `docker version`.
	PlatformName = "Micropod"
	// MaxAPIVersion is the newest Engine API version this client speaks
	// (the Micropod engine's own maximum).
	MaxAPIVersion = "1.47"
	// MinAPIVersion is the oldest it accepts (the engine's minimum).
	MinAPIVersion = "1.44"
)

// ClientVersion is `<DockerCompatibility>+micropod.<MicropodVersion>`:
// semver build metadata, which version comparisons ignore, so a check for
// docker 29 passes while the string still names Micropod.
func ClientVersion() string {
	return DockerCompatibility + "+micropod." + MicropodVersion
}

// ShortRevision is the first 7 characters of the revision, as docker
// prints its git commit.
func ShortRevision() string {
	rev := Revision
	if rev == "unknown" {
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, s := range info.Settings {
				if s.Key == "vcs.revision" {
					rev = s.Value
				}
			}
		}
	}
	if len(rev) > 7 {
		return rev[:7]
	}
	return rev
}

// GoVersion is the Go release the binary was built with.
func GoVersion() string { return runtime.Version() }

// Platform is "darwin/arm64" and the like.
func Platform() string { return runtime.GOOS + "/" + runtime.GOARCH }

// IsDevelopment reports a binary not stamped by a release build.
func IsDevelopment() bool {
	return MicropodVersion == "dev" || strings.TrimSpace(MicropodVersion) == ""
}
