package main

import (
	"encoding/json"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// What `docker run` and compose send for the options CI jobs pass is
// accepted and kept; the CLI's empty defaults and fields that are no Docker
// option are not refused.
func TestCreateAcceptsTheOptionsJobsPass(t *testing.T) {
	body := `{"Image":"alpine","name":"tc-node-sends-this","Env":["A=1","UNSET_IN_CLIENT"],
		"StopSignal":"SIGINT","StopTimeout":3,"Volumes":{"/data":{}},"Domainname":"",
		"HostConfig":{"ContainerIDFile":"/tmp/cid","RestartPolicy":{"Name":"on-failure","MaximumRetryCount":2},
			"Init":true,"ShmSize":134217728,"ExtraHosts":["svc.example:10.1.2.3","host.docker.internal:host-gateway","eq=10.0.0.9"],
			"Dns":["192.0.2.53"],"DnsSearch":["sweep.example"],"DnsOptions":["ndots:3"],"GroupAdd":["1234"],
			"Links":["db:database"],"OomScoreAdj":100,"MemoryReservation":1048576,"MemorySwap":-1,"MemorySwappiness":-1,
			"CpusetMems":"","Mounts":[{"Type":"tmpfs","Target":"/t","TmpfsOptions":{"SizeBytes":4194304,"Mode":448}},
			{"Type":"volume","Source":"","Target":"/anon","VolumeOptions":{"NoCopy":false,"Labels":{"a":"b"}}},
			{"Type":"bind","Source":"/ws/x","Target":"/x","BindOptions":{"CreateMountpoint":true,"Propagation":"rprivate"},"Consistency":"default"}],
			"CpuCount":0,"IOMaximumIOps":0,"Privileged":false,"CapAdd":null,"IpcMode":"private","UTSMode":"","CgroupnsMode":"private"}}`
	spec, err := parseDockerConfig([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	h := spec.HostConfig
	if !slices.Equal(spec.Env, []string{"A=1"}) {
		t.Errorf("env %q: a name the client does not set is no variable", spec.Env)
	}
	if h.RestartPolicy != (dockerRestartPolicy{"on-failure", 2}) || h.Init == nil || !*h.Init || h.ShmSize != 128<<20 || h.OomScoreAdj != 100 {
		t.Errorf("host config %+v", h)
	}
	if spec.StopSignal != "SIGINT" || spec.StopTimeout == nil || *spec.StopTimeout != 3 {
		t.Errorf("stop signal %q timeout %v", spec.StopSignal, spec.StopTimeout)
	}
	if h.Tmpfs["/t"] != "size=4194304,mode=700" {
		t.Errorf("a tmpfs mount became %q", h.Tmpfs["/t"])
	}
	if len(spec.AnonymousVolumes) != 2 {
		t.Fatalf("anonymous volumes %q, want /anon and /data", spec.AnonymousVolumes)
	}
	hex := regexp.MustCompile(`^[0-9a-f]{64}$`)
	mounts, err := spec.mounts()
	if err != nil {
		t.Fatal(err)
	}
	targets := map[string]string{}
	for _, m := range mounts {
		targets[m.Target] = m.Type + ":" + m.Source
		if m.Type == "volume" && !hex.MatchString(m.Source) {
			t.Errorf("anonymous volume at %s named %q", m.Target, m.Source)
		}
	}
	if !strings.HasPrefix(targets["/anon"], "volume:") || !strings.HasPrefix(targets["/data"], "volume:") || targets["/x"] != "bind:/ws/x" || targets["/t"] != "tmpfs:" {
		t.Errorf("mounts %v", targets)
	}
}

// Each option a shared kernel cannot give is refused with its reason.
func TestCreateRefusesSharedKernelOptionsByName(t *testing.T) {
	for _, tc := range []struct{ host, want string }{
		{`"Privileged":true`, "--privileged is not available on a shared engine"},
		{`"CapAdd":["NET_ADMIN"]`, "--cap-add is not available"},
		{`"Devices":[{"PathOnHost":"/dev/fuse"}]`, "--device is not available"},
		{`"DeviceRequests":[{"Count":-1}]`, "--gpus is not available"},
		{`"SecurityOpt":["seccomp=unconfined"]`, "--security-opt is not available"},
		{`"CgroupParent":"/x"`, "--cgroup-parent is not available"},
		{`"IpcMode":"host"`, "--ipc=host is not available"},
		{`"IpcMode":"container:abc"`, "--ipc=container:abc is not available"},
		{`"UTSMode":"host"`, "--uts=host is not available"},
		{`"UsernsMode":"host"`, "--userns=host is not available"},
		{`"CgroupnsMode":"host"`, "--cgroupns=host is not available"},
		{`"NetworkMode":"host"`, "--network host is not available on a shared engine"},
		{`"NetworkMode":"container:abc"`, "--network container:NAME is not available"},
		{`"OomScoreAdj":-500`, "a container may only raise its score"},
		{`"OomKillDisable":true`, "--oom-kill-disable is not available"},
		{`"RestartPolicy":{"Name":"always","MaximumRetryCount":3}`, "maximum retry count can only be used with 'on-failure'"},
		{`"RestartPolicy":{"Name":"sometimes"}`, "unknown policy 'sometimes'"},
		{`"RestartPolicy":{"Name":"always"},"AutoRemove":true`, "can't create 'AutoRemove' container with restart policy"},
		{`"ExtraHosts":["nocolon"]`, "invalid extra host"},
		{`"ExtraHosts":["a:not-an-ip"]`, "invalid IP address in extra host"},
		{`"Dns":["dns.example"]`, "invalid DNS server"},
		{`"GroupAdd":["docker"]`, "a group name is not resolved"},
		{`"ShmSize":-1`, "invalid --shm-size"},
		{`"BlkioWeight":300`, "unsupported Docker option BlkioWeight"},
	} {
		_, err := parseDockerConfig([]byte(`{"Image":"a","HostConfig":{` + tc.host + `}}`))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.host, err, tc.want)
		}
	}
	for _, tc := range []struct{ config, want string }{
		{`"StopSignal":"SIGNOPE"`, "invalid stop signal"},
		{`"StopTimeout":-2`, "invalid stop timeout"},
		{`"MacAddress":"02:42:ac:11:00:02"`, "--mac-address is not available"},
		{`"Hostname":"has space"`, "invalid hostname"},
	} {
		_, err := parseDockerConfig([]byte(`{"Image":"a",` + tc.config + `}`))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.config, err, tc.want)
		}
	}
}

// A restart policy starts a container again after an exit nobody asked
// for, with dockerd's backoff, and never after a stop.
func TestRestartPolicyDecides(t *testing.T) {
	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	mk := func(policy string, max int) *dockerContainer {
		c := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("e", 64), Phase: "exited"}, changed: make(chan struct{})}
		c.Config.HostConfig.RestartPolicy = dockerRestartPolicy{policy, max}
		c.Started = time.Now().Add(-time.Second)
		c.Finished = time.Now()
		return c
	}
	pending := func(c *dockerContainer) bool {
		defer c.cancelRestartLocked()
		return c.restartPending != nil
	}
	for _, tc := range []struct {
		policy string
		max    int
		exit   int32
		count  int
		stop   bool
		want   bool
	}{
		{"", 0, 1, 0, false, false},
		{"always", 0, 0, 0, false, true},
		{"unless-stopped", 0, 137, 0, false, true},
		{"always", 0, 0, 0, true, false},
		{"on-failure", 0, 0, 0, false, false},
		{"on-failure", 0, 3, 0, false, true},
		{"on-failure", 2, 3, 1, false, true},
		{"on-failure", 2, 3, 2, false, false},
	} {
		c := mk(tc.policy, tc.max)
		c.Exit, c.RestartCount, c.manualStop = tc.exit, tc.count, tc.stop
		s.scheduleRestartLocked(c, tc.exit)
		if got := pending(c); got != tc.want {
			t.Errorf("%s:%d exit %d after %d restarts, stopped %v: restart %v, want %v", tc.policy, tc.max, tc.exit, tc.count, tc.stop, got, tc.want)
		}
	}
	c := mk("always", 0)
	var delays []time.Duration
	for range 12 {
		s.scheduleRestartLocked(c, 0)
		delays = append(delays, c.restartDelay)
		c.cancelRestartLocked()
	}
	if delays[0] != 100*time.Millisecond || delays[1] != 200*time.Millisecond || delays[10] != time.Minute || delays[11] != time.Minute {
		t.Errorf("backoff %v", delays)
	}
	c.Started = c.Finished.Add(-11 * time.Second)
	s.scheduleRestartLocked(c, 0)
	if c.restartDelay != 100*time.Millisecond {
		t.Errorf("after a run of 11 s the backoff is %v, want it reset", c.restartDelay)
	}
	if c.dockerStatus() != "restarting" {
		t.Errorf("status %q while a restart is pending", c.dockerStatus())
	}
	c.cancelRestartLocked()
	if c.dockerStatus() != "exited" {
		t.Errorf("status %q once the restart is cancelled", c.dockerStatus())
	}
}

func TestStopTimeoutAndSignal(t *testing.T) {
	three, forever := 3, -1
	c := &dockerContainer{}
	if got := c.dockerDefaultStopTimeout(map[string][]string{}, 10); got != 10 {
		t.Errorf("no StopTimeout: %d", got)
	}
	c.Config.StopTimeout = &three
	if got := c.dockerDefaultStopTimeout(map[string][]string{}, 10); got != 3 {
		t.Errorf("StopTimeout 3: %d", got)
	}
	if got := c.dockerDefaultStopTimeout(map[string][]string{"t": {"7"}}, 7); got != 7 {
		t.Errorf("an explicit -t wins: %d", got)
	}
	c.Config.StopTimeout = &forever
	if got := c.dockerDefaultStopTimeout(map[string][]string{}, 10); got < 1<<30 {
		t.Errorf("StopTimeout -1 waits as long as it takes: %d", got)
	}
	for raw, want := range map[string]syscall.Signal{"": 0, "SIGINT": syscall.SIGINT, "QUIT": syscall.SIGQUIT, "15": syscall.SIGTERM} {
		c.Config.StopSignal = raw
		if got := c.stopSignal(); got != want {
			t.Errorf("stop signal %q: %v, want %v", raw, got, want)
		}
	}
}

func TestDockerResolvConf(t *testing.T) {
	base := []byte("# by the engine\nnameserver 10.90.1.1\nsearch old.example\noptions ndots:1\n")
	if got := string(dockerResolvConf(base, nil, []string{"a.example", "b.example"}, []string{"ndots:3", "timeout:1"})); got != "# by the engine\nnameserver 10.90.1.1\nsearch a.example b.example\noptions ndots:3 timeout:1\n" {
		t.Errorf("search and options: %q", got)
	}
	if got := string(dockerResolvConf(base, []string{"192.0.2.53"}, nil, nil)); got != "# by the engine\nsearch old.example\noptions ndots:1\nnameserver 192.0.2.53\n" {
		t.Errorf("servers: %q", got)
	}
}

// /etc/hosts as dockerd writes it: localhost, --add-host (host-gateway is
// the network's gateway), --link aliases and the container's own name.
func TestDockerHostsFile(t *testing.T) {
	s := &dockerEngine{containers: map[string]*dockerContainer{}, namedNetworks: map[string]*workerNetwork{}}
	n := &workerNetwork{Name: "app", ID: strings.Repeat("3", 64), Driver: "bridge", Subnet: netip.MustParsePrefix("10.90.3.0/24")}
	s.namedNetworks[n.ID] = n
	db := &dockerContainer{IP: "10.90.3.7", dockerRecord: dockerRecord{ID: strings.Repeat("d", 64), Name: "db", Phase: "running"}}
	c := &dockerContainer{IP: "10.90.3.5", dockerRecord: dockerRecord{ID: strings.Repeat("c", 64), Name: "app", NetworkID: n.ID}}
	c.Config.HostConfig.ExtraHosts = []string{"svc.example:10.1.2.3", "host.docker.internal:host-gateway", "v6.example:[2001:db8::1]"}
	c.Config.HostConfig.Links = []string{"/db:/app/database"}
	s.containers[db.ID], s.containers[c.ID] = db, c
	got, err := s.dockerHostsLocked(c)
	if err != nil {
		t.Fatal(err)
	}
	want := dockerHostsHeader + "10.1.2.3\tsvc.example\n10.90.3.1\thost.docker.internal\n2001:db8::1\tv6.example\n10.90.3.7\tdatabase db dddddddddddd\n10.90.3.5\tcccccccccccc\n"
	if string(got) != want {
		t.Errorf("hosts\n%s\nwant\n%s", got, want)
	}
	db.IP = ""
	if _, err := s.dockerHostsLocked(c); apiCode(err) != 409 || !strings.Contains(err.Error(), "Cannot link to a non running container") {
		t.Errorf("a link to a stopped container: %v", err)
	}
	c.Config.Hostname, c.Config.Domainname = "web", "corp.example"
	c.Config.HostConfig.Links = nil
	got, _ = s.dockerHostsLocked(c)
	if !strings.HasSuffix(string(got), "10.90.3.5\tweb.corp.example web\n") || c.hostname() != "web" {
		t.Errorf("a domain name: %q", got)
	}
}

// --shm-size and --init rewrite the OCI spec: a /dev/shm of that size, and
// the engine's binary at /sbin/docker-init before the command.
func TestSpecWithShmAndInit(t *testing.T) {
	spec := []byte(`{"process":{"args":["redis-server","--port","6379"]},"mounts":[{"destination":"/proc","type":"proc"},{"destination":"/dev/shm","type":"bind","source":"/run/sandbox/shm"}]}`)
	yes := true
	c := dockerConfig{HostConfig: dockerHost{ShmSize: 128 << 20, Init: &yes}}
	if !c.needsOCISpec() || (dockerConfig{}).needsOCISpec() {
		t.Fatal("needsOCISpec")
	}
	out, err := c.specWithShmAndInit(spec)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Process struct{ Args []string }
		Mounts  []dockerOCITmpfsMount
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Process.Args, []string{"/sbin/docker-init", "--", "redis-server", "--port", "6379"}) {
		t.Errorf("args %q", got.Process.Args)
	}
	var shm, init int
	for _, m := range got.Mounts {
		if m.Destination == "/dev/shm" {
			shm++
			if m.Type != "tmpfs" || !slices.Contains(m.Options, "size=134217728") {
				t.Errorf("/dev/shm %+v", m)
			}
		}
		if m.Destination == "/sbin/docker-init" {
			init++
			if m.Type != "bind" || !slices.Contains(m.Options, "ro") {
				t.Errorf("init bind %+v", m)
			}
		}
	}
	if shm != 1 || init != 1 {
		t.Errorf("%d /dev/shm and %d init mounts", shm, init)
	}
	collide := []byte(`{"process":{"args":["x"]},"mounts":[{"destination":"/sbin/docker-init","type":"bind"}]}`)
	if _, err := (dockerConfig{HostConfig: dockerHost{Init: &yes}}).specWithShmAndInit(collide); err == nil {
		t.Error("a mount at /sbin/docker-init did not collide with --init")
	}
}

// The engine's binary as a container's init: it runs the command, passes it
// signals, reaps orphans and exits as the command does.
func TestDockerInit(t *testing.T) {
	if os.Getenv("MICROPOD_TEST_DOCKER_INIT") != "" {
		os.Exit(runDockerInit(strings.Fields(os.Getenv("MICROPOD_TEST_DOCKER_INIT"))))
	}
	run := func(script string, signal syscall.Signal) (int, string) {
		path := filepath.Join(t.TempDir(), "script.sh")
		if err := os.WriteFile(path, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestDockerInit$")
		// The init reads its command from the variable's words.
		cmd.Env = append(os.Environ(), "MICROPOD_TEST_DOCKER_INIT=-- sh "+path)
		out := &strings.Builder{}
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if signal != 0 {
			time.Sleep(300 * time.Millisecond)
			_ = cmd.Process.Signal(signal)
		}
		err := cmd.Wait()
		code := 0
		if exit, ok := err.(*exec.ExitError); ok {
			code = exit.ExitCode()
		}
		return code, out.String()
	}
	if code, out := run("echo ran; exit 7", 0); code != 7 || !strings.Contains(out, "ran") {
		t.Errorf("exit %d %q, want 7", code, out)
	}
	if code, out := run("trap 'echo got-term; exit 42' TERM; sleep 10 & wait", syscall.SIGTERM); code != 42 || !strings.Contains(out, "got-term") {
		t.Errorf("a forwarded SIGTERM: exit %d %q, want 42", code, out)
	}
	if code, _ := run("kill -KILL $$", 0); code != 128+9 {
		t.Errorf("a command killed by SIGKILL: exit %d, want 137", code)
	}
	if code := runDockerInit([]string{"--", "/no/such/command"}); code != 127 {
		t.Errorf("a missing command: %d", code)
	}
}
