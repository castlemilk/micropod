package main

import (
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The owner's condition for this program: no Docker dependency at
// runtime. A Mac with Micropod and nothing from Docker Inc. installed is
// fully served, so the shipped binary
//
//   - links no package of Docker's own client, engine, compose or buildx;
//   - starts no program (no os/exec, os.StartProcess or syscall.Exec);
//     the only exception will be a credential helper named by the user's
//     own configuration, in an allow-listed file, and never
//     docker-credential-desktop or any docker, docker-buildx or
//     docker-compose binary;
//   - names no download location of Docker's.
//
// The conformance suite's oracle (conformance/) is a test tool and not
// part of the program; these checks cover what `go build .` links.

var updateNotice = flag.Bool("update-notice", false, "rewrite NOTICE from the linked modules' licences")

// allowedDockerAndMoby are the only github.com/docker/* and github.com/moby/*
// modules the program may link, each with why. Any other fails
// TestOnlyTheAllowedDockerAndMobyModules, transitively included.
var allowedDockerAndMoby = map[string]string{
	"github.com/docker/go-connections": "compose-go's parsing of Compose's ports: syntax (its nat package, " +
		"parsing only: compose-go's types link it; no engine client, no network)",
	"github.com/docker/go-units": "sizes and durations printed as docker prints them (formatting only)",
	"github.com/moby/buildkit": "BuildKit's client library, used by internal/build alone: the engine's builder " +
		"speaks only BuildKit's protocol (its control API over the Docker socket's /grpc and /session upgrades)",
	"github.com/moby/locker": "required by containerd's registry resolver (core/remotes/docker), which BuildKit's " +
		"client package links through util/contentutil; not avoidable without forking BuildKit",
	"github.com/moby/patternmatcher": ".dockerignore patterns: BuildKit's file sync (tonistiigi/fsutil) and " +
		"internal/build.Ignore read them",
	"github.com/moby/sys/signal": "required by BuildKit's gateway client (frontend/gateway/grpcclient), which its " +
		"client package links",
}

// Module path prefixes the shipped program must never link.
var forbiddenModules = []string{
	"github.com/docker/cli",
	"github.com/docker/docker",
	"github.com/docker/compose",
	"github.com/docker/buildx",
	"github.com/docker/docker-credential-helpers",
	"github.com/moby/moby",
}

// execAllowed is the files that may start a program, with what for.
var execAllowed = map[string]string{}

// execInDependencies are the linked third-party packages that import
// os/exec, each with why micropod-docker never reaches the program it
// would start (none is Docker's). A new one fails
// TestNoLinkedPackageStartsAProgramUnlisted.
var execInDependencies = map[string]string{
	"github.com/containerd/containerd/v2/pkg/archive/compression": "unpigz for gzip layers when a layer is " +
		"decompressed on this machine; BuildKit's client decompresses no layer (the engine does)",
	"github.com/in-toto/in-toto-golang/in_toto": "its runlib's command runner; BuildKit links only its attestation " +
		"types (util/imageutil, util/contentutil)",
	"go.opentelemetry.io/otel/sdk/resource": "ioreg for the host-ID detector, used only with resource.WithHostID, " +
		"which nothing linked calls (BuildKit's tracing/detect is not linked)",
	"github.com/moby/buildkit/util/gitutil": "git for its CLI wrapper; the client package uses only ParseURL",
	"github.com/mattn/go-shellwords": "$SHELL -c for backtick evaluation, off unless ParseBacktick is set; " +
		"compose-go splits command strings with shellwords.Parse, and nothing linked sets it " +
		"(TestComposeBackticksNeverRunAnything)",
}

// What no source file of the program may contain.
var forbiddenText = []*regexp.Regexp{
	regexp.MustCompile(`download\.docker\.com`),
	regexp.MustCompile(`desktop\.docker\.com`),
	regexp.MustCompile(`github\.com/docker/[a-z-]+/releases`),
	regexp.MustCompile(`docker-credential-desktop`),
}

func goTool() string {
	if p := filepath.Join(runtime.GOROOT(), "bin", "go"); fileExists(p) {
		return p
	}
	return "go"
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// goList runs `go list` for the shipped target, darwin/arm64.
func goList(t *testing.T, args ...string) []string {
	t.Helper()
	cmd := exec.Command(goTool(), append([]string{"list"}, args...)...)
	cmd.Env = append(os.Environ(), "GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0")
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("go list %v: %v\n%s", args, err, ee.Stderr)
		}
		t.Fatalf("go list %v: %v", args, err)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

func TestTheProgramLinksNothingOfDockers(t *testing.T) {
	for _, pkg := range goList(t, "-deps", "-f", "{{.ImportPath}}", ".") {
		for _, bad := range forbiddenModules {
			if pkg == bad || strings.HasPrefix(pkg, bad+"/") {
				t.Errorf("the program links %s, which is Docker's", pkg)
			}
		}
	}
}

func TestOnlyTheAllowedDockerAndMobyModules(t *testing.T) {
	var all []string
	for _, line := range goList(t, "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}{{end}}{{end}}", ".") {
		all = append(all, line)
	}
	sort.Strings(all)
	seen := map[string]bool{}
	var report []string
	for _, line := range all {
		path, _, _ := strings.Cut(line, " ")
		if seen[path] {
			continue
		}
		seen[path] = true
		report = append(report, line+" ("+licences[path]+")")
		if strings.HasPrefix(path, "github.com/docker/") || strings.HasPrefix(path, "github.com/moby/") {
			if _, ok := allowedDockerAndMoby[path]; !ok {
				t.Errorf("the program links %s: not one of the allowed docker/moby modules (say why it is needed, "+
					"or avoid it)", path)
			}
		}
	}
	t.Logf("linked modules and licences:\n%s", strings.Join(report, "\n"))
	for path := range allowedDockerAndMoby {
		if !seen[path] {
			t.Errorf("%s is allowed but no longer linked: remove it from allowedDockerAndMoby", path)
		}
	}
}

// BuildKit stays behind internal/build: no other package of the program
// imports it, so replacing it means replacing internal/build alone.
// fakebuildkit, the tests' stand-in for an engine's BuildKit, serves
// BuildKit's API with BuildKit's packages; the program never links it.
func TestBuildKitStaysBehindInternalBuild(t *testing.T) {
	for _, pkg := range goList(t, "-deps", "-f", "{{.ImportPath}}", ".") {
		if strings.HasSuffix(pkg, "/internal/build/fakebuildkit") {
			t.Errorf("the program links %s, which is for tests", pkg)
		}
	}
	for _, line := range goList(t, "-f", "{{.ImportPath}} {{join .Imports \" \"}}", "./...") {
		fields := strings.Fields(line)
		if len(fields) == 0 || strings.HasSuffix(fields[0], "/internal/build") ||
			strings.HasSuffix(fields[0], "/internal/build/fakebuildkit") {
			continue
		}
		for _, imp := range fields[1:] {
			if strings.HasPrefix(imp, "github.com/moby/buildkit") || strings.HasPrefix(imp, "github.com/tonistiigi/fsutil") {
				t.Errorf("%s imports %s: BuildKit is internal/build's alone", fields[0], imp)
			}
		}
	}
}

func TestNoLinkedPackageStartsAProgramUnlisted(t *testing.T) {
	seen := map[string]bool{}
	for _, line := range goList(t, "-deps", "-f",
		"{{if not .Standard}}{{if .Module}}{{if not .Module.Main}}{{.ImportPath}} {{join .Imports \" \"}}{{end}}{{end}}{{end}}", ".") {
		fields := strings.Fields(line)
		for _, imp := range fields[1:] {
			if imp != "os/exec" {
				continue
			}
			seen[fields[0]] = true
			if _, ok := execInDependencies[fields[0]]; !ok {
				t.Errorf("%s (linked) imports os/exec: say in execInDependencies why the program never starts it", fields[0])
			}
		}
	}
	for path := range execInDependencies {
		if !seen[path] {
			t.Errorf("%s no longer imports os/exec (or is no longer linked): remove it from execInDependencies", path)
		}
	}
}

func TestTheProgramStartsAndFetchesNothingOfDockers(t *testing.T) {
	dirs := goList(t, "-deps", "-f", "{{if not .Standard}}{{if .Module}}{{if .Module.Main}}{{.Dir}}{{end}}{{end}}{{end}}", ".")
	if len(dirs) < 3 {
		t.Fatalf("found only %v", dirs)
	}
	root, _ := os.Getwd()
	for _, dir := range dirs {
		files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			rel, _ := filepath.Rel(root, file)
			src, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			for _, re := range forbiddenText {
				if re.Match(src) {
					t.Errorf("%s names %s", rel, re)
				}
			}
			f, err := parser.ParseFile(token.NewFileSet(), file, src, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range f.Imports {
				path, _ := strconv.Unquote(imp.Path.Value)
				if path == "os/exec" {
					if why, ok := execAllowed[rel]; !ok {
						t.Errorf("%s imports os/exec: the program starts no program", rel)
					} else if regexp.MustCompile(`"docker(-buildx|-compose)?"`).Match(src) {
						t.Errorf("%s (%s) names a docker binary", rel, why)
					}
				}
			}
			for _, call := range []string{"os.StartProcess(", "syscall.Exec(", "syscall.ForkExec("} {
				if strings.Contains(string(src), call) {
					t.Errorf("%s calls %s: the program starts no program", rel, strings.TrimSuffix(call, "("))
				}
			}
		}
	}
}

// licences are the SPDX identifiers of the modules the program links,
// reviewed by hand: a new module fails TestNotice until it is added here.
var licences = map[string]string{
	"github.com/compose-spec/compose-go/v2":             "Apache-2.0",
	"github.com/docker/go-connections":                  "Apache-2.0",
	"github.com/go-viper/mapstructure/v2":               "MIT",
	"github.com/mattn/go-shellwords":                    "MIT",
	"github.com/santhosh-tekuri/jsonschema/v6":          "Apache-2.0",
	"github.com/xhit/go-str2duration/v2":                "BSD-3-Clause",
	"go.yaml.in/yaml/v4":                                "Apache-2.0 AND MIT",
	"github.com/containerd/console":                     "Apache-2.0",
	"github.com/containerd/containerd/api":              "Apache-2.0",
	"github.com/containerd/containerd/v2":               "Apache-2.0",
	"github.com/containerd/continuity":                  "Apache-2.0",
	"github.com/containerd/errdefs":                     "Apache-2.0",
	"github.com/containerd/errdefs/pkg":                 "Apache-2.0",
	"github.com/containerd/log":                         "Apache-2.0",
	"github.com/containerd/platforms":                   "Apache-2.0",
	"github.com/containerd/ttrpc":                       "Apache-2.0",
	"github.com/containerd/typeurl/v2":                  "Apache-2.0",
	"github.com/distribution/reference":                 "Apache-2.0",
	"github.com/docker/go-units":                        "Apache-2.0",
	"github.com/felixge/httpsnoop":                      "MIT",
	"github.com/go-logr/logr":                           "Apache-2.0",
	"github.com/go-logr/stdr":                           "Apache-2.0",
	"github.com/gofrs/flock":                            "BSD-3-Clause",
	"github.com/gogo/protobuf":                          "BSD-3-Clause",
	"github.com/golang/protobuf":                        "BSD-3-Clause",
	"github.com/google/go-cmp":                          "BSD-3-Clause",
	"github.com/google/shlex":                           "Apache-2.0",
	"github.com/google/uuid":                            "BSD-3-Clause",
	"github.com/grpc-ecosystem/grpc-gateway/v2":         "BSD-3-Clause",
	"github.com/in-toto/in-toto-golang":                 "Apache-2.0",
	"github.com/klauspost/compress":                     "BSD-3-Clause AND Apache-2.0 AND MIT",
	"github.com/moby/buildkit":                          "Apache-2.0",
	"github.com/moby/locker":                            "Apache-2.0",
	"github.com/moby/patternmatcher":                    "Apache-2.0",
	"github.com/moby/sys/signal":                        "Apache-2.0",
	"github.com/morikuni/aec":                           "MIT",
	"github.com/opencontainers/go-digest":               "Apache-2.0",
	"github.com/opencontainers/image-spec":              "Apache-2.0",
	"github.com/pkg/errors":                             "BSD-2-Clause",
	"github.com/planetscale/vtprotobuf":                 "BSD-3-Clause",
	"github.com/secure-systems-lab/go-securesystemslib": "MIT",
	"github.com/shibumi/go-pathspec":                    "Apache-2.0",
	"github.com/sirupsen/logrus":                        "MIT",
	"github.com/spf13/cobra":                            "Apache-2.0",
	"github.com/spf13/pflag":                            "BSD-3-Clause",
	"github.com/tonistiigi/fsutil":                      "MIT",
	"github.com/tonistiigi/go-csvvalue":                 "MIT",
	"github.com/tonistiigi/units":                       "MIT",
	"github.com/tonistiigi/vt100":                       "MIT",
	"go.opentelemetry.io/auto/sdk":                      "Apache-2.0",
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc":  "Apache-2.0",
	"go.opentelemetry.io/contrib/instrumentation/net/http/httptrace/otelhttptrace": "Apache-2.0",
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp":                "Apache-2.0",
	"go.opentelemetry.io/otel":                          "Apache-2.0",
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace": "Apache-2.0",
	"go.opentelemetry.io/otel/metric":                   "Apache-2.0",
	"go.opentelemetry.io/otel/sdk":                      "Apache-2.0",
	"go.opentelemetry.io/otel/trace":                    "Apache-2.0",
	"go.opentelemetry.io/proto/otlp":                    "Apache-2.0",
	"golang.org/x/crypto":                               "BSD-3-Clause",
	"golang.org/x/net":                                  "BSD-3-Clause",
	"golang.org/x/sync":                                 "BSD-3-Clause",
	"golang.org/x/sys":                                  "BSD-3-Clause",
	"golang.org/x/term":                                 "BSD-3-Clause",
	"golang.org/x/text":                                 "BSD-3-Clause",
	"golang.org/x/time":                                 "BSD-3-Clause",
	"google.golang.org/genproto/googleapis/api":         "Apache-2.0",
	"google.golang.org/genproto/googleapis/rpc":         "Apache-2.0",
	"google.golang.org/grpc":                            "Apache-2.0",
	"google.golang.org/protobuf":                        "BSD-3-Clause",
}

// testOnly are modules only the tests use (not in the binary), reviewed
// the same way and named in the NOTICE.
var testOnly = map[string]string{
	"github.com/creack/pty": "MIT",
}

// apiSchema says where the inspect types' shapes, the progress display and
// the messages come from.
const apiSchema = "Provenance of what follows docker's CLI and Engine API closely:\n\n" +
	"- The inspect types (internal/apitypes) declare the Engine API's objects with the Go field names,\n" +
	"  field order, value types and JSON tags of moby's api/types package (github.com/moby/moby/api,\n" +
	"  Apache-2.0). That is deliberate: docker's --format templates name those Go fields\n" +
	"  ({{.HostConfig.DNS}}, {{.ID}}), so a command that runs the same templates must present the same\n" +
	"  names. The declarations were written for Micropod; no moby source file was copied, their comments\n" +
	"  and code are Micropod's own, and no Docker or moby package is linked. The conformance suite checks\n" +
	"  them against the docker 29.10.1 CLI.\n" +
	"- The progress display (internal/stream/jsonmessage.go) re-implements the docker CLI's rendering of\n" +
	"  the engine's JSON progress messages (github.com/docker/cli, Apache-2.0) so that the output is the\n" +
	"  same; the code is Micropod's own.\n" +
	"- Error, usage and prompt messages reproduce docker's wording (github.com/docker/cli and\n" +
	"  github.com/moby/moby, Apache-2.0) so that scripts which match docker's output keep working.\n"

func TestNotice(t *testing.T) {
	mods := goList(t, "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}{{end}}{{end}}", ".")
	set := map[string]bool{}
	for _, m := range mods {
		set[m] = true
	}
	var linked []string
	for m := range set {
		linked = append(linked, m)
	}
	sort.Strings(linked)
	for _, m := range linked {
		if _, ok := licences[strings.Fields(m)[0]]; !ok {
			t.Errorf("%s is linked but its licence was not reviewed: add it to licences", m)
		}
	}
	if *updateNotice {
		writeNotice(t, linked)
	}
	notice, err := os.ReadFile("NOTICE")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range linked {
		f := strings.Fields(m)
		if !strings.Contains(string(notice), fmt.Sprintf("%s %s (%s)", f[0], f[1], licences[f[0]])) {
			t.Errorf("NOTICE does not list %s (go test -run TestNotice -update-notice)", m)
		}
	}
}

func writeNotice(t *testing.T, linked []string) {
	var b strings.Builder
	b.WriteString("Micropod's docker command (micropod-docker)\n\n" +
		"Micropod's own program, built from github.com/castlemilk/micropod/dockercli. It contains no part of\n" +
		"Docker's CLI, engine, Compose or Buildx. To build images it links BuildKit's client library\n" +
		"(github.com/moby/buildkit, Apache-2.0, and the modules it requires), because the engine's builder\n" +
		"speaks only BuildKit's protocol; only dockercli/internal/build uses it. It is built with the Go\n" +
		"toolchain and links these third-party modules, whose licences follow:\n\n")
	for _, m := range linked {
		f := strings.Fields(m)
		fmt.Fprintf(&b, "  %s %s (%s)\n", f[0], f[1], licences[f[0]])
	}
	b.WriteString("  The Go standard library and runtime (BSD-3-Clause)\n\n")
	b.WriteString(apiSchema)
	b.WriteString("\nOnly the tests (not the program) use:\n\n")
	var tests []string
	for m := range testOnly {
		tests = append(tests, m)
	}
	sort.Strings(tests)
	for _, m := range tests {
		v := goList(t, "-m", "-f", "{{.Version}}", m)[0]
		fmt.Fprintf(&b, "  %s %s (%s)\n", m, v, testOnly[m])
	}
	for _, m := range linked {
		f := strings.Fields(m)
		dir := goList(t, "-m", "-f", "{{.Dir}}", f[0])[0]
		text := licenceText(t, dir)
		fmt.Fprintf(&b, "\n%s\n%s %s\n%s\n\n%s\n", strings.Repeat("=", 78), f[0], f[1], strings.Repeat("-", 78),
			strings.TrimSpace(text))
	}
	goLicence, err := os.ReadFile(filepath.Join(runtime.GOROOT(), "LICENSE"))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(&b, "\n%s\nThe Go standard library and runtime\n%s\n\n%s\n", strings.Repeat("=", 78),
		strings.Repeat("-", 78), strings.TrimSpace(string(goLicence)))
	if err := os.WriteFile("NOTICE", []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func licenceText(t *testing.T, dir string) string {
	for _, name := range []string{"LICENSE", "LICENSE.txt", "LICENSE.md", "COPYING"} {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			return string(data)
		}
	}
	t.Fatalf("no licence file in %s", dir)
	return ""
}
