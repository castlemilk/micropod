package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDockerAPIVersionRangeNegotiation(t *testing.T) {
	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/v1.40/_ping", 400},
		{"/v1.41/_ping", 200},
		{"/v1.44/_ping", 200},
		{"/v1.47/_ping", 200},
		{"/v1.49/_ping", 200},
		{"/v1.50/_ping", 400},
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != tc.want {
			t.Errorf("GET %s: status=%d, want %d (%s)", tc.path, rec.Code, tc.want, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1.47/version", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /version: %d %s", rec.Code, rec.Body.String())
	}
	var ver map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &ver); err != nil {
		t.Fatal(err)
	}
	if ver["MinAPIVersion"] != "1.41" || ver["ApiVersion"] != dockerAPI {
		t.Fatalf("unexpected /version: %+v", ver)
	}
}

func TestDockerIndividualCapDropAndPidsUnlimitedAndSafeSysctls(t *testing.T) {
	// Individual cap-drop removes only named defaults while keeping others.
	cfg, err := parseDockerConfig([]byte(`{"Image":"alpine","HostConfig":{"CapDrop":["CHOWN","cap_fowner"]}}`))
	if err != nil {
		t.Fatalf("individual CapDrop rejected: %v", err)
	}
	caps := containerCapabilities(cfg.HostConfig)
	if slices.Contains(caps, "CHOWN") || slices.Contains(caps, "FOWNER") {
		t.Fatalf("dropped caps remained: %v", caps)
	}
	if !slices.Contains(caps, "SETUID") || !slices.Contains(caps, "DAC_OVERRIDE") {
		t.Fatalf("undropped defaults missing: %v", caps)
	}

	// Dropping a non-default cap like NET_RAW is accepted cleanly.
	cfg, err = parseDockerConfig([]byte(`{"Image":"alpine","HostConfig":{"CapDrop":["NET_RAW"]}}`))
	if err != nil {
		t.Fatalf("CapDrop NET_RAW rejected: %v", err)
	}
	if !slices.Equal(containerCapabilities(cfg.HostConfig), defaultContainerCapabilities) {
		t.Fatalf("CapDrop NET_RAW changed defaults: %v", containerCapabilities(cfg.HostConfig))
	}

	// --pids-limit=-1 normalizes to unlimitedPids; < -1 is rejected.
	cfg, err = parseDockerConfig([]byte(`{"Image":"alpine","HostConfig":{"PidsLimit":-1}}`))
	if err != nil || cfg.HostConfig.PidsLimit == nil || *cfg.HostConfig.PidsLimit != unlimitedPids {
		t.Fatalf("PidsLimit=-1: cfg=%+v err=%v", cfg.HostConfig.PidsLimit, err)
	}
	if _, err := parseDockerConfig([]byte(`{"Image":"alpine","HostConfig":{"PidsLimit":-2}}`)); err == nil {
		t.Fatal("PidsLimit=-2 accepted, want error")
	}

	// Safe per-netns sysctls are accepted and normalized; host-scoped sysctls remain rejected.
	cfg, err = parseDockerConfig([]byte(`{"Image":"alpine","HostConfig":{"Sysctls":{
		"net.ipv4.ip_unprivileged_port_start":"0",
		"net.core.somaxconn":"4096",
		"net.ipv4.ping_group_range":"0 2147483647",
		"net.ipv4.tcp_keepalive_time":"60",
		"net.ipv4.ip_local_port_range":"1024 65535",
		"net.ipv6.conf.all.disable_ipv6":"1"
	}}}`))
	if err != nil {
		t.Fatalf("safe netns sysctls rejected: %v", err)
	}
	if cfg.HostConfig.Sysctls["net.ipv4.ip_unprivileged_port_start"] != "0" || cfg.HostConfig.Sysctls["net.core.somaxconn"] != "4096" {
		t.Fatalf("unexpected normalized sysctls: %+v", cfg.HostConfig.Sysctls)
	}
	for _, bad := range []string{
		`{"kernel.shmmax":"1"}`,
		`{"vm.swappiness":"0"}`,
		`{"net.ipv4.ip_unprivileged_port_start":"70000"}`,
		`{"net.core.somaxconn":"0"}`,
		`{"net.ipv4.ip_local_port_range":"80 65535"}`,
		`{"net.ipv6.conf.all.disable_ipv6":"2"}`,
	} {
		if _, err := parseDockerConfig([]byte(`{"Image":"alpine","HostConfig":{"Sysctls":` + bad + `}}`)); err == nil {
			t.Errorf("unsafe/invalid sysctl %s accepted", bad)
		}
	}
}

func TestDockerInspectListInfoAndEventsConformance(t *testing.T) {
	s := &dockerEngine{
		containers:    map[string]*dockerContainer{},
		namedNetworks: map[string]*workerNetwork{},
	}
	running := &dockerContainer{
		dockerRecord: dockerRecord{
			ID:        strings.Repeat("1", 64),
			Name:      "web",
			Phase:     "running",
			RuntimeID: "rt-1",
			Config: dockerConfig{
				Image:      "alpine:3.20",
				Entrypoint: []string{"/bin/sh"},
				Cmd:        []string{"-c", "sleep 30"},
				HostConfig: dockerHost{NetworkMode: "bridge"},
			},
		},
		IP: "10.88.0.5",
	}
	paused := &dockerContainer{
		dockerRecord: dockerRecord{
			ID:    strings.Repeat("2", 64),
			Name:  "paused-app",
			Phase: "running",
			Config: dockerConfig{
				Image:      "alpine:3.20",
				HostConfig: dockerHost{NetworkMode: "bridge"},
			},
		},
		paused: true,
	}
	s.containers[running.ID] = running
	s.containers[paused.ID] = paused

	// GET /info separates ContainersPaused from ContainersRunning and reports Images.
	info := s.info()
	if info["Containers"] != 2 || info["ContainersRunning"] != 1 || info["ContainersPaused"] != 1 || info["ContainersStopped"] != 0 {
		t.Fatalf("unexpected /info counts: %+v", info)
	}
	if _, ok := info["Images"]; !ok {
		t.Fatal("/info missing Images field")
	}

	// GET /containers/{id}/json populates Path, Args, State.Pid, and default bridge Gateway/IPPrefixLen.
	insp := s.inspectDockerContainer(running)
	if insp["Path"] != "/bin/sh" {
		t.Fatalf("Path = %v, want /bin/sh", insp["Path"])
	}
	args, _ := insp["Args"].([]string)
	if !slices.Equal(args, []string{"-c", "sleep 30"}) {
		t.Fatalf("Args = %v, want [-c sleep 30]", args)
	}
	ns := insp["NetworkSettings"].(map[string]any)
	if ns["Gateway"] != "10.88.0.1" || ns["IPPrefixLen"] != 24 {
		t.Fatalf("NetworkSettings gateway/prefix = (%v, %v), want (10.88.0.1, 24)", ns["Gateway"], ns["IPPrefixLen"])
	}

	// GET /containers/json includes HostConfig.NetworkMode.
	row := s.containerListRowLocked(running)
	if row.HostConfig.NetworkMode != "bridge" {
		t.Fatalf("list row NetworkMode = %q, want bridge", row.HostConfig.NetworkMode)
	}

	// network / volume / image events match their respective filters.
	netEv := dockerEvent{Type: "network", Action: "create", Actor: dockerEventActor{ID: "net123", Attributes: map[string]string{"name": "app-net"}}}
	volEv := dockerEvent{Type: "volume", Action: "create", Actor: dockerEventActor{ID: "vol1", Attributes: map[string]string{"name": "vol1"}}}
	imgEv := dockerEvent{Type: "image", Action: "pull", Actor: dockerEventActor{ID: "alpine:3.20", Attributes: map[string]string{"name": "alpine:3.20"}}}
	if !matchesDockerEvent(netEv, map[string][]string{"type": {"network"}, "network": {"app-net"}}) {
		t.Fatal("network event failed network filter")
	}
	if !matchesDockerEvent(volEv, map[string][]string{"type": {"volume"}, "volume": {"vol1"}}) {
		t.Fatal("volume event failed volume filter")
	}
	if !matchesDockerEvent(imgEv, map[string][]string{"type": {"image"}, "image": {"alpine:3.20"}}) {
		t.Fatal("image event failed image filter")
	}
}

func TestDockerLogDriverNoneAndExecConformance(t *testing.T) {
	useEngineGate(t)
	c := &dockerContainer{
		dockerRecord: dockerRecord{
			ID:    strings.Repeat("3", 64),
			Name:  "nolog",
			Phase: "running",
			Config: dockerConfig{
				Image: "alpine:3.20",
				HostConfig: dockerHost{
					LogConfig: dockerLogConfig{Type: "none"},
				},
			},
		},
	}
	s := &dockerEngine{
		containers: map[string]*dockerContainer{c.ID: c},
		execs: map[string]*dockerExec{
			"ex1": {container: c, cmd: []string{"/bin/sh", "-c", "id"}, tty: true, user: &dockerExecUser{UID: 1000, GID: 1000}, privileged: false},
		},
	}
	// GET /logs on --log-driver none returns 501.
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1.47/containers/"+c.ID+"/logs?stdout=1", nil))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("GET /logs on log-driver none: status=%d, want 501 (%s)", rec.Code, rec.Body.String())
	}

	// GET /exec/{id}/json includes CanRemove, privileged, and user.
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1.47/exec/ex1/json", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /exec/ex1/json: %d %s", rec.Code, rec.Body.String())
	}
	var ex map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &ex); err != nil {
		t.Fatal(err)
	}
	if _, ok := ex["CanRemove"]; !ok {
		t.Fatal("exec inspect missing CanRemove")
	}
	pc := ex["ProcessConfig"].(map[string]any)
	if pc["user"] != "1000:1000" || pc["privileged"] != false {
		t.Fatalf("unexpected ProcessConfig: %+v", pc)
	}

	// POST /exec/{id}/resize rejects zero height/width.
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1.47/exec/ex1/resize?h=0&w=80", nil).WithContext(context.Background()))
	if rec.Code != 400 {
		t.Fatalf("POST /exec/ex1/resize?h=0&w=80: status=%d, want 400", rec.Code)
	}
}

func TestOverlayChangesRespectsOpaqueDirectory(t *testing.T) {
	base := t.TempDir()
	lower := filepath.Join(base, "lower")
	upper := filepath.Join(base, "upper")
	if err := os.MkdirAll(filepath.Join(lower, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lower, "dir", "f"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(upper, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper, "dir", "f"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Try setting trusted.overlay.opaque; skip opaque assertion if unprivileged host disallows trusted.* xattr.
	opaqueSet := unix.Lsetxattr(filepath.Join(upper, "dir"), "trusted.overlay.opaque", []byte("y"), 0) == nil
	changes, err := overlayChanges(upper, []string{lower})
	if err != nil {
		t.Fatal(err)
	}
	wantFileKind := 0
	if opaqueSet {
		wantFileKind = 1
	}
	found := false
	for _, ch := range changes {
		if ch.Path == "/dir/f" {
			found = true
			if ch.Kind != wantFileKind {
				t.Fatalf("/dir/f kind=%d, want %d (opaqueSet=%v)", ch.Kind, wantFileKind, opaqueSet)
			}
		}
	}
	if !found {
		t.Fatalf("/dir/f missing from changes: %+v", changes)
	}
}
