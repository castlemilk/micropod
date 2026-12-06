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
	"github.com/distribution/reference":   "Apache-2.0",
	"github.com/docker/go-units":          "Apache-2.0",
	"github.com/opencontainers/go-digest": "Apache-2.0",
	"github.com/spf13/cobra":              "Apache-2.0",
	"github.com/spf13/pflag":              "BSD-3-Clause",
	"golang.org/x/sys":                    "BSD-3-Clause",
	"golang.org/x/term":                   "BSD-3-Clause",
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
		"Docker's CLI, engine, Compose or Buildx. It is built with the Go toolchain and links these\n" +
		"third-party modules, whose licences follow:\n\n")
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
