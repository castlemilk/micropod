package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The helper the seed pod runs: this same binary (static, CGO_ENABLED=0),
// bound read-only at seedHelperPath and started as `seed-helper run`. It runs
// as uid 64000 with a read-only root filesystem, no network but the engine's
// relay on loopback (modules batches), and no capability. It reads its
// request (data the engine wrote), runs the pinned toolchain's go command
// with an environment it builds from nothing, and writes a summary. It never
// runs a shell, never runs module code (go list, go test -c -o /dev/null and
// go vet only: nothing is executed, generated or tested), and passes every
// package and module path to the go command after "--".

const (
	seedHelperCommand = "seed-helper"
	seedHelperPath    = "/seed/bin/micropod-seed"
	seedRelayAddr     = "127.0.0.1:7677"
	seedMainModule    = "micropod.seed/m"
)

type seedHelperRequest struct {
	Kind        string       `json:"kind"`
	Config      string       `json:"config"`
	GoDirective string       `json:"goDirective,omitempty"`
	Requires    []modRequire `json:"requires,omitempty"`
	Packages    []string     `json:"packages,omitempty"`
	MaxPackages int          `json:"maxPackages"`
	CPUs        int          `json:"cpus"`
}

type seedHelperResult struct {
	GoVersion      string         `json:"goVersion,omitempty"`
	Selected       int            `json:"selected"`
	Compiled       int            `json:"compiled"`
	Dropped        map[string]int `json:"dropped,omitempty"`
	FailedPackages []string       `json:"failedPackages,omitempty"`
	// Errors: the first few package errors go list reported.
	Errors   []string `json:"errors,omitempty"`
	ListExit int      `json:"listExit"`
	TestExit int      `json:"testExit"`
	VetExit  int      `json:"vetExit"`
	Seconds  float64  `json:"seconds"`
	Error    string   `json:"error,omitempty"`
}

// runSeedHelper is main for `seed-helper run`.
func runSeedHelper(args []string) int {
	if len(args) != 1 || args[0] != "run" {
		fmt.Fprintln(os.Stderr, "usage: seed-helper run")
		return 2
	}
	begin := time.Now()
	var res seedHelperResult
	defer func() {
		res.Seconds = time.Since(begin).Seconds()
		b, _ := json.Marshal(res)
		_ = os.WriteFile("/seed/out/result.json", b, 0644)
	}()
	b, err := readLimited("/seed/in/request.json", 4<<20)
	var req seedHelperRequest
	if err == nil {
		err = json.Unmarshal(b, &req)
	}
	if err != nil {
		res.Error = "request: " + err.Error()
		return 1
	}
	if err := seedHelperRun(req, &res, "/seed/work"); err != nil {
		res.Error = err.Error()
		return 1
	}
	return 0
}

func readLimited(p string, limit int64) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit))
}

// seedEnv is the exact environment of every go command of a seed.
func seedEnv(req seedHelperRequest, path string) []string {
	cgo := "1"
	if req.Config == sealedConfigCgo0 {
		cgo = "0"
	}
	flags := "-trimpath"
	if req.Config == sealedConfigNoTrimpath {
		flags = ""
	}
	proxy, sumdb, modcache := "off", "off", "/seed/home/gomod"
	if req.Kind == "modules" {
		flags = strings.TrimSpace(flags + " -mod=mod")
		proxy, sumdb, modcache = "http://"+seedRelayAddr+"/go", "sum.golang.org", "/go/pkg/mod"
	}
	cpus := req.CPUs
	if cpus < 1 {
		cpus = 1
	}
	return []string{
		"PATH=" + path, "HOME=/seed/home", "TMPDIR=/tmp",
		"GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOTELEMETRY=off",
		"GOCACHE=/seed/gocache", "GOMODCACHE=" + modcache, "GOMAXPROCS=" + strconv.Itoa(cpus),
		"CGO_ENABLED=" + cgo, "GOFLAGS=" + flags,
		"GOPROXY=" + proxy, "GOSUMDB=" + sumdb, "GOVCS=*:off",
	}
}

type goListPackage struct {
	ImportPath   string
	Name         string
	Dir          string
	Standard     bool
	GoFiles      []string
	CgoFiles     []string
	SwigFiles    []string
	SwigCXXFiles []string
	SFiles       []string
	HFiles       []string
	Deps         []string
	Module       *struct {
		Path, Version string
		Main          bool
		Replace       *struct{ Path, Version string }
	}
	Error      *struct{ Err string }
	DepsErrors []json.RawMessage
}

type goListModule struct {
	Path, Version string
	Main          bool
}

var internalPath = regexp.MustCompile(`(^|/)internal(/|$)`)

var goReleaseVersion = regexp.MustCompile(`^go(1\.[0-9]+(\.[0-9]+)?)$`)

func seedHelperRun(req seedHelperRequest, res *seedHelperResult, work string) error {
	goBin, err := lookPathIn("go", os.Getenv("PATH"))
	if err != nil {
		return err
	}
	env := seedEnv(req, os.Getenv("PATH"))
	if err := os.MkdirAll(work, 0755); err != nil {
		return err
	}
	run := func(stdout io.Writer, args ...string) (int, []byte) {
		cmd := exec.Command(goBin, args...)
		cmd.Dir, cmd.Env, cmd.Stdout = work, env, stdout
		var stderr seedTail
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			code = -1
		}
		return code, stderr.Bytes()
	}
	var out bytes.Buffer
	if code, _ := run(&out, "env", "GOVERSION"); code == 0 {
		res.GoVersion = strings.TrimSpace(out.String())
	}
	drop := func(why string) {
		if res.Dropped == nil {
			res.Dropped = map[string]int{}
		}
		res.Dropped[why]++
	}
	var want []string
	var listFailed []string
	switch req.Kind {
	case "std":
		mod := "module micropod.seed/std\n"
		if v := goReleaseVersion.FindStringSubmatch(res.GoVersion); v != nil {
			mod += "\ngo " + v[1] + "\n"
		}
		if err := os.WriteFile(filepath.Join(work, "go.mod"), []byte(mod), 0644); err != nil {
			return err
		}
		pkgs, code, err := goList(goBin, work, env, "list", "-e", "-json", "std")
		res.ListExit = code
		if err != nil {
			return err
		}
		for _, p := range pkgs {
			switch {
			case p.Error != nil:
				drop("error")
			case internalPath.MatchString(p.ImportPath) || strings.HasPrefix(p.ImportPath, "vendor/"):
			default:
				want = append(want, p.ImportPath)
			}
		}
	case "modules":
		if err := os.WriteFile(filepath.Join(work, "go.mod"), seedGoModFile(req), 0644); err != nil {
			return err
		}
		args := append([]string{"list", "-e", "-deps", "-json", "--"}, req.Packages...)
		pkgs, code, err := goList(goBin, work, env, args...)
		res.ListExit = code
		if err != nil {
			return err
		}
		// If an uncached transitive .mod 404 (e.g. a Windows-only or test-only
		// transitive dep not downloaded by Linux CI) poisoned unrelated packages
		// during MVS graph loading, drop the offending culprit module(s) from the
		// synthetic go.mod and retry go list once so all unaffected packages
		// still resolve and publish into the sealed store.
		if culprits := transitiveMod404Culprits(pkgs, req.Requires); len(culprits) > 0 {
			prunedReq := req
			prunedReq.Requires = filterRequiresOut(req.Requires, culprits)
			if len(prunedReq.Requires) > 0 && len(prunedReq.Requires) < len(req.Requires) {
				if err := os.WriteFile(filepath.Join(work, "go.mod"), seedGoModFile(prunedReq), 0644); err == nil {
					if retryPkgs, retryCode, retryErr := goList(goBin, work, env, args...); retryErr == nil {
						pkgs, code = retryPkgs, retryCode
						res.ListExit = code
						req = prunedReq
					}
				}
			}
		}
		var mods bytes.Buffer
		run(&mods, "list", "-e", "-m", "-json", "all")
		buildList := map[string]string{}
		for d := json.NewDecoder(&mods); ; {
			var m goListModule
			if err := d.Decode(&m); err != nil {
				break
			}
			if !m.Main {
				buildList[m.Path] = m.Version
			}
		}
		reqSet := make(map[string]bool, len(req.Packages))
		for _, p := range req.Packages {
			reqSet[p] = true
		}
		for _, p := range pkgs {
			if p.Error != nil || len(p.DepsErrors) > 0 {
				if p.Error != nil && len(res.Errors) < 8 {
					e := p.ImportPath + ": " + p.Error.Err
					if len(e) > 300 {
						e = e[:300]
					}
					res.Errors = append(res.Errors, e)
				}
				if reqSet[p.ImportPath] && !contains(listFailed, p.ImportPath) && len(listFailed) < 50 {
					listFailed = append(listFailed, p.ImportPath)
				}
			}
		}
		want = seedSelect(req, pkgs, buildList, drop)
	default:
		return fmt.Errorf("unknown kind %q", req.Kind)
	}
	if max := req.MaxPackages; max > 0 && len(want) > max {
		for range want[max:] {
			drop("over-limit")
		}
		want = want[:max]
	}
	res.Selected = len(want)
	if len(want) == 0 {
		res.FailedPackages = listFailed
		return nil
	}
	if err := writeSeedPackage(work, want); err != nil {
		return err
	}
	test := []string{"test", "-c", "-o", "/dev/null"}
	if req.Config == sealedConfigRace {
		test = append(test, "-race")
	}
	code, stderr := run(io.Discard, append(test, ".")...)
	res.TestExit = code
	compileFailed := failedPackages(stderr)
	code, stderr = run(io.Discard, "vet", ".")
	res.VetExit = code
	for _, p := range failedPackages(stderr) {
		if !contains(compileFailed, p) && len(compileFailed) < 50 {
			compileFailed = append(compileFailed, p)
		}
	}
	res.Compiled = max(0, res.Selected-len(compileFailed))
	res.FailedPackages = compileFailed
	for _, p := range listFailed {
		if !contains(res.FailedPackages, p) && len(res.FailedPackages) < 50 {
			res.FailedPackages = append(res.FailedPackages, p)
		}
	}
	return nil
}

// seedGoModFile is the batch's main module: the reader's go directive and
// requirements (preserving // indirect markers so Go 1.17+ lazy module graph
// pruning does not eagerly fetch uncached transitive .mod files), nothing else
// (no replace, exclude, toolchain, godebug, tool or comment of the reader's).
func seedGoModFile(req seedHelperRequest) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "module %s\n\ngo %s\n", seedMainModule, req.GoDirective)
	if len(req.Requires) > 0 {
		b.WriteString("\nrequire (\n")
		for _, r := range req.Requires {
			if r.Indirect {
				fmt.Fprintf(&b, "\t%s %s // indirect\n", r.Path, r.Version)
			} else {
				fmt.Fprintf(&b, "\t%s %s\n", r.Path, r.Version)
			}
		}
		b.WriteString(")\n")
	}
	return b.Bytes()
}

var transitiveMod404Re = regexp.MustCompile(`([^\s:]+@[^\s:]+)\s+requires\s+[^\s:]+@[^\s:]+:\s+reading\s+http://[^:\s]+:\d+/go/[^\s]+\.mod:\s+404\b`)

// transitiveMod404Culprits extracts "<module>@<version>" keys from go list
// errors where an uncached transitive .mod 404 poisoned MVS module graph
// loading, keeping only culprits that appear in reqs.
func transitiveMod404Culprits(pkgs []goListPackage, reqs []modRequire) map[string]bool {
	if len(pkgs) == 0 || len(reqs) == 0 {
		return nil
	}
	reqSet := make(map[string]bool, len(reqs))
	for _, r := range reqs {
		reqSet[r.Path+"@"+r.Version] = true
	}
	var culprits map[string]bool
	for _, p := range pkgs {
		if p.Error == nil || !strings.Contains(p.Error.Err, "404") || !strings.Contains(p.Error.Err, ".mod:") {
			continue
		}
		for _, m := range transitiveMod404Re.FindAllStringSubmatch(p.Error.Err, -1) {
			if reqSet[m[1]] {
				if culprits == nil {
					culprits = map[string]bool{}
				}
				culprits[m[1]] = true
			}
		}
	}
	return culprits
}

func filterRequiresOut(reqs []modRequire, drop map[string]bool) []modRequire {
	out := make([]modRequire, 0, len(reqs))
	for _, r := range reqs {
		if !drop[r.Path+"@"+r.Version] {
			out = append(out, r)
		}
	}
	return out
}

// seedSelect picks the packages a modules batch imports: each requested
// package `go list` resolved without error, from a module at the version the
// build list selected and the reader's go.mod requires (no replace), that
// is not a command, not internal or vendored, and whose whole closure is
// free of third-party cgo, SWIG and assembly that includes a file by an
// absolute path or through "..". Everything in that closure is then compiled
// as a dependency.
func seedSelect(req seedHelperRequest, pkgs []goListPackage, buildList map[string]string, drop func(string)) []string {
	required := map[string]string{}
	for _, r := range req.Requires {
		required[r.Path] = r.Version
	}
	byPath := map[string]*goListPackage{}
	for i := range pkgs {
		byPath[pkgs[i].ImportPath] = &pkgs[i]
	}
	verdict := map[string]string{}
	var check func(p *goListPackage) string
	check = func(p *goListPackage) string {
		if v, ok := verdict[p.ImportPath]; ok {
			return v
		}
		why := ""
		switch {
		case p.Error != nil || len(p.DepsErrors) > 0:
			why = "error"
		case p.Standard:
		case p.Module == nil || p.Module.Main:
			why = "main-module"
		case p.Module.Replace != nil:
			why = "replaced"
		case buildList[p.Module.Path] != p.Module.Version:
			why = "version"
		case required[p.Module.Path] != "" && required[p.Module.Path] != p.Module.Version:
			why = "version"
		case len(p.CgoFiles) > 0:
			why = "cgo"
		case len(p.SwigFiles) > 0 || len(p.SwigCXXFiles) > 0:
			why = "swig"
		case unsafeIncludes(p):
			why = "include"
		}
		verdict[p.ImportPath] = why
		return why
	}
	var want []string
	for _, path := range req.Packages {
		p := byPath[path]
		if p == nil {
			drop("not-listed")
			continue
		}
		switch {
		case p.Standard:
			continue
		case p.Error != nil:
			drop("error")
			continue
		case p.Name == "main":
			drop("command")
			continue
		case len(p.GoFiles) == 0:
			drop("no-go-files")
			continue
		case internalPath.MatchString(path) || strings.Contains(path, "/vendor/"):
			// Compiled as a dependency of the packages that import it.
			continue
		}
		why := check(p)
		for _, d := range p.Deps {
			if why != "" {
				break
			}
			dp := byPath[d]
			if dp == nil {
				why = "dependency-missing"
			} else if w := check(dp); w != "" {
				why = "dependency-" + w
			}
		}
		if why != "" {
			drop(why)
			continue
		}
		want = append(want, path)
	}
	sort.Strings(want)
	return want
}

var includeLine = regexp.MustCompile(`^\s*#\s*include\s*[<"]([^>"]*)[>"]`)

// unsafeIncludes reports whether an assembly or header file of the package
// includes a file by an absolute path or a path through "..": its content
// would then be whatever that file holds on the machine that compiles it,
// which the action ID does not hash.
func unsafeIncludes(p *goListPackage) bool {
	for _, name := range append(append([]string{}, p.SFiles...), p.HFiles...) {
		b, err := readLimited(filepath.Join(p.Dir, name), 4<<20)
		if err != nil {
			return true
		}
		s := bufio.NewScanner(bytes.NewReader(b))
		s.Buffer(make([]byte, 64<<10), 1<<20)
		for s.Scan() {
			m := includeLine.FindStringSubmatch(s.Text())
			if m == nil {
				continue
			}
			inc := m[1]
			if strings.HasPrefix(inc, "/") || inc == ".." || strings.HasPrefix(inc, "../") || strings.Contains(inc, "/../") || strings.HasSuffix(inc, "/..") {
				return true
			}
		}
	}
	return false
}

func writeSeedPackage(work string, pkgs []string) error {
	var b bytes.Buffer
	b.WriteString("package seed\n\nimport (\n")
	for _, p := range pkgs {
		fmt.Fprintf(&b, "\t_ %q\n", p)
	}
	b.WriteString(")\n")
	if err := os.WriteFile(filepath.Join(work, "seed.go"), b.Bytes(), 0644); err != nil {
		return err
	}
	// A test file, so that go test -c also compiles the test main's own
	// packages (testing/internal/testdeps, internal/fuzz); -c builds the
	// test binary and never runs it.
	return os.WriteFile(filepath.Join(work, "seed_test.go"), []byte("package seed\n\nimport \"testing\"\n\nfunc TestSeed(t *testing.T) {}\n"), 0644)
}

func goList(goBin, work string, env []string, args ...string) ([]goListPackage, int, error) {
	cmd := exec.Command(goBin, args...)
	cmd.Dir, cmd.Env = work, env
	var stderr seedTail
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, -1, err
	}
	if err := cmd.Start(); err != nil {
		return nil, -1, err
	}
	var pkgs []goListPackage
	d := json.NewDecoder(bufio.NewReaderSize(stdout, 1<<20))
	for {
		var p goListPackage
		if err := d.Decode(&p); err != nil {
			break
		}
		pkgs = append(pkgs, p)
		if len(pkgs) > 200000 {
			break
		}
	}
	io.Copy(io.Discard, stdout)
	err = cmd.Wait()
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		return nil, -1, err
	}
	return pkgs, code, nil
}

// failedPackages are the packages go named in "# <package>" lines.
func failedPackages(stderr []byte) []string {
	var out []string
	for _, line := range strings.Split(string(stderr), "\n") {
		rest, ok := strings.CutPrefix(line, "# ")
		if !ok {
			continue
		}
		pkg, _, _ := strings.Cut(rest, " ")
		if pkg != "" && !contains(out, pkg) && len(out) < 50 {
			out = append(out, pkg)
		}
	}
	return out
}

// seedTail keeps the last 256 KiB written to it.
type seedTail struct{ b []byte }

func (t *seedTail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 256<<10 {
		t.b = t.b[len(t.b)-256<<10:]
	}
	return len(p), nil
}

func (t *seedTail) Bytes() []byte { return t.b }

func lookPathIn(name, path string) (string, error) {
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("no %s on PATH %q", name, path)
}
