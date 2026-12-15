package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tasks "github.com/containerd/containerd/api/services/tasks/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"
)

// --ip and compose's ipv4_address reserve the address asked for, on the
// primary network and on another; one in use is a conflict and one outside
// the network a bad request.
func TestStaticEndpointAddresses(t *testing.T) {
	f := newDockerEndpointFixture(t)
	body := `{"Image":"alpine","HostConfig":{"NetworkMode":"primary"},"NetworkingConfig":{"EndpointsConfig":{
		"primary":{"IPAMConfig":{"IPv4Address":"10.90.1.5"},"Aliases":["one"],"DNSNames":["computed"],"Links":null},
		"secondary":{"IPAMConfig":{"IPv4Address":"10.90.2.6"}}}}}`
	spec, err := parseDockerConfig([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	_, ip, secondary, err := f.selectNetwork(&spec)
	if err != nil || ip != "10.90.1.5" || len(secondary) != 1 || secondary[0].IP != "10.90.2.6" {
		t.Fatalf("primary %s secondary %+v: %v", ip, secondary, err)
	}
	for _, tc := range []struct {
		ip   string
		code int
	}{{"10.90.1.2", http.StatusConflict}, {"10.90.1.1", http.StatusBadRequest}, {"10.90.9.9", http.StatusBadRequest}} {
		spec, err := parseDockerConfig([]byte(`{"Image":"alpine","HostConfig":{"NetworkMode":"primary"},"NetworkingConfig":{"EndpointsConfig":{"primary":{"IPAMConfig":{"IPv4Address":"` + tc.ip + `"}}}}}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := f.selectNetwork(&spec); apiCode(err) != tc.code {
			t.Errorf("asking for %s: %v, want %d", tc.ip, err, tc.code)
		}
	}
	if _, err := parseDockerConfig([]byte(`{"Image":"alpine","NetworkingConfig":{"EndpointsConfig":{"bridge":{"IPAMConfig":{"IPv4Address":"10.88.0.9"}}}}}`)); err == nil || !strings.Contains(err.Error(), "user configured subnets") {
		t.Errorf("a static address on the default network: %v", err)
	}
}

// The docker ps filters dockerd has past label, name, id, status, ancestor
// and network.
func TestListFilters(t *testing.T) {
	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	now := time.Now()
	mk := func(id byte, phase string, exit int32, created time.Duration) *dockerContainer {
		c := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat(string(id), 64), Name: "c" + string(id), Phase: phase, Exit: exit, Created: now.Add(created)}, changed: make(chan struct{})}
		s.containers[c.ID] = c
		return c
	}
	a := mk('a', "exited", 0, -3*time.Minute)
	b := mk('b', "exited", 3, -2*time.Minute)
	c := mk('c', "running", 0, -time.Minute)
	c.Health = &dockerHealthState{Status: "healthy"}
	c.Config.HostConfig.Mounts = []dockerMount{{Type: "volume", Source: "pgdata", Target: "/var/lib/postgresql/data"}}
	c.Config.HostConfig.PortBindings = portMap{"5432/tcp": {{HostPort: "15432"}}}
	c.Ports = portMap{"5432/tcp": {{HostIP: "0.0.0.0", HostPort: "15432"}}}
	match := func(raw string) []string {
		t.Helper()
		filters, err := dockerFilterValues(raw, []string{"name", "ancestor", "network"},
			[]string{"label", "name", "id", "status", "ancestor", "network", "exited", "health", "volume", "before", "since", "publish", "expose", "is-task"})
		if err != nil {
			t.Fatal(err)
		}
		f, err := s.parseListFilters(t.Context(), filters)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		var names []string
		for _, x := range []*dockerContainer{a, b, c} {
			if f.matches(x) {
				names = append(names, x.Name)
			}
		}
		return names
	}
	for raw, want := range map[string][]string{
		`{"exited":["3"]}`:                        {"cb"},
		`{"exited":["0"]}`:                        {"ca"},
		`{"health":["healthy"]}`:                  {"cc"},
		`{"health":["none"]}`:                     {"ca", "cb"},
		`{"volume":["pgdata"]}`:                   {"cc"},
		`{"volume":["/var/lib/postgresql/data"]}`: {"cc"},
		`{"before":["cb"]}`:                       {"ca"},
		`{"since":["cb"]}`:                        {"cc"},
		`{"publish":["15432"]}`:                   {"cc"},
		`{"publish":["15430-15435/tcp"]}`:         {"cc"},
		`{"expose":["5432/tcp"]}`:                 {"cc"},
		`{"is-task":["true"]}`:                    nil,
		`{"is-task":["false"]}`:                   {"ca", "cb", "cc"},
	} {
		if got := match(raw); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
	}
	for _, bad := range []string{`{"exited":["x"]}`, `{"health":["sick"]}`, `{"publish":["80-x"]}`} {
		filters, _ := dockerFilterValues(bad, nil, []string{"exited", "health", "publish"})
		if _, err := s.parseListFilters(t.Context(), filters); apiCode(err) != 400 {
			t.Errorf("%s: %v, want 400", bad, err)
		}
	}
}

// compose and testcontainers upload files as tars with absolute names, and
// testcontainers compresses them with gzip.
func TestArchiveUploadsAsDockerdReadsThem(t *testing.T) {
	for raw, want := range map[string]string{"/etc/app.conf": "etc/app.conf", "/": ".", "run/secrets/db": "run/secrets/db", "./x": "x"} {
		if got, err := archiveEntryPath(raw); err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", raw, got, err, want)
		}
	}
	for _, bad := range []string{"", "../x", "/a/../../b", "a\x00b"} {
		if _, err := archiveEntryPath(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	var plain bytes.Buffer
	tw := tar.NewWriter(&plain)
	tw.WriteHeader(&tar.Header{Name: "/tmp/in.txt", Mode: 0644, Size: 3})
	tw.Write([]byte("hi\n"))
	tw.Close()
	var zipped bytes.Buffer
	z := gzip.NewWriter(&zipped)
	z.Write(plain.Bytes())
	z.Close()
	for name, body := range map[string][]byte{"tar": plain.Bytes(), "gzip": zipped.Bytes()} {
		r, err := decompressedArchive(bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		h, err := tar.NewReader(r).Next()
		if err != nil || h.Name != "/tmp/in.txt" {
			t.Errorf("%s: %v %v", name, h, err)
		}
	}
	if _, err := decompressedArchive(bytes.NewReader([]byte{0xfd, '7', 'z', 'X', 'Z', 0, 1, 2})); err == nil || !strings.Contains(err.Error(), "xz") {
		t.Errorf("xz: %v", err)
	}
}

// docker export names its entries relative to the root, without the root.
func TestExportTarNames(t *testing.T) {
	var in bytes.Buffer
	tw := tar.NewWriter(&in)
	for _, h := range []*tar.Header{
		{Name: "./", Typeflag: tar.TypeDir, Mode: 0755},
		{Name: "./bin/", Typeflag: tar.TypeDir, Mode: 0755},
		{Name: "./bin/sh", Typeflag: tar.TypeReg, Mode: 0755, Size: 2},
		{Name: "./bin/ash", Typeflag: tar.TypeLink, Linkname: "./bin/sh"},
	} {
		tw.WriteHeader(h)
		if h.Size > 0 {
			tw.Write([]byte("#!"))
		}
	}
	tw.Close()
	var out bytes.Buffer
	if err := relativeTar(bufio.NewWriter(&out), &in); err != nil {
		t.Fatal(err)
	}
	r := tar.NewReader(&out)
	var names []string
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name+">"+h.Linkname)
	}
	if !slices.Equal(names, []string{"bin/>", "bin/sh>", "bin/ash>bin/sh"}) {
		t.Errorf("entries %q", names)
	}
}

// docker diff from an overlay upper directory: whiteouts are deletions,
// paths the image has are changes, others additions.
func TestOverlayChanges(t *testing.T) {
	needRoot(t)
	lower, upper := t.TempDir(), t.TempDir()
	for _, d := range []string{"etc", "usr/bin"} {
		os.MkdirAll(filepath.Join(lower, d), 0755)
	}
	os.WriteFile(filepath.Join(lower, "etc/motd"), []byte("hi"), 0644)
	os.WriteFile(filepath.Join(lower, "etc/os-release"), []byte("x"), 0644)
	os.MkdirAll(filepath.Join(upper, "etc"), 0755)
	os.WriteFile(filepath.Join(upper, "etc/os-release"), []byte("y"), 0644)
	if err := unix.Mknod(filepath.Join(upper, "etc/motd"), unix.S_IFCHR, 0); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(upper, "sweep"), 0755)
	os.WriteFile(filepath.Join(upper, "sweep/new"), []byte("x"), 0644)
	os.WriteFile(filepath.Join(upper, "etc/hosts"), []byte("runtime's"), 0644)
	changes, err := overlayChanges(upper, []string{lower})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range changes {
		got = append(got, fmt.Sprintf("%d %s", c.Kind, c.Path))
	}
	slices.Sort(got)
	if want := []string{"0 /etc", "0 /etc/os-release", "1 /sweep", "1 /sweep/new", "2 /etc/motd"}; !slices.Equal(got, want) {
		t.Errorf("changes %q, want %q", got, want)
	}
}

func TestTopHelpers(t *testing.T) {
	out := []byte("  PID  PPID COMMAND\n    1     0 sleep 300\n   42     1 sh -c echo hi\n  900     1 not-ours\n")
	titles, rows, err := filterPSOutput(out, []int{1, 42})
	if err != nil || !slices.Equal(titles, []string{"PID", "PPID", "COMMAND"}) || len(rows) != 2 || rows[1][2] != "sh -c echo hi" {
		t.Errorf("titles %q rows %q %v", titles, rows, err)
	}
	if _, _, err := filterPSOutput([]byte("USER COMMAND\nroot x\n"), []int{1}); apiCode(err) != 400 {
		t.Errorf("no PID column: %v", err)
	}
	rows2 := topRows([]int{os.Getpid()})
	if len(rows2) != 1 || rows2[0][1] != fmt.Sprint(os.Getpid()) || rows2[0][7] == "" {
		t.Errorf("our own process as ps -ef prints it: %q", rows2)
	}
	cols, ok := parseTopFormatArgs([]string{"-o", "pcpu,rss,etime,comm"})
	if !ok || len(cols) != 4 {
		t.Fatalf("parseTopFormatArgs(-o pcpu,rss,etime,comm) = %v, %v", cols, ok)
	}
	fmtTitles, fmtRows := topFormatRows([]int{os.Getpid()}, cols)
	if !slices.Equal(fmtTitles, []string{"%CPU", "RSS", "ELAPSED", "COMMAND"}) {
		t.Fatalf("titles = %q, want [%%CPU RSS ELAPSED COMMAND]", fmtTitles)
	}
	if len(fmtRows) != 1 || len(fmtRows[0]) != 4 || fmtRows[0][3] == "" {
		t.Fatalf("rows = %q, want 1 row of 4 populated columns", fmtRows)
	}
	if _, ok := parseTopFormatArgs([]string{"-o", "unknown_col"}); ok {
		t.Fatal("unknown column should fall back to ps")
	}
}

// docker update keeps the new limits and restart policy in the record; a
// child of a delegated socket gets at most its owner's.
func TestUpdateContainer(t *testing.T) {
	s, c := startFixture(t, '9', "exited")
	useEngineGate(t)
	owner := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("7", 64), Name: "owner", Phase: "running"}, changed: make(chan struct{})}
	owner.Config.HostConfig.Memory = 256 << 20
	s.containers[owner.ID] = owner
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("POST", "/v1.47/containers/"+c.Name+"/update", strings.NewReader(`{"Memory":134217728,"NanoCpus":500000000,"PidsLimit":100,"RestartPolicy":{"Name":"on-failure","MaximumRetryCount":3},"MemorySwap":268435456,"BlkioWeight":0}`)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"Warnings":[]`) {
		t.Fatalf("update answered %d %s", rec.Code, rec.Body)
	}
	h := c.Config.HostConfig
	if h.Memory != 128<<20 || h.NanoCpus != 5e8 || *h.PidsLimit != 100 || h.RestartPolicy != (dockerRestartPolicy{"on-failure", 3}) {
		t.Fatalf("after the update %+v", h)
	}
	var saved dockerRecord
	b, _ := os.ReadFile(filepath.Join(c.dir(), "state"))
	if json.Unmarshal(b, &saved) != nil || saved.Config.HostConfig.Memory != 128<<20 {
		t.Fatal("the record does not keep the update")
	}
	for body, want := range map[string]string{`{"BlkioWeight":300}`: "BlkioWeight", `{"Privileged":true}`: "--privileged", `{"RestartPolicy":{"Name":"nope"}}`: "unknown policy"} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("POST", "/containers/"+c.Name+"/update", strings.NewReader(body)))
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	c.CreatedBy = owner.ID
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("POST", "/containers/"+c.Name+"/update", strings.NewReader(`{"Memory":1073741824}`)))
	if rec.Code != 200 || c.Config.HostConfig.Memory != 256<<20 {
		t.Errorf("a child's update above its owner's memory: %d, memory %d", rec.Code, c.Config.HostConfig.Memory)
	}
}

// Pause and unpause refuse a container that is not running, or not
// paused; exec refuses a paused one, and a paused one shows as such.
func TestPauseStates(t *testing.T) {
	s, c := startFixture(t, '6', "exited")
	useEngineGate(t)
	s.node.execTasks = nopTasks{}
	for _, op := range []string{"pause", "unpause"} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("POST", "/containers/"+c.Name+"/"+op, nil))
		if rec.Code != 409 || !strings.Contains(rec.Body.String(), "is not running") {
			t.Errorf("%s of a stopped container: %d %s", op, rec.Code, rec.Body)
		}
	}
	s.mu.Lock()
	c.Phase, c.RuntimeID, c.paused = "running", "runtime", true
	s.mu.Unlock()
	if c.dockerStatus() != "paused" || !strings.HasSuffix(c.dockerListStatus(time.Now()), "(Paused)") {
		t.Errorf("status %q %q", c.dockerStatus(), c.dockerListStatus(time.Now()))
	}
	if c.inspect()["State"].(map[string]any)["Paused"] != true {
		t.Error("inspect: State.Paused")
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("POST", "/containers/"+c.Name+"/pause", nil))
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "already paused") {
		t.Errorf("pausing a paused container: %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("POST", "/containers/"+c.Name+"/exec", strings.NewReader(`{"Cmd":["true"]}`)))
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "is paused, unpause the container before exec") {
		t.Errorf("exec into a paused container: %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("POST", "/containers/"+c.Name+"/unpause", nil))
	if rec.Code != 204 || c.paused {
		t.Errorf("unpause: %d %s", rec.Code, rec.Body)
	}
	s.mu.Lock()
	c.Phase, c.RuntimeID = "exited", ""
	s.mu.Unlock()
}

// The routes that stay unavailable say so by name.
func TestUnavailableContainerRoutesNameThemselves(t *testing.T) {
	s, c := startFixture(t, '4', "exited")
	useEngineGate(t)
	for _, tc := range []struct{ method, path, want string }{
		{"POST", "/commit?container=" + c.Name, "docker commit is not available"},
		{"GET", "/containers/" + c.Name + "/attach/ws", "WebSocket attach is not available"},
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != 501 || !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, rec.Code, rec.Body)
		}
	}
	// A family socket does not serve commit, and says why as the host's does.
	rec := httptest.NewRecorder()
	delegatedAPI{s}.ServeHTTP(rec, httptest.NewRequest("POST", "/v1.47/commit?container=x", nil).WithContext(withViewer(context.Background(), c.ID)))
	if rec.Code != 501 || !strings.Contains(rec.Body.String(), "docker commit is not available") {
		t.Errorf("commit on a family socket: %d %s", rec.Code, rec.Body)
	}
	// A container never started has no changes.
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/containers/"+c.Name+"/changes", nil))
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("changes of a container never started: %d %s", rec.Code, rec.Body)
	}
}

func TestImageListReferenceTrimsTags(t *testing.T) {
	f := dockerImageListFilters{references: []string{"app"}}
	row := map[string]any{"RepoTags": []string{"docker.io/library/alpine:3.20", "docker.io/library/app:1"}}
	f.trimTags(row)
	if got := row["RepoTags"].([]string); !slices.Equal(got, []string{"docker.io/library/app:1"}) {
		t.Errorf("tags %q", got)
	}
}

func TestExecUserInTheProcess(t *testing.T) {
	e := &dockerExec{user: &dockerExecUser{UID: 1000, GID: 1000}}
	process := map[string]json.RawMessage{"user": json.RawMessage(`{"uid":0,"gid":0,"additionalGids":[0,10]}`)}
	if err := e.applyProcessOverrides(process); err != nil || string(process["user"]) != `{"uid":1000,"gid":1000}` {
		t.Errorf("user %s %v", process["user"], err)
	}
}

// nopTasks answers containerd's pause and resume.
type nopTasks struct{ tasks.TasksClient }

func (nopTasks) Pause(context.Context, *tasks.PauseTaskRequest, ...grpc.CallOption) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

func (nopTasks) Resume(context.Context, *tasks.ResumeTaskRequest, ...grpc.CallOption) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

// A container process that exited after CRI named it (its /proc entry gone)
// is a container no longer running, which top and update answer as Docker
// does for a stopped one, not a 500 naming /proc; a process in another
// cgroup is still refused.
func TestProcessCgroupOfAnExitedProcess(t *testing.T) {
	proc := t.TempDir()
	id := strings.Repeat("a", 64)
	if err := os.MkdirAll(filepath.Join(proc, "41"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "41", "cgroup"), []byte("0::/k8s.io/"+id+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if cg, err := processCgroup(proc, 41, id); err != nil || cg != "/k8s.io/"+id {
		t.Errorf("a live process: %q %v", cg, err)
	}
	if _, err := processCgroup(proc, 42, id); !errors.Is(err, errProcessGone) {
		t.Errorf("a process whose /proc entry is gone: %v, want errProcessGone", err)
	}
	if _, err := processCgroup(proc, 41, strings.Repeat("b", 64)); err == nil || errors.Is(err, errProcessGone) {
		t.Errorf("a process in another container's cgroup: %v", err)
	}
	// top of a cgroup that went with its process.
	if _, err := cgroupPIDs(filepath.Join(proc, "gone")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("cgroupPIDs of a removed cgroup: %v, want fs.ErrNotExist", err)
	}
}
