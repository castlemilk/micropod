package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/grpc"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// archiveEtcRuntime answers CRI's ContainerStatus for one runtime container
// whose process is pid.
type archiveEtcRuntime struct {
	cri.RuntimeServiceClient
	id  string
	pid int
}

func (r archiveEtcRuntime) ContainerStatus(_ context.Context, req *cri.ContainerStatusRequest, _ ...grpc.CallOption) (*cri.ContainerStatusResponse, error) {
	return &cri.ContainerStatusResponse{Status: &cri.ContainerStatus{Id: r.id},
		Info: map[string]string{"info": `{"pid":` + strconv.Itoa(r.pid) + `}`}}, nil
}

// archiveEtcGet is a GET (and a HEAD) of path out of c's archive: the
// status, the one tar entry's name and content, and the stat header's name.
func archiveEtcGet(t *testing.T, s *dockerEngine, id, path string) (int, string, string, string) {
	t.Helper()
	head := httptest.NewRecorder()
	s.ServeHTTP(head, httptest.NewRequest(http.MethodHead, "/v"+dockerAPI+"/containers/"+id+"/archive?path="+path, nil))
	get := httptest.NewRecorder()
	s.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/v"+dockerAPI+"/containers/"+id+"/archive?path="+path, nil))
	if get.Code != http.StatusOK {
		if head.Code != get.Code {
			t.Fatalf("%s: HEAD %d, GET %d", path, head.Code, get.Code)
		}
		return get.Code, "", get.Body.String(), ""
	}
	var stat dockerArchiveStat
	data, err := base64.StdEncoding.DecodeString(head.Header().Get(archiveStatHeader))
	if err != nil || json.Unmarshal(data, &stat) != nil || head.Code != http.StatusOK {
		t.Fatalf("%s: HEAD %d, stat %q", path, head.Code, head.Header().Get(archiveStatHeader))
	}
	in := tar.NewReader(get.Body)
	h, err := in.Next()
	if err != nil {
		t.Fatalf("%s: tar: %v", path, err)
	}
	content, err := io.ReadAll(in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := in.Next(); err != io.EOF {
		t.Fatalf("%s: more than one entry: %v", path, err)
	}
	if h.Typeflag != tar.TypeReg || h.Size != stat.Size || !stat.Mode.IsRegular() {
		t.Fatalf("%s: entry %+v, stat %+v", path, h, stat)
	}
	return get.Code, h.Name, string(content), stat.Name
}

// A stopped container's /etc/hostname and /etc/hosts are the ones its last
// start wrote, and its resolv.conf when the engine wrote that too; a copy
// into them stays refused.
func TestDockerArchiveServesAStoppedContainersEtcFiles(t *testing.T) {
	const id = "4c0a6e1f9b2d4c0a6e1f9b2d4c0a6e1f9b2d4c0a6e1f9b2d4c0a6e1f9b2d4c0a"
	c := &dockerContainer{dockerRecord: dockerRecord{ID: id, Name: "etc-files", Phase: "exited"}}
	s := &dockerEngine{containers: map[string]*dockerContainer{id: c}}
	if code, _, body, _ := archiveEtcGet(t, s, id, "/etc/hostname"); code != http.StatusNotFound ||
		!strings.Contains(body, "first start") {
		t.Fatalf("before any start: %d %s", code, body)
	}
	if err := os.MkdirAll(c.dir(), 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(c.dir()) })
	files := map[string]string{"hostname": "4c0a6e1f9b2d\n", "hosts": dockerHostsHeader + "10.88.0.7\t4c0a6e1f9b2d\n",
		"resolv.conf": "nameserver 192.0.2.53\n"}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(c.dir(), name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"hostname", "hosts"} {
		code, entry, content, statName := archiveEtcGet(t, s, id, "/etc/"+name)
		if code != http.StatusOK || entry != name || statName != name || content != files[name] {
			t.Fatalf("/etc/%s: %d %q %q %q", name, code, entry, statName, content)
		}
	}
	// Without DNS options its resolv.conf was its network's or its pod's.
	if code, _, body, _ := archiveEtcGet(t, s, id, "/etc/resolv.conf"); code != http.StatusNotFound ||
		!strings.Contains(body, "while it runs") {
		t.Fatalf("resolv.conf of a stopped container without DNS options: %d %s", code, body)
	}
	c.Config.HostConfig.Dns = []string{"192.0.2.53"}
	if code, entry, content, _ := archiveEtcGet(t, s, id, "/etc/resolv.conf"); code != http.StatusOK ||
		entry != "resolv.conf" || content != files["resolv.conf"] {
		t.Fatalf("resolv.conf the engine wrote: %d %q %q", code, entry, content)
	}
	if code, _, _, _ := archiveEtcGet(t, s, id, "/etc/hostname/"); code != http.StatusNotFound {
		t.Fatalf("/etc/hostname/ as a directory: %d", code)
	}
	// A copy into one is refused where every archive is pinned (after the
	// engine's lease, which a test has none of).
	if _, _, err := s.pinArchive(t.Context(), c, "/etc/hostname", true); err != (apiError{http.StatusForbidden, "the archive path is managed by the runtime"}) {
		t.Fatalf("a copy into /etc/hostname: %v", err)
	}
	c.removed = true
	if code, _, _, _ := archiveEtcGet(t, s, id, "/etc/hosts"); code != http.StatusNotFound {
		t.Fatalf("a removed container: %d", code)
	}
}

// A running container's are read in its own mount namespace: here the test
// process stands in for the container, in a cgroup named for its runtime
// container.
func TestDockerArchiveReadsARunningContainersEtcFilesInItsOwnRoot(t *testing.T) {
	b, err := os.ReadFile("/proc/self/cgroup")
	cg, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "0::")
	if err != nil || !ok || !filepath.IsAbs(cg) {
		t.Skipf("no cgroup v2 membership: %q %v", b, err)
	}
	var path, want string
	for _, candidate := range []string{"/etc/hostname", "/etc/hosts", "/etc/resolv.conf"} {
		if data, err := os.ReadFile(candidate); err == nil && len(data) > 0 {
			if info, _ := os.Stat(candidate); info != nil && info.Mode().IsRegular() {
				path, want = candidate, string(data)
				break
			}
		}
	}
	if path == "" {
		t.Skip("this machine has none of the three files")
	}
	const id = "7d1e2f3a4b5c7d1e2f3a4b5c7d1e2f3a4b5c7d1e2f3a4b5c7d1e2f3a4b5c7d1e"
	runtimeID := filepath.Base(cg)
	c := &dockerContainer{dockerRecord: dockerRecord{ID: id, Name: "running-etc", Phase: "running", RuntimeID: runtimeID}}
	s := &dockerEngine{containers: map[string]*dockerContainer{id: c}}
	s.node.runtime = archiveEtcRuntime{id: runtimeID, pid: os.Getpid()}
	code, entry, content, _ := archiveEtcGet(t, s, id, path)
	if code != http.StatusOK || entry != filepath.Base(path) || content != want {
		t.Fatalf("%s of a running container: %d %q %q, want %q", path, code, entry, content, want)
	}
	// A process outside the runtime container's cgroup is not the container.
	s.node.runtime = archiveEtcRuntime{id: runtimeID, pid: os.Getppid()}
	if parent, _ := os.ReadFile("/proc/" + strconv.Itoa(os.Getppid()) + "/cgroup"); string(parent) != string(b) {
		if code, _, _, _ := archiveEtcGet(t, s, id, path); code != http.StatusConflict {
			t.Fatalf("a process in another cgroup: %d", code)
		}
	}
}

// An upload whose entry lands on one of the runtime's three files is refused
// as a copy that names the file is: `docker cp FILE ctr:/etc/hostname` sends
// FILE to /etc as an entry named hostname, once the CLI has read the file's
// stat (which a copy out may). Any other entry there is written.
func TestDockerArchiveUploadOntoAnEtcFileIsTheRuntimes(t *testing.T) {
	ws := t.TempDir()
	etc := filepath.Join(ws, "etc")
	if err := os.MkdirAll(etc, 0755); err != nil {
		t.Fatal(err)
	}
	s := &dockerEngine{workspace: ws}
	c := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("e", 64), Phase: "created",
		Config: dockerConfig{Image: "alpine", HostConfig: dockerHost{Binds: []string{etc + ":/etc"}}}}, changed: make(chan struct{})}
	upload := func(name string) error {
		t.Helper()
		var b bytes.Buffer
		w := tar.NewWriter(&b)
		if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0644, Size: 2}); err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, "x\n")
		w.Close()
		p, err := parseArchivePath("/etc")
		if err != nil {
			t.Fatal(err)
		}
		view, closeView, err := s.pinArchive(context.Background(), c, p.absolute, true)
		if err != nil {
			t.Fatal(err)
		}
		defer closeView()
		return serveArchiveView(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/", &b), view, p, false)
	}
	for _, name := range []string{"hostname", "hosts", "resolv.conf"} {
		var api apiError
		if err := upload(name); !errors.As(err, &api) || api.code != http.StatusForbidden || api.message != "the archive path is managed by the runtime: /etc/"+name {
			t.Errorf("an upload onto /etc/%s: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(etc, name)); !os.IsNotExist(err) {
			t.Errorf("/etc/%s was written: %v", name, err)
		}
	}
	if err := upload("app.conf"); err != nil {
		t.Fatalf("another file in /etc: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(etc, "app.conf")); err != nil || string(b) != "x\n" {
		t.Fatalf("/etc/app.conf: %q %v", b, err)
	}
}
