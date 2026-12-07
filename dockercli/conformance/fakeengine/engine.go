// Package fakeengine is a small, deterministic Engine API (1.47) for the
// conformance suite: containers, images, volumes and networks held in
// memory, containers that run a tiny command interpreter (echo, exit,
// cat, sleep), and every request kept so the two clients' requests can be
// compared. It is test code: never part of the shipped command.
//
// Both clients (the upstream CLI and Micropod's) run against a fresh
// engine per case, so the IDs it hands out and every answer are the same
// for both.
package fakeengine

import (
	"archive/tar"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/castlemilk/micropod/dockercli/internal/build/fakebuildkit"
)

// Epoch is when the fake world was made: every object was created then
// (plus a few seconds each), so "N years ago" stays the same for a year.
var Epoch = time.Date(2019, 6, 1, 0, 0, 0, 0, time.UTC)

// Request is one request the engine answered.
type Request struct {
	Method string
	Path   string
	Query  string
	Body   []byte
	// Auth is the X-Registry-Auth header, decoded ("" when not sent).
	Auth []byte
}

// Engine is the fake.
type Engine struct {
	Socket, Host string

	// Moby answers image lists as dockerd does (short names, manifests,
	// container counts), and an ambiguous container ID prefix; by default
	// as the Micropod engine does (names in full, no manifests or counts).
	Moby bool
	// BuildKit, when set, answers the /grpc and /session upgrades (a
	// build's); without it they are not found.
	BuildKit *fakebuildkit.Server

	dir      string
	listener net.Listener
	srv      *http.Server

	mu         sync.Mutex
	seq        int
	containers []*Container
	images     []*Image
	volumes    []*Volume
	networks   []*Network
	execs      map[string]*Exec
	events     []Event
	requests   []Request
	// subscribers are the open event streams, sent each new event.
	subscribers []chan Event
	// StopDelay is how long a stop takes (a test of what happens
	// meanwhile); 0 stops at once.
	StopDelay time.Duration
	// anonymous counts the anonymous volumes made so far.
	anonymous int
	// ephemeral counts the host ports the engine chose.
	ephemeral int
	// registry is what the registry reads find (SetRegistry).
	registry *Registry
}

// Container is a container.
type Container struct {
	ID, Name, Image, ImageID string
	Config                   map[string]any
	HostConfig               map[string]any
	Cmd                      []string
	Tty, OpenStdin           bool
	Labels                   map[string]string
	State                    string // created, running, paused, exited
	ExitCode                 int
	Created                  time.Time
	Logs                     []frame
	Files                    map[string]*file
	Networks                 []string
	Ports                    []map[string]any
	Health                   *struct{ Status string }
	Mounts                   []map[string]any

	attached []*attachment
	waiters  []chan int
	removed  []chan int
	// waitingStdin: a detached `cat` with an open stdin, which runs when
	// something attaches to its stdin (and, as dockerd keeps a stdin open
	// that no create-time attach asked to close, never ends unless
	// StdinOnce).
	waitingStdin bool
	// later is what a detached `sh -c "sleep N; …"` runs once something
	// attaches during its sleep.
	later string
	// laterReady: attached; the program runs after the next inspect (as
	// docker inspects again once attached).
	laterReady bool
}

type attachment struct {
	conn  net.Conn
	rw    *bufio.ReadWriter
	stdin bool
}

type frame struct {
	stream byte // 1 stdout, 2 stderr
	text   string
	at     time.Time
}

type file struct {
	dir  bool
	data string
	mode os.FileMode
}

// Image is an image.
type Image struct {
	ID          string
	RepoTags    []string
	RepoDigests []string
	Size        int64
	Created     time.Time
	Labels      map[string]string
	Cmd         []string
	Entrypoint  []string
	// Volumes are the paths its configuration declares a VOLUME for.
	Volumes []string
}

// Volume is a volume.
type Volume struct {
	Name, Driver string
	Labels       map[string]string
	Anonymous    bool
	Created      time.Time
}

// Network is a network.
type Network struct {
	ID, Name, Driver, Scope string
	Internal, Builtin       bool
	Labels                  map[string]string
	Created                 time.Time
}

// Exec is an exec instance.
type Exec struct {
	ID, Container string
	Cmd           []string
	Tty           bool
	AttachStdin   bool
	ExitCode      int
	Running       bool
}

// Event is an event.
type Event struct {
	Type, Action, ID string
	Attributes       map[string]string
	Time             time.Time
}

// ID is the fake's deterministic ID for a kind and sequence number.
func ID(kind string, n int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", kind, n)))
	return hex.EncodeToString(sum[:])
}

// New is the standard fake world: busybox and alpine images (and one
// dangling), the default networks, one named and one anonymous volume,
// a running and an exited container.
func New() *Engine {
	e := &Engine{execs: map[string]*Exec{}}
	at := func(s int) time.Time { return Epoch.Add(time.Duration(s) * time.Second) }
	e.images = []*Image{
		{ID: "sha256:" + ID("image", 1), RepoTags: []string{"busybox:1.36.1", "busybox:latest"},
			RepoDigests: []string{"busybox@sha256:" + ID("digest", 1)}, Size: 4261550, Created: at(1),
			Cmd: []string{"sh"}},
		{ID: "sha256:" + ID("image", 2), RepoTags: []string{"alpine:3.19"},
			RepoDigests: []string{"alpine@sha256:" + ID("digest", 2)}, Size: 7377024, Created: at(2),
			Cmd: []string{"/bin/sh"}, Labels: map[string]string{"org.example.flavour": "small"}},
		{ID: "sha256:" + ID("image", 3), Size: 1024, Created: at(3)},
	}
	e.networks = []*Network{
		{ID: ID("network", 1), Name: "bridge", Driver: "bridge", Scope: "local", Builtin: true, Created: at(1)},
		{ID: ID("network", 2), Name: "host", Driver: "host", Scope: "local", Builtin: true, Created: at(1)},
		{ID: ID("network", 3), Name: "none", Driver: "null", Scope: "local", Builtin: true, Created: at(1)},
	}
	e.volumes = []*Volume{
		{Name: "data", Driver: "local", Labels: map[string]string{"com.example.team": "infra"}, Created: at(4)},
		{Name: ID("volume", 1), Driver: "local", Anonymous: true, Labels: map[string]string{"com.docker.volume.anonymous": ""},
			Created: at(5)},
	}
	e.seq = 3
	api := e.newContainer(ID("container", 3), "api", e.images[1], []string{"sleep", "infinity"}, false, false,
		map[string]string{"com.example.role": "api"}, at(30))
	api.State, api.Health = "running", &struct{ Status string }{"healthy"}
	api.Ports = []map[string]any{{"IP": "127.0.0.1", "PrivatePort": 5432, "PublicPort": 15432, "Type": "tcp"}}
	api.HostConfig["PortBindings"] = map[string]any{"5432/tcp": []any{map[string]any{"HostIp": "127.0.0.1", "HostPort": "15432"}}}
	api.HostConfig["Dns"] = []any{"1.1.1.1", "9.9.9.9"}
	api.HostConfig["RestartPolicy"] = map[string]any{"Name": "unless-stopped", "MaximumRetryCount": 0}
	api.HostConfig["Memory"] = 268435456
	api.HostConfig["Binds"] = []any{"/srv/api:/data"}
	api.Config = map[string]any{"Env": []any{"MODE=prod", "PORT=5432"}}
	api.Mounts = []map[string]any{{"Type": "bind", "Source": "/srv/api", "Destination": "/data", "RW": true, "Mode": "",
		"Propagation": "rprivate"}, {"Type": "volume", "Name": "data", "Driver": "local", "Source": "/var/lib/micropod/volumes/data",
		"Destination": "/var/lib/data", "RW": true, "Mode": "", "Propagation": "rprivate"}}
	api.Logs = []frame{{1, "ready\n", at(31)}}
	e.containers = []*Container{
		api,
		e.newContainer(ID("container", 2), "web", e.images[0], []string{"sleep", "3600"}, false, false,
			map[string]string{"com.example.role": "web", "com.example.tier": "front"}, at(20)),
		e.newContainer(ID("container", 1), "old-job", e.images[1], []string{"sh", "-c", "echo done"}, false, false,
			nil, at(10)),
	}
	web := e.containers[1]
	web.State = "running"
	web.Ports = []map[string]any{
		{"IP": "0.0.0.0", "PrivatePort": 80, "PublicPort": 8080, "Type": "tcp"},
		{"IP": "::", "PrivatePort": 80, "PublicPort": 8080, "Type": "tcp"},
		{"PrivatePort": 443, "Type": "tcp"},
	}
	web.HostConfig["PortBindings"] = map[string]any{"80/tcp": []any{map[string]any{"HostIp": "", "HostPort": "8080"}}}
	web.Logs = []frame{{1, "listening on :80\n", at(21)}, {2, "warning: no index\n", at(22)}, {1, "GET /\n", at(23)}}
	old := e.containers[2]
	old.State, old.ExitCode = "exited", 0
	old.Logs = []frame{{1, "done\n", at(11)}}
	e.events = []Event{
		{Type: "container", Action: "create", ID: old.ID, Attributes: map[string]string{"image": "alpine:3.19", "name": "old-job"}, Time: at(10)},
		{Type: "container", Action: "start", ID: old.ID, Attributes: map[string]string{"image": "alpine:3.19", "name": "old-job"}, Time: at(10)},
		{Type: "container", Action: "die", ID: old.ID, Attributes: map[string]string{"exitCode": "0", "image": "alpine:3.19", "name": "old-job"}, Time: at(11)},
		{Type: "network", Action: "connect", ID: ID("network", 1), Attributes: map[string]string{"container": web.ID, "name": "bridge", "type": "bridge"}, Time: at(20)},
		{Type: "container", Action: "start", ID: web.ID, Attributes: map[string]string{"com.example.role": "web", "com.example.tier": "front", "image": "busybox:1.36.1", "name": "web"}, Time: at(20)},
	}
	return e
}

func (e *Engine) newContainer(id, name string, img *Image, cmd []string, tty, stdin bool, labels map[string]string,
	created time.Time) *Container {
	if labels == nil {
		labels = map[string]string{}
	}
	ref := img.ID
	if len(img.RepoTags) > 0 {
		ref = img.RepoTags[0]
	}
	c := &Container{ID: id, Name: name, Image: ref, ImageID: img.ID, Cmd: cmd, Tty: tty, OpenStdin: stdin, Labels: labels,
		State: "created", Created: created, Networks: []string{"bridge"},
		HostConfig: map[string]any{"NetworkMode": "bridge"},
		Files: map[string]*file{
			"/": {dir: true, mode: os.ModeDir | 0o755}, "/etc": {dir: true, mode: os.ModeDir | 0o755},
			"/tmp": {dir: true, mode: os.ModeDir | 0o1777}, "/etc/hostname": {data: id[:12] + "\n", mode: 0o644},
			"/etc/motd": {data: "welcome\n", mode: 0o644}, "/etc/link": {data: "motd", mode: os.ModeSymlink | 0o777},
		}}
	return c
}

// Start serves a new standard world on a socket in a short directory.
func Start() (*Engine, error) { return StartWith(false) }

// StartWith serves a new world answering as dockerd (moby) or as the
// Micropod engine.
func StartWith(moby bool) (*Engine, error) {
	e := New()
	e.Moby = moby
	dir, err := os.MkdirTemp("", "mpd-fake")
	if err != nil {
		return nil, err
	}
	e.dir, e.Socket = dir, filepath.Join(dir, "docker.sock")
	l, err := net.Listen("unix", e.Socket)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	e.listener, e.Host = l, "unix://"+e.Socket
	e.srv = &http.Server{Handler: http.HandlerFunc(e.serve)}
	go func() { _ = e.srv.Serve(l) }()
	return e, nil
}

// SetBuildKit serves bk on the build upgrades, and stores what its image
// exports name as images of the engine.
func (e *Engine) SetBuildKit(bk *fakebuildkit.Server) {
	e.BuildKit = bk
	bk.Loaded = func(names []string, labels map[string]string) { e.AddImage(names, labels) }
}

// AddImage stores an image under names (a build's export, or a case's
// image that is there before it starts), with labels.
func (e *Engine) AddImage(names []string, labels map[string]string, volumes ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seq++
	img := &Image{ID: "sha256:" + ID("built", e.seq), Size: 4096, Created: Epoch.Add(time.Hour), Labels: labels,
		Cmd: []string{"sh"}, Volumes: volumes}
	for _, n := range names {
		n = strings.TrimPrefix(strings.TrimPrefix(n, "docker.io/"), "library/")
		if !strings.Contains(n[strings.LastIndex(n, "/")+1:], ":") {
			n += ":latest"
		}
		e.untag(n)
		img.RepoTags = append(img.RepoTags, n)
	}
	e.images = append(e.images, img)
}

// AddVolume makes a volume, with labels, as someone else would have before
// a case runs (by hand, another tool, another project).
func (e *Engine) AddVolume(name string, labels map[string]string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.volumes = append(e.volumes, &Volume{Name: name, Driver: "local", Labels: labels, Created: Epoch.Add(time.Hour)})
}

// Close stops the engine.
func (e *Engine) Close() {
	_ = e.srv.Close()
	if e.dir != "" {
		_ = os.RemoveAll(e.dir)
	} else {
		_ = os.Remove(e.Socket)
	}
}

// Requests are the requests answered so far (pings left out).
func (e *Engine) Requests() []Request {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Request(nil), e.requests...)
}

// Reset forgets the requests answered so far.
func (e *Engine) Reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.requests = nil
}

var versioned = regexp.MustCompile(`^/v(1\.[0-9]+)(/.*)$`)

type apiError struct {
	status int
	msg    string
}

func (e *Engine) serve(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if m := versioned.FindStringSubmatch(p); m != nil {
		p = m[2]
	}
	if p == "/_ping" {
		h := w.Header()
		h.Set("Api-Version", "1.47")
		h.Set("Ostype", "linux")
		h.Set("Docker-Experimental", "false")
		h.Set("Builder-Version", "2")
		h.Set("Micropod-Engine", "1")
		h.Set("Cache-Control", "no-cache, no-store, must-revalidate")
		h.Set("Pragma", "no-cache")
		h.Set("Content-Type", "text/plain; charset=utf-8")
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte("OK"))
		}
		return
	}
	if e.BuildKit != nil && r.Method == http.MethodPost {
		switch p {
		case "/grpc":
			e.BuildKit.ServeGRPC(w, r)
			return
		case "/session":
			e.BuildKit.ServeSession(w, r)
			return
		}
	}
	var body []byte
	if !isArchivePut(r, p) {
		body, _ = io.ReadAll(r.Body)
	}
	var auth []byte
	if v := r.Header.Get("X-Registry-Auth"); v != "" {
		auth, _ = base64.URLEncoding.DecodeString(v)
		if auth == nil {
			auth = []byte("<undecodable " + v + ">")
		}
	}
	e.mu.Lock()
	e.requests = append(e.requests, Request{Method: r.Method, Path: p, Query: r.URL.RawQuery, Body: body, Auth: auth})
	e.mu.Unlock()
	if err := e.route(w, r, p, body); err != nil {
		writeJSON(w, err.status, map[string]string{"message": err.msg})
	}
}

func isArchivePut(r *http.Request, p string) bool {
	return r.Method == http.MethodPut && strings.HasSuffix(p, "/archive")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	_ = enc.Encode(v)
}

func q(r *http.Request, k string) string { return r.URL.Query().Get(k) }

func truthy(s string) bool { return s == "1" || strings.EqualFold(s, "true") }

func (e *Engine) route(w http.ResponseWriter, r *http.Request, p string, body []byte) *apiError {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	m := r.Method
	switch {
	case p == "/version" && m == "GET":
		writeJSON(w, 200, map[string]any{"Platform": map[string]string{"Name": "Micropod Engine"}, "Version": "27.5.1",
			"ApiVersion": "1.47", "MinAPIVersion": "1.24", "Os": "linux", "Arch": "arm64", "KernelVersion": "6.12.0",
			"GitCommit": "fake", "GoVersion": "go1.22", "BuildTime": "2019-06-01T00:00:00.000000000+00:00"})
	case p == "/info" && m == "GET":
		writeJSON(w, 200, map[string]any{"ID": "fake", "Name": "micropod", "ServerVersion": "27.5.1", "OSType": "linux",
			"Architecture": "aarch64", "Swarm": map[string]any{"LocalNodeState": "inactive", "ControlAvailable": false},
			"SystemTime": Epoch.Add(2 * time.Hour).Format(time.RFC3339Nano)})
	case parts[0] == "containers":
		return e.containersRoute(w, r, parts, body)
	case parts[0] == "exec" && len(parts) == 3:
		return e.execRoute(w, r, parts[1], parts[2], body)
	case parts[0] == "images":
		return e.imagesRoute(w, r, parts, body)
	case parts[0] == "volumes":
		return e.volumesRoute(w, r, parts, body)
	case parts[0] == "networks":
		return e.networksRoute(w, r, parts, body)
	case p == "/system/df" && m == "GET":
		e.df(w)
	case p == "/events" && m == "GET":
		e.eventsStream(w, r)
	case p == "/commit" && m == "POST":
		return e.commit(w, r)
	case p == "/auth" && m == "POST":
		return e.login(w, body)
	case p == "/micropod/registry/manifest" && m == "GET":
		return e.registryRead(w, r, false)
	case p == "/micropod/registry/blob" && m == "GET":
		return e.registryRead(w, r, true)
	case p == "/build/prune" && m == "POST":
		writeJSON(w, 200, map[string]any{"CachesDeleted": nil, "SpaceReclaimed": 0})
	case parts[0] == "plugins":
		return &apiError{404, "plugin \"" + strings.Join(parts[1:len(parts)-1], "/") + "\" not found"}
	default:
		return &apiError{404, "page not found"}
	}
	return nil
}

// Containers.

func (e *Engine) findContainer(ref string) *Container {
	c, _ := e.lookupContainer(ref)
	return c
}

// lookupContainer is a container by ID, name or ID prefix, or the engine's
// error: an ID prefix more than one container has is the Micropod engine's
// 409 (guest/runner dockerEngine.lookup), dockerd's 400 under Moby
// (moby container/view.go); one none has is 404.
func (e *Engine) lookupContainer(ref string) (*Container, *apiError) {
	key := strings.TrimPrefix(ref, "/")
	for _, c := range e.containers {
		if c.ID == key || c.Name == key {
			return c, nil
		}
	}
	var found *Container
	for _, c := range e.containers {
		if key != "" && strings.HasPrefix(c.ID, key) {
			if found == nil {
				found = c
				continue
			}
			if e.Moby {
				return nil, &apiError{400, "multiple IDs found with provided prefix: " + key}
			}
			return nil, &apiError{409, "ambiguous container ID"}
		}
	}
	if found == nil {
		return nil, noSuchContainer(ref)
	}
	return found, nil
}

func noSuchContainer(ref string) *apiError { return &apiError{404, "No such container: " + ref} }

func (c *Container) status() string {
	switch c.State {
	case "running":
		if c.Health != nil {
			return "Up 2 hours (" + c.Health.Status + ")"
		}
		return "Up 2 hours"
	case "paused":
		return "Up 2 hours (Paused)"
	case "exited":
		return fmt.Sprintf("Exited (%d) 2 hours ago", c.ExitCode)
	}
	return "Created"
}

func (c *Container) command() string {
	return strings.Join(c.Cmd, " ")
}

func (e *Engine) summary(c *Container, size bool) map[string]any {
	ports := c.Ports
	if ports == nil {
		ports = []map[string]any{}
	}
	nets := map[string]any{}
	for _, n := range c.Networks {
		nets[n] = map[string]any{"NetworkID": e.networkID(n), "IPAddress": "172.17.0.2", "Gateway": "172.17.0.1"}
	}
	mounts := []map[string]any{}
	for _, m := range c.Mounts {
		mounts = append(mounts, m)
	}
	s := map[string]any{
		"Id": c.ID, "Names": []string{"/" + c.Name}, "Image": c.Image, "ImageID": c.ImageID, "Command": c.command(),
		"Created": c.Created.Unix(), "Ports": ports, "Labels": c.Labels, "State": c.State, "Status": c.status(),
		"NetworkSettings": map[string]any{"Networks": nets}, "Mounts": mounts,
	}
	if e.Moby {
		s["HostConfig"] = map[string]any{"NetworkMode": "bridge"}
	}
	if size {
		s["SizeRw"] = 12288
		s["SizeRootFs"] = 4273838
	}
	return s
}

func (e *Engine) networkID(name string) string {
	for _, n := range e.networks {
		if n.Name == name {
			return n.ID
		}
	}
	return ""
}

func parseFilters(r *http.Request) map[string]map[string]bool {
	f := map[string]map[string]bool{}
	if s := q(r, "filters"); s != "" {
		_ = json.Unmarshal([]byte(s), &f)
	}
	return f
}

func labelMatch(labels map[string]string, wanted map[string]bool) bool {
	for l := range wanted {
		k, v, hasV := strings.Cut(l, "=")
		got, ok := labels[k]
		if !ok || hasV && got != v {
			return false
		}
	}
	return true
}

func (e *Engine) containersRoute(w http.ResponseWriter, r *http.Request, parts []string, body []byte) *apiError {
	e.mu.Lock()
	m := r.Method
	if len(parts) == 2 && parts[1] == "json" && m == "GET" {
		defer e.mu.Unlock()
		f := parseFilters(r)
		all := truthy(q(r, "all"))
		limit, _ := strconv.Atoi(q(r, "limit"))
		out := []map[string]any{}
		for _, c := range e.containers {
			if !all && c.State != "running" && c.State != "paused" && limit <= 0 && len(f["status"]) == 0 {
				continue
			}
			if len(f["status"]) > 0 && !f["status"][c.State] {
				continue
			}
			if len(f["label"]) > 0 && !labelMatch(c.Labels, f["label"]) {
				continue
			}
			if len(f["name"]) > 0 {
				match := false
				for n := range f["name"] {
					match = match || strings.Contains(c.Name, n)
				}
				if !match {
					continue
				}
			}
			out = append(out, e.summary(c, truthy(q(r, "size"))))
			if limit > 0 && len(out) == limit {
				break
			}
		}
		writeJSON(w, 200, out)
		return nil
	}
	if len(parts) == 2 && parts[1] == "create" && m == "POST" {
		defer e.mu.Unlock()
		return e.create(w, r, body)
	}
	if len(parts) == 2 && parts[1] == "prune" && m == "POST" {
		defer e.mu.Unlock()
		var deleted []string
		kept := e.containers[:0]
		for _, c := range e.containers {
			if c.State == "running" || c.State == "paused" {
				kept = append(kept, c)
				continue
			}
			deleted = append(deleted, c.ID)
		}
		e.containers = kept
		writeJSON(w, 200, map[string]any{"ContainersDeleted": deleted, "SpaceReclaimed": 12288 * len(deleted)})
		return nil
	}
	if len(parts) < 2 {
		e.mu.Unlock()
		return &apiError{404, "page not found"}
	}
	c, missing := e.lookupContainer(parts[1])
	if missing != nil {
		e.mu.Unlock()
		return missing
	}
	op := ""
	if len(parts) > 2 {
		op = parts[2]
	}
	switch {
	case op == "" && m == "DELETE":
		defer e.mu.Unlock()
		if c.State == "running" && !truthy(q(r, "force")) {
			return &apiError{409, fmt.Sprintf("cannot remove container \"/%s\": container is running: stop the container before removing or force remove", c.Name)}
		}
		e.remove(c)
		if truthy(q(r, "v")) {
			// As dockerd: the container's anonymous volumes, not its
			// named ones.
			for _, m := range c.Mounts {
				name, _ := m["Name"].(string)
				if v := e.findVolume(name); v != nil && v.Anonymous {
					e.volumes = slices.DeleteFunc(e.volumes, func(x *Volume) bool { return x == v })
				}
			}
		}
		w.WriteHeader(204)
	case op == "json" && m == "GET":
		body := e.inspect(c, truthy(q(r, "size")))
		later := ""
		var attached []*attachment
		if c.laterReady {
			later, c.later, c.laterReady = c.later, "", false
			attached = append(attached, c.attached...)
		}
		tty := c.Tty
		e.mu.Unlock()
		writeJSON(w, 200, body)
		if later != "" {
			go e.executeCmd(c, []string{"sh", "-c", later}, attached, nil, tty)
		}
	case op == "start" && m == "POST":
		if c.State == "running" {
			e.mu.Unlock()
			w.WriteHeader(304)
			return nil
		}
		prog := c.Cmd
		if len(prog) > 0 && !known(prog[0]) {
			c.State, c.ExitCode = "exited", 127
			if auto, _ := c.HostConfig["AutoRemove"].(bool); auto {
				e.remove(c)
			}
			e.mu.Unlock()
			return &apiError{400, fmt.Sprintf("failed to create task for container: failed to create shim task: OCI runtime create failed: runc create failed: unable to start container process: error during container init: exec: %q: executable file not found in $PATH: unknown", prog[0])}
		}
		c.State = "running"
		if hc, ok := c.Config["Healthcheck"].(map[string]any); ok {
			// A healthcheck answers at once: "false" or "exit 1" fails it;
			// one that sleeps never answers (it stays starting).
			var test []string
			for _, v := range asList(hc["Test"]) {
				test = append(test, fmt.Sprint(v))
			}
			if len(test) > 0 && test[0] != "NONE" {
				status := "healthy"
				if last := test[len(test)-1]; last == "false" || strings.Contains(last, "exit 1") {
					status = "unhealthy"
				} else if slices.Contains(test, "sleep") {
					status = "starting"
				}
				c.Health = &struct{ Status string }{status}
			}
		}
		e.emitLocked(c, "start", nil)
		e.mu.Unlock()
		w.WriteHeader(204)
		go e.runContainer(c)
	case op == "stop" && m == "POST", op == "kill" && m == "POST":
		defer e.mu.Unlock()
		if op == "stop" && e.StopDelay > 0 {
			// A container slow to stop (its process ignores SIGTERM until
			// the timeout): a kill meanwhile ends it.
			e.mu.Unlock()
			time.Sleep(e.StopDelay)
			e.mu.Lock()
		}
		if c.State != "running" && c.State != "paused" {
			if op == "kill" {
				return &apiError{409, fmt.Sprintf("cannot kill container: %s: container %s is not running", parts[1], c.ID)}
			}
			w.WriteHeader(304)
			return nil
		}
		code := 143
		if op == "kill" && q(r, "signal") != "" && q(r, "signal") != "KILL" && q(r, "signal") != "SIGKILL" && q(r, "signal") != "9" {
			code = 130
		} else if op == "kill" {
			code = 137
		}
		e.exit(c, code)
		w.WriteHeader(204)
	case op == "restart" && m == "POST":
		defer e.mu.Unlock()
		c.State = "running"
		w.WriteHeader(204)
	case (op == "pause" || op == "unpause") && m == "POST":
		defer e.mu.Unlock()
		if op == "pause" {
			if c.State != "running" {
				return &apiError{409, fmt.Sprintf("container %s is not running", c.ID)}
			}
			c.State = "paused"
		} else {
			if c.State != "paused" {
				return &apiError{409, fmt.Sprintf("container %s is not paused", c.ID)}
			}
			c.State = "running"
		}
		w.WriteHeader(204)
	case op == "rename" && m == "POST":
		defer e.mu.Unlock()
		name := q(r, "name")
		if other := e.findContainer(name); other != nil && other.Name == name {
			return &apiError{409, fmt.Sprintf("Conflict. The container name \"/%s\" is already in use by container \"%s\". You have to remove (or rename) that container to be able to reuse that name.", name, other.ID)}
		}
		c.Name = name
		w.WriteHeader(204)
	case op == "wait" && m == "POST":
		cond := q(r, "condition")
		ch := make(chan int, 1)
		switch {
		case cond == "removed":
			c.removed = append(c.removed, ch)
		case cond == "next-exit" || c.State == "running" || c.State == "paused":
			c.waiters = append(c.waiters, ch)
		default:
			ch <- c.ExitCode
		}
		e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		code := <-ch
		_ = json.NewEncoder(w).Encode(map[string]any{"StatusCode": code, "Error": nil})
	case op == "logs" && m == "GET":
		logs := append([]frame(nil), c.Logs...)
		tty := c.Tty
		e.mu.Unlock()
		writeLogs(w, r, logs, tty)
	case op == "top" && m == "GET":
		defer e.mu.Unlock()
		if c.State != "running" {
			return &apiError{409, fmt.Sprintf("container %s is not running", c.ID)}
		}
		writeJSON(w, 200, map[string]any{"Titles": []string{"UID", "PID", "PPID", "C", "STIME", "TTY", "TIME", "CMD"},
			"Processes": [][]string{{"root", "4242", "4221", "0", "00:00", "?", "00:00:00", c.command()}}})
	case op == "export" && m == "GET":
		defer e.mu.Unlock()
		e.exportContainer(w, c)
	case op == "changes" && m == "GET":
		defer e.mu.Unlock()
		writeJSON(w, 200, []map[string]any{{"Path": "/tmp", "Kind": 0}, {"Path": "/tmp/cache", "Kind": 1},
			{"Path": "/etc/old.conf", "Kind": 2}})
	case op == "stats" && m == "GET":
		defer e.mu.Unlock()
		writeJSON(w, 200, statsSample(c))
	case op == "resize" && m == "POST":
		defer e.mu.Unlock()
		w.WriteHeader(200)
	case op == "attach" && m == "POST":
		e.mu.Unlock()
		e.attach(w, r, c)
	case op == "exec" && m == "POST":
		defer e.mu.Unlock()
		if c.State != "running" {
			return &apiError{409, fmt.Sprintf("container %s is not running", c.ID)}
		}
		var req struct {
			Cmd         []string
			Tty         bool
			AttachStdin bool
		}
		_ = json.Unmarshal(body, &req)
		e.seq++
		x := &Exec{ID: ID("exec", e.seq), Container: c.ID, Cmd: req.Cmd, Tty: req.Tty, AttachStdin: req.AttachStdin}
		e.execs[x.ID] = x
		writeJSON(w, 201, map[string]string{"Id": x.ID})
	case op == "archive":
		defer e.mu.Unlock()
		return e.archive(w, r, c)
	default:
		e.mu.Unlock()
		return &apiError{404, "page not found"}
	}
	return nil
}

func statsSample(c *Container) map[string]any {
	return map[string]any{
		"read": "2019-06-01T00:10:00.000000000Z", "preread": "2019-06-01T00:09:59.000000000Z",
		"name": "/" + c.Name, "id": c.ID,
		"pids_stats":   map[string]any{"current": 3},
		"blkio_stats":  map[string]any{"io_service_bytes_recursive": []map[string]any{{"major": 254, "minor": 0, "op": "read", "value": 1048576}, {"major": 254, "minor": 0, "op": "write", "value": 4096}}},
		"cpu_stats":    map[string]any{"cpu_usage": map[string]any{"total_usage": 2000000000}, "system_cpu_usage": 40000000000, "online_cpus": 4},
		"precpu_stats": map[string]any{"cpu_usage": map[string]any{"total_usage": 1000000000}, "system_cpu_usage": 30000000000, "online_cpus": 4},
		"memory_stats": map[string]any{"usage": 10485760, "limit": 2147483648, "stats": map[string]any{"inactive_file": 2097152}},
		"networks":     map[string]any{"eth0": map[string]any{"rx_bytes": 1536, "tx_bytes": 1024}},
	}
}

func (e *Engine) inspect(c *Container, size bool) map[string]any {
	// The Micropod engine's shape (guest/runner: dockerContainer.inspect):
	// its own config with HostConfig inside it, a State without Pid, no
	// Path, Args, LogPath or GraphDriver.
	running := c.State == "running" || c.State == "paused"
	env := []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	if v, ok := c.Config["Env"].([]any); ok {
		for _, s := range v {
			env = append(env, fmt.Sprint(s))
		}
	}
	hc := map[string]any{"PortBindings": map[string]any{}, "PublishAllPorts": false, "Binds": nil, "Mounts": nil,
		"AutoRemove": false, "ReadonlyRootfs": false, "Memory": 0, "NanoCpus": 0, "CpuQuota": 0, "CpuPeriod": 0,
		"PidsLimit": nil, "NetworkMode": "bridge", "LogConfig": map[string]any{"Type": "json-file", "Config": map[string]any{}},
		"CapDrop": nil, "RestartPolicy": map[string]any{"Name": "no", "MaximumRetryCount": 0}, "ShmSize": 67108864}
	for k, v := range c.HostConfig {
		switch k {
		case "PortBindings", "Binds", "AutoRemove", "ReadonlyRootfs", "Memory", "NanoCpus", "NetworkMode", "Dns",
			"ExtraHosts", "Init", "Tmpfs", "RestartPolicy", "CapDrop":
			hc[k] = v
		}
	}
	if v, _ := hc["NetworkMode"].(string); v == "default" {
		hc["NetworkMode"] = "bridge"
	}
	exposed := map[string]any{}
	for _, p := range c.Ports {
		exposed[fmt.Sprintf("%v/%v", p["PrivatePort"], p["Type"])] = map[string]any{}
	}
	if v, ok := c.Config["ExposedPorts"].(map[string]any); ok {
		for k := range v {
			exposed[k] = map[string]any{}
		}
	}
	config := map[string]any{"ExposedPorts": exposed, "Image": c.Image, "WorkingDir": "", "User": "",
		"Hostname": c.ID[:12], "Entrypoint": nil, "Cmd": c.Cmd, "Env": env, "Labels": c.Labels, "HostConfig": hc,
		"AttachStdin": false, "AttachStdout": true, "AttachStderr": true, "Tty": c.Tty, "OpenStdin": c.OpenStdin,
		"StdinOnce": false}
	if c.Health != nil {
		config["Healthcheck"] = map[string]any{"Test": []string{"CMD-SHELL", "true"}, "Interval": 5000000000, "Retries": 3}
	}
	state := map[string]any{"Status": c.State, "Running": running, "Paused": c.State == "paused", "Restarting": false,
		"Dead": false, "OOMKilled": false, "ExitCode": c.ExitCode,
		"StartedAt":  c.Created.Add(time.Second).Format(time.RFC3339Nano),
		"FinishedAt": "0001-01-01T00:00:00Z", "Error": "", "LogError": ""}
	if c.State == "exited" {
		state["FinishedAt"] = c.Created.Add(2 * time.Second).Format(time.RFC3339Nano)
	}
	if c.Health != nil {
		state["Health"] = map[string]any{"Status": c.Health.Status, "FailingStreak": 0, "Log": []map[string]any{{
			"Start": Epoch.Add(time.Hour).Format(time.RFC3339Nano), "End": Epoch.Add(time.Hour + time.Second).Format(time.RFC3339Nano),
			"ExitCode": 0, "Output": "ok\n"}}}
	}
	ip := ""
	if running {
		ip = "172.17.0.2"
	}
	nets := map[string]any{}
	for _, n := range c.Networks {
		ep := map[string]any{"NetworkID": e.networkID(n), "EndpointID": "", "Gateway": "", "IPAddress": ip,
			"MacAddress": "", "IPPrefixLen": 0, "Aliases": nil}
		if running {
			ep["EndpointID"], ep["Gateway"], ep["MacAddress"], ep["IPPrefixLen"] = ID("endpoint", len(c.Name)),
				"172.17.0.1", "02:42:ac:11:00:02", 16
		}
		nets[n] = ep
	}
	mounts := []map[string]any{}
	for _, m := range c.Mounts {
		mounts = append(mounts, m)
	}
	out := map[string]any{
		"Id": c.ID, "Name": "/" + c.Name, "Created": c.Created.Format(time.RFC3339Nano), "Image": c.ImageID,
		"Config": config, "HostConfig": hc, "Driver": "overlayfs", "Platform": "linux", "RestartCount": 0,
		"State": state, "Mounts": mounts,
		"NetworkSettings": map[string]any{"Ports": inspectPorts(c), "IPAddress": ip, "Networks": nets},
	}
	if size {
		out["SizeRw"] = 12288
		out["SizeRootFs"] = 4273838
	}
	return out
}

// inspectPorts are a container's ports as inspect shows them.
func inspectPorts(c *Container) map[string]any {
	out := map[string]any{}
	if c.State != "running" && c.State != "paused" {
		return out
	}
	for _, p := range c.Ports {
		key := fmt.Sprintf("%v/%v", p["PrivatePort"], p["Type"])
		pub, ok := p["PublicPort"]
		if !ok {
			if _, seen := out[key]; !seen {
				out[key] = nil
			}
			continue
		}
		list, _ := out[key].([]any)
		out[key] = append(list, map[string]any{"HostIp": p["IP"], "HostPort": fmt.Sprint(pub)})
	}
	return out
}

func (e *Engine) remove(c *Container) {
	for i, x := range e.containers {
		if x == c {
			e.containers = append(e.containers[:i], e.containers[i+1:]...)
			break
		}
	}
	for _, ch := range c.removed {
		ch <- c.ExitCode
	}
	c.removed = nil
}

// emitLocked records a container event and sends it to the open event
// streams (the caller holds e.mu).
func (e *Engine) emitLocked(c *Container, action string, extra map[string]string) {
	attrs := map[string]string{"image": c.Image, "name": c.Name}
	for k, v := range c.Labels {
		attrs[k] = v
	}
	for k, v := range extra {
		attrs[k] = v
	}
	ev := Event{Type: "container", Action: action, ID: c.ID, Attributes: attrs, Time: Epoch.Add(3 * time.Hour)}
	e.events = append(e.events, ev)
	for _, ch := range e.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (e *Engine) exit(c *Container, code int) {
	if c.State == "running" || c.State == "paused" {
		e.emitLocked(c, "die", map[string]string{"exitCode": strconv.Itoa(code)})
	}
	c.State, c.ExitCode = "exited", code
	for _, ch := range c.waiters {
		ch <- code
	}
	c.waiters = nil
	for _, a := range c.attached {
		_ = a.rw.Flush()
		if uc, ok := a.conn.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
		_ = a.conn.Close()
	}
	c.attached = nil
	if auto, _ := c.HostConfig["AutoRemove"].(bool); auto {
		e.remove(c)
	}
}

func (e *Engine) findImage(ref string) *Image {
	norm := strings.TrimPrefix(strings.TrimPrefix(ref, "docker.io/"), "library/")
	if !strings.Contains(norm, ":") && !strings.Contains(norm, "@") && !strings.HasPrefix(ref, "sha256:") {
		norm += ":latest"
	}
	for _, img := range e.images {
		if img.ID == ref || img.ID == "sha256:"+ref || strings.HasPrefix(strings.TrimPrefix(img.ID, "sha256:"), strings.TrimPrefix(ref, "sha256:")) && len(strings.TrimPrefix(ref, "sha256:")) >= 4 {
			return img
		}
		for _, t := range img.RepoTags {
			if t == norm {
				return img
			}
		}
	}
	return nil
}

func (e *Engine) create(w http.ResponseWriter, r *http.Request, body []byte) *apiError {
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return &apiError{400, "invalid JSON: " + err.Error()}
	}
	if hc, ok := req["HostConfig"].(map[string]any); ok {
		if priv, _ := hc["Privileged"].(bool); priv {
			// The Micropod engine's refusal (guest/runner/docker_create_options_linux.go).
			return &apiError{400, PrivilegedRefusal}
		}
		keys := make([]string, 0, len(hc))
		for k := range hc {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if why, refused := sharedKernelRefusals[k]; refused && !emptyOption(hc[k]) {
				return &apiError{400, why}
			}
		}
		for _, f := range []struct{ field, flag, name string }{{"IpcMode", "--ipc", "IPC"}, {"UTSMode", "--uts", "UTS"},
			{"UsernsMode", "--userns", "user"}, {"CgroupnsMode", "--cgroupns", "cgroup"}} {
			mode, _ := hc[f.field].(string)
			switch {
			case mode == "host":
				return &apiError{400, fmt.Sprintf("%s=host is not available on a shared engine: the machine's %s namespace is shared by every job on it", f.flag, f.name)}
			case strings.HasPrefix(mode, "container:"):
				return &apiError{400, fmt.Sprintf("%s=%s is not available: a container's %s namespace is its own, never another container's", f.flag, mode, f.name)}
			}
		}
	}
	image, _ := req["Image"].(string)
	img := e.findImage(image)
	if img == nil {
		ref := image
		if !strings.Contains(ref, ":") {
			ref += ":latest"
		}
		return &apiError{404, "No such image: " + ref}
	}
	name := q(r, "name")
	if name != "" {
		if other := e.findContainer(name); other != nil && other.Name == name {
			return &apiError{409, fmt.Sprintf("Conflict. The container name \"/%s\" is already in use by container \"%s\". You have to remove (or rename) that container to be able to reuse that name.", name, other.ID)}
		}
	}
	e.seq++
	id := ID("container", e.seq)
	if name == "" {
		name = "fake_" + strconv.Itoa(e.seq)
	}
	var cmd []string
	if v, ok := req["Cmd"].([]any); ok {
		for _, s := range v {
			cmd = append(cmd, fmt.Sprint(s))
		}
	}
	if len(cmd) == 0 {
		cmd = img.Cmd
	}
	if v, ok := req["Entrypoint"].([]any); ok && len(v) > 0 && fmt.Sprint(v[0]) != "" {
		var ep []string
		for _, s := range v {
			ep = append(ep, fmt.Sprint(s))
		}
		cmd = append(ep, cmd...)
	}
	labels := map[string]string{}
	if v, ok := req["Labels"].(map[string]any); ok {
		for k, s := range v {
			labels[k] = fmt.Sprint(s)
		}
	}
	tty, _ := req["Tty"].(bool)
	stdin, _ := req["OpenStdin"].(bool)
	c := e.newContainer(id, name, img, cmd, tty, stdin, labels, Epoch.Add(time.Duration(30+e.seq)*time.Second))
	c.Image = image
	c.Config = req
	if hc, ok := req["HostConfig"].(map[string]any); ok {
		c.HostConfig = hc
		e.attachCreated(c, req, hc)
	}
	e.containers = append([]*Container{c}, e.containers...)
	writeJSON(w, 201, map[string]any{"Id": id, "Warnings": []string{}})
	return nil
}

// attachCreated puts a new container on the user networks its create names
// (NetworkMode and its endpoints), and mounts the named volumes its binds
// name, as an engine does; a container on the default network stays on
// bridge.
func (e *Engine) attachCreated(c *Container, req, hc map[string]any) {
	mode, _ := hc["NetworkMode"].(string)
	if n := e.findNetwork(mode); n != nil && !n.Builtin {
		nets := []string{n.Name}
		if nc, ok := req["NetworkingConfig"].(map[string]any); ok {
			if eps, ok := nc["EndpointsConfig"].(map[string]any); ok {
				for name := range eps {
					if other := e.findNetwork(name); other != nil && other.Name != n.Name {
						nets = append(nets, other.Name)
					}
				}
			}
		}
		sort.Strings(nets[1:])
		c.Networks = nets
	}
	// Published ports, as the engine lists them: an ephemeral host port
	// where none is named.
	if pb, ok := hc["PortBindings"].(map[string]any); ok && len(pb) > 0 {
		var keys []string
		for k := range pb {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			port, proto, _ := strings.Cut(k, "/")
			private, _ := strconv.Atoi(port)
			for _, b := range asList(pb[k]) {
				m, _ := b.(map[string]any)
				ip, _ := m["HostIp"].(string)
				host, _ := m["HostPort"].(string)
				public, _ := strconv.Atoi(host)
				if public == 0 {
					e.ephemeral++
					public = 32767 + e.ephemeral
				}
				if ip == "" {
					ip = "0.0.0.0"
				}
				c.Ports = append(c.Ports, map[string]any{"IP": ip, "PrivatePort": private, "PublicPort": public, "Type": proto})
			}
		}
	}
	binds, _ := hc["Binds"].([]any)
	targets := map[string]bool{}
	for _, b := range binds {
		parts := strings.Split(fmt.Sprint(b), ":")
		if len(parts) < 2 {
			continue
		}
		targets[parts[1]] = true
		for _, v := range e.volumes {
			if v.Name == parts[0] {
				c.Mounts = append(c.Mounts, e.volumeMount(v, parts[1], len(parts) < 3 || !strings.HasPrefix(parts[2], "ro")))
			}
		}
	}
	// The Mounts API, as dockerd: a volume with no source is a new
	// anonymous one, a named one is made when missing; a bind is listed
	// as the bind it is.
	for _, item := range asList(hc["Mounts"]) {
		m, _ := item.(map[string]any)
		typ, _ := m["Type"].(string)
		source, _ := m["Source"].(string)
		target, _ := m["Target"].(string)
		ro, _ := m["ReadOnly"].(bool)
		targets[target] = true
		switch typ {
		case "volume":
			v := e.findVolume(source)
			if v == nil {
				v = e.newVolume(source)
			}
			c.Mounts = append(c.Mounts, e.volumeMount(v, target, !ro))
		case "bind":
			c.Mounts = append(c.Mounts, map[string]any{"Type": "bind", "Source": source, "Destination": target,
				"Mode": "", "RW": !ro, "Propagation": "rprivate"})
		}
	}
	// The image's VOLUMEs no mount covers: anonymous volumes.
	if img := e.findImage(c.Image); img != nil {
		for _, path := range img.Volumes {
			if !targets[path] {
				c.Mounts = append(c.Mounts, e.volumeMount(e.newVolume(""), path, true))
			}
		}
	}
}

func (e *Engine) findVolume(name string) *Volume {
	for _, v := range e.volumes {
		if name != "" && v.Name == name {
			return v
		}
	}
	return nil
}

// newVolume makes a volume: named, or (name "") anonymous, as dockerd
// names and labels those.
func (e *Engine) newVolume(name string) *Volume {
	v := &Volume{Name: name, Driver: "local", Created: Epoch.Add(time.Hour)}
	if name == "" {
		// Counted apart: the other objects' IDs stay as they were.
		e.anonymous++
		v.Name, v.Anonymous = ID("anonymous", e.anonymous), true
		v.Labels = map[string]string{"com.docker.volume.anonymous": ""}
	}
	e.volumes = append(e.volumes, v)
	return v
}

func (e *Engine) volumeMount(v *Volume, target string, rw bool) map[string]any {
	return map[string]any{"Type": "volume", "Name": v.Name, "Source": "/var/lib/docker/volumes/" + v.Name + "/_data",
		"Destination": target, "Driver": v.Driver, "Mode": "", "RW": rw, "Propagation": ""}
}

// PrivilegedRefusal is the Micropod engine's answer to --privileged on a
// shared machine.
const PrivilegedRefusal = "--privileged is not available on a shared engine: a privileged container has every capability and device of the machine's kernel, which every job on the machine shares (build images with the default builder, or run the job on a machine of its own). The machine's owner can allow privileged containers with `micropod machine cache policy --privileged host` (requests on the machine's own Docker socket) or `--privileged trusted` (also a trusted job's own Docker socket)."

// sharedKernelRefusals are some of the Micropod engine's refusals of
// create options on a shared machine, in its words.
var sharedKernelRefusals = map[string]string{
	"CapAdd":         "--cap-add is not available on a shared engine: the added capabilities act on the machine's kernel, which every job on the machine shares. The machine's owner can allow privileged containers with `micropod machine cache policy --privileged host` (requests on the machine's own Docker socket) or `--privileged trusted` (also a trusted job's own Docker socket).",
	"Devices":        "--device is not available on a shared engine: a host device is the machine's, shared by every job on it. The machine's owner can allow privileged containers with `micropod machine cache policy --privileged host` (requests on the machine's own Docker socket) or `--privileged trusted` (also a trusted job's own Docker socket).",
	"DeviceRequests": "--gpus is not available: the machine has no GPU to share",
	"CgroupParent":   "--cgroup-parent is not available on a shared engine: a container's cgroup is placed by the engine, beside other jobs' and never inside them",
	"OomKillDisable": "--oom-kill-disable is not available on a shared engine: a container that cannot be killed when out of memory would take the machine's memory from every job",
	"Runtime":        "--runtime is not available: this engine runs every container with its own runtime",
	"Isolation":      "--isolation is not available: this engine runs Linux containers only",
	"StorageOpt":     "--storage-opt is not available: this engine's storage takes no per-container options",
	"VolumeDriver":   "--volume-driver is not available: this engine's volumes are local only",
}

func emptyOption(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case string:
		return x == ""
	case float64:
		return x == 0
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

// Programs.

var known = func(cmd string) bool {
	switch cmd {
	case "echo", "sh", "cat", "sleep", "true", "false", "printf":
		return true
	}
	return false
}

// run interprets a command: echo (">&2" for stderr), exit N, cat (echoes
// stdin), sleep (keeps running), true and false.
func run(cmd []string, stdin io.Reader, out func(stream byte, text string)) (code int, keepRunning bool) {
	if len(cmd) == 0 {
		return 0, false
	}
	switch cmd[0] {
	case "sleep":
		return 0, true
	case "true":
		return 0, false
	case "false":
		return 1, false
	case "cat":
		if stdin != nil {
			data, _ := io.ReadAll(stdin)
			if len(data) > 0 {
				out(1, string(data))
			}
		}
		return 0, false
	case "echo":
		out(1, strings.Join(cmd[1:], " ")+"\n")
		return 0, false
	case "sh":
		if len(cmd) >= 3 && cmd[1] == "-c" {
			for _, stmt := range strings.Split(cmd[2], ";") {
				stmt = strings.TrimSpace(stmt)
				switch {
				case strings.HasPrefix(stmt, "exit "):
					n, _ := strconv.Atoi(strings.TrimSpace(stmt[5:]))
					return n, false
				case strings.HasPrefix(stmt, "echo "):
					text := strings.TrimSpace(stmt[5:])
					stream := byte(1)
					if strings.HasSuffix(text, ">&2") {
						stream, text = 2, strings.TrimSpace(strings.TrimSuffix(text, ">&2"))
					}
					out(stream, strings.Trim(text, `"'`)+"\n")
				case strings.HasPrefix(stmt, "sleep"):
					return 0, true
				}
			}
		}
		return 0, false
	}
	return 127, false
}

func (e *Engine) runContainer(c *Container) {
	e.mu.Lock()
	attached := append([]*attachment(nil), c.attached...)
	tty := c.Tty
	e.mu.Unlock()
	var stdin io.Reader
	for _, a := range attached {
		if a.stdin {
			stdin = a.rw
		}
	}
	if stdin == nil && c.OpenStdin && len(c.Cmd) > 0 && c.Cmd[0] == "cat" {
		e.mu.Lock()
		c.waitingStdin = true
		e.mu.Unlock()
		return
	}
	if len(attached) == 0 && len(c.Cmd) == 3 && c.Cmd[0] == "sh" && c.Cmd[1] == "-c" && strings.HasPrefix(c.Cmd[2], "sleep ") {
		if _, rest, ok := strings.Cut(c.Cmd[2], ";"); ok {
			e.mu.Lock()
			c.later = strings.TrimSpace(rest)
			e.mu.Unlock()
			return
		}
	}
	e.execute(c, attached, stdin, tty)
}

// execute runs a container's program over its attachments and exits it.
func (e *Engine) execute(c *Container, attached []*attachment, stdin io.Reader, tty bool) {
	e.executeCmd(c, c.Cmd, attached, stdin, tty)
}

func (e *Engine) executeCmd(c *Container, cmd []string, attached []*attachment, stdin io.Reader, tty bool) {
	code, keep := run(cmd, stdin, func(stream byte, text string) {
		e.mu.Lock()
		c.Logs = append(c.Logs, frame{stream, text, Epoch.Add(time.Hour)})
		e.mu.Unlock()
		for _, a := range attached {
			writeFrame(a.rw, stream, text, tty)
			_ = a.rw.Flush()
		}
	})
	if keep {
		return
	}
	e.mu.Lock()
	e.exit(c, code)
	e.mu.Unlock()
}

func writeFrame(w io.Writer, stream byte, text string, tty bool) {
	if tty {
		_, _ = io.WriteString(w, strings.ReplaceAll(text, "\n", "\r\n"))
		return
	}
	var head [8]byte
	head[0] = stream
	binary.BigEndian.PutUint32(head[4:], uint32(len(text)))
	_, _ = w.Write(head[:])
	_, _ = io.WriteString(w, text)
}

func hijack(w http.ResponseWriter, tty bool) (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("no hijack")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	ct := "application/vnd.docker.multiplexed-stream"
	if tty {
		ct = "application/vnd.docker.raw-stream"
	}
	_, _ = rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: " + ct + "\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
	_ = rw.Flush()
	return conn, rw, nil
}

func (e *Engine) attach(w http.ResponseWriter, r *http.Request, c *Container) {
	e.mu.Lock()
	tty := c.Tty
	e.mu.Unlock()
	conn, rw, err := hijack(w, tty)
	if err != nil {
		return
	}
	a := &attachment{conn: conn, rw: rw, stdin: truthy(q(r, "stdin"))}
	e.mu.Lock()
	c.attached = append(c.attached, a)
	waiting := c.waitingStdin && a.stdin
	if waiting {
		c.waitingStdin = false
	}
	if c.later != "" {
		c.laterReady = true
	}
	stdinOnce, _ := c.Config["StdinOnce"].(bool)
	attached := append([]*attachment(nil), c.attached...)
	e.mu.Unlock()
	if waiting && stdinOnce {
		go e.execute(c, attached, rw, tty)
	}
}

func writeLogs(w http.ResponseWriter, r *http.Request, logs []frame, tty bool) {
	if tail := q(r, "tail"); tail != "" && tail != "all" {
		if n, err := strconv.Atoi(tail); err == nil && n < len(logs) {
			logs = logs[len(logs)-n:]
		}
	}
	w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
	w.WriteHeader(200)
	for _, f := range logs {
		if !truthy(q(r, "stdout")) && f.stream == 1 || !truthy(q(r, "stderr")) && f.stream == 2 {
			continue
		}
		text := f.text
		if truthy(q(r, "timestamps")) {
			text = f.at.Format("2006-01-02T15:04:05.000000000Z07:00") + " " + text
		}
		writeFrame(w, f.stream, text, tty)
	}
}

// Exec.

func (e *Engine) execRoute(w http.ResponseWriter, r *http.Request, id, op string, body []byte) *apiError {
	e.mu.Lock()
	x := e.execs[id]
	if x == nil {
		e.mu.Unlock()
		return &apiError{404, "No such exec instance: " + id}
	}
	switch {
	case op == "json" && r.Method == "GET":
		defer e.mu.Unlock()
		writeJSON(w, 200, map[string]any{"ID": x.ID, "Running": x.Running, "ExitCode": x.ExitCode, "ContainerID": x.Container,
			"ProcessConfig": map[string]any{"tty": x.Tty, "entrypoint": x.Cmd[0], "arguments": x.Cmd[1:]}})
		return nil
	case op == "resize" && r.Method == "POST":
		defer e.mu.Unlock()
		w.WriteHeader(201)
		return nil
	case op == "start" && r.Method == "POST":
		var req struct{ Detach, Tty bool }
		_ = json.Unmarshal(body, &req)
		e.mu.Unlock()
		if req.Detach {
			code, _ := run(x.Cmd, nil, func(byte, string) {})
			e.mu.Lock()
			x.ExitCode = code
			e.mu.Unlock()
			w.WriteHeader(200)
			return nil
		}
		conn, rw, err := hijack(w, x.Tty)
		if err != nil {
			return nil
		}
		var stdin io.Reader
		if x.AttachStdin {
			stdin = rw
		}
		if len(x.Cmd) > 0 && !known(x.Cmd[0]) {
			writeFrame(rw, 1, fmt.Sprintf("OCI runtime exec failed: exec failed: unable to start container process: exec: %q: executable file not found in $PATH: unknown\r\n", x.Cmd[0]), x.Tty)
			e.mu.Lock()
			x.ExitCode = 127
			e.mu.Unlock()
		} else {
			code, _ := run(x.Cmd, stdin, func(stream byte, text string) { writeFrame(rw, stream, text, x.Tty) })
			e.mu.Lock()
			x.ExitCode = code
			e.mu.Unlock()
		}
		_ = rw.Flush()
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
		_ = conn.Close()
		return nil
	}
	e.mu.Unlock()
	return &apiError{404, "page not found"}
}

// Archive.

func statHeader(name string, f *file) string {
	data, _ := json.Marshal(map[string]any{"name": name, "size": len(f.data), "mode": uint32(f.mode),
		"mtime": Epoch.Format(time.RFC3339), "linkTarget": linkTarget(f)})
	return base64.StdEncoding.EncodeToString(data)
}

func linkTarget(f *file) string {
	if f.mode&os.ModeSymlink != 0 {
		return f.data
	}
	return ""
}

func (e *Engine) archive(w http.ResponseWriter, r *http.Request, c *Container) *apiError {
	p := path.Clean("/" + q(r, "path"))
	f := c.Files[p]
	switch r.Method {
	case "HEAD", "GET":
		if f == nil {
			return &apiError{404, fmt.Sprintf("Could not find the file %s in container %s", q(r, "path"), c.Name)}
		}
		w.Header().Set("X-Docker-Container-Path-Stat", statHeader(path.Base(p), f))
		if r.Method == "HEAD" {
			w.WriteHeader(200)
			return nil
		}
		w.Header().Set("Content-Type", "application/x-tar")
		w.WriteHeader(200)
		tw := tar.NewWriter(w)
		base := path.Base(p)
		var names []string
		for name := range c.Files {
			if name == p || strings.HasPrefix(name, p+"/") {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		for _, name := range names {
			ff := c.Files[name]
			rel := base + strings.TrimPrefix(name, p)
			hdr := &tar.Header{Name: rel, Mode: int64(ff.mode.Perm()), ModTime: Epoch, Format: tar.FormatPAX}
			switch {
			case ff.dir:
				hdr.Typeflag, hdr.Name = tar.TypeDir, rel+"/"
			case ff.mode&os.ModeSymlink != 0:
				hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, ff.data
			default:
				hdr.Typeflag, hdr.Size = tar.TypeReg, int64(len(ff.data))
			}
			_ = tw.WriteHeader(hdr)
			if hdr.Typeflag == tar.TypeReg {
				_, _ = io.WriteString(tw, ff.data)
			}
		}
		_ = tw.Close()
		return nil
	case "PUT":
		if f == nil || !f.dir {
			return &apiError{404, fmt.Sprintf("Could not find the file %s in container %s", q(r, "path"), c.Name)}
		}
		tr := tar.NewReader(r.Body)
		for {
			hdr, err := tr.Next()
			if err != nil {
				break
			}
			name := path.Join(p, path.Clean("/"+hdr.Name))
			switch hdr.Typeflag {
			case tar.TypeDir:
				c.Files[name] = &file{dir: true, mode: os.ModeDir | os.FileMode(hdr.Mode).Perm()}
			case tar.TypeSymlink:
				c.Files[name] = &file{data: hdr.Linkname, mode: os.ModeSymlink | 0o777}
			default:
				data, _ := io.ReadAll(tr)
				c.Files[name] = &file{data: string(data), mode: os.FileMode(hdr.Mode).Perm()}
			}
		}
		w.WriteHeader(200)
		return nil
	}
	return &apiError{405, "method not allowed"}
}

// Images.

func (e *Engine) imageSummary(img *Image, manifests bool) map[string]any {
	containers := 0
	for _, c := range e.containers {
		if c.ImageID == img.ID {
			containers++
		}
	}
	tags := e.names(img.RepoTags)
	digests := e.names(img.RepoDigests)
	if !e.Moby {
		// The Micropod engine's rows (docker_image_list_linux.go): names in
		// full, no container counts, shared size or manifests.
		return map[string]any{"Architecture": "arm64", "Created": img.Created.Unix(), "Id": img.ID, "Os": "linux",
			"RepoDigests": digests, "RepoTags": tags, "Size": img.Size}
	}
	s := map[string]any{"Containers": containers, "Created": img.Created.Unix(), "Id": img.ID,
		"Labels": img.Labels, "ParentId": "", "RepoDigests": digests, "RepoTags": tags, "SharedSize": -1,
		"Size": img.Size}
	if manifests {
		var ctrs []string
		for _, c := range e.containers {
			if c.ImageID == img.ID {
				ctrs = append(ctrs, c.ID)
			}
		}
		s["Manifests"] = []map[string]any{{"ID": "sha256:" + ID("manifest", int(img.Size%97)), "Descriptor": map[string]any{},
			"Available": true, "Size": map[string]any{"Total": img.Size, "Content": img.Size / 2}, "Kind": "image",
			"ImageData": map[string]any{"Platform": map[string]any{"architecture": "arm64", "os": "linux"},
				"Containers": ctrs, "Size": map[string]any{"Unpacked": img.Size}}}}
	}
	return s
}

// names are references as the engine shows them: the Micropod engine in
// full (docker.io/library/busybox:1.36.1), dockerd short.
func (e *Engine) names(refs []string) []string {
	out := []string{}
	for _, r := range refs {
		if !e.Moby && !strings.Contains(strings.SplitN(r, "/", 2)[0], ".") {
			if !strings.Contains(r, "/") {
				r = "library/" + r
			}
			r = "docker.io/" + r
		}
		out = append(out, r)
	}
	return out
}

func dangling(img *Image) bool { return len(img.RepoTags) == 0 }

func (e *Engine) imagesRoute(w http.ResponseWriter, r *http.Request, parts []string, body []byte) *apiError {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := r.Method
	switch {
	case len(parts) > 2 && parts[len(parts)-1] == "push" && m == "POST":
		return e.push(w, r, strings.Join(parts[1:len(parts)-1], "/"))
	case len(parts) == 2 && parts[1] == "search" && m == "GET":
		return e.search(w, r)
	case len(parts) == 2 && parts[1] == "get" && m == "GET":
		return e.save(w, r, r.URL.Query()["names"])
	case len(parts) > 2 && parts[len(parts)-1] == "get" && m == "GET":
		return e.save(w, r, []string{strings.Join(parts[1:len(parts)-1], "/")})
	case len(parts) == 2 && parts[1] == "load" && m == "POST":
		return e.load(w, r, body)
	case len(parts) > 2 && parts[len(parts)-1] == "history" && m == "GET":
		return e.history(w, strings.Join(parts[1:len(parts)-1], "/"))
	case len(parts) == 2 && parts[1] == "create" && m == "POST" && q(r, "fromSrc") != "":
		return e.importImage(w, r, body)
	case len(parts) == 2 && parts[1] == "json" && m == "GET":
		f := parseFilters(r)
		out := []map[string]any{}
		for _, img := range e.images {
			if f["dangling"]["true"] && !dangling(img) {
				continue
			}
			if len(f["reference"]) > 0 {
				match := false
				for ref := range f["reference"] {
					for _, t := range img.RepoTags {
						repo, _, _ := strings.Cut(t, ":")
						if ok, _ := path.Match(ref, t); ok || ref == repo {
							match = true
						}
					}
				}
				if !match {
					continue
				}
			}
			if len(f["label"]) > 0 && !labelMatch(img.Labels, f["label"]) {
				continue
			}
			out = append(out, e.imageSummary(img, truthy(q(r, "manifests"))))
		}
		writeJSON(w, 200, out)
		return nil
	case len(parts) == 2 && parts[1] == "create" && m == "POST":
		return e.pull(w, r)
	case len(parts) == 2 && parts[1] == "prune" && m == "POST":
		f := parseFilters(r)
		all := f["dangling"]["false"]
		var deleted []map[string]string
		var reclaimed int64
		kept := e.images[:0]
		for _, img := range e.images {
			used := false
			for _, c := range e.containers {
				used = used || c.ImageID == img.ID
			}
			if used || !all && !dangling(img) {
				kept = append(kept, img)
				continue
			}
			for _, t := range e.names(img.RepoTags) {
				deleted = append(deleted, map[string]string{"Untagged": t})
			}
			deleted = append(deleted, map[string]string{"Deleted": img.ID})
			reclaimed += img.Size
		}
		e.images = kept
		writeJSON(w, 200, map[string]any{"ImagesDeleted": deleted, "SpaceReclaimed": reclaimed})
		return nil
	}
	name := strings.Join(parts[1:], "/")
	op := ""
	if i := strings.LastIndex(name, "/"); i >= 0 && (m == "GET" && strings.HasSuffix(name, "/json") || m == "POST" && strings.HasSuffix(name, "/tag")) {
		name, op = name[:i], name[i+1:]
	}
	img := e.findImage(name)
	if img == nil {
		ref := name
		if !strings.Contains(ref, ":") && !strings.HasPrefix(ref, "sha256") {
			ref += ":latest"
		}
		return &apiError{404, "No such image: " + ref}
	}
	switch {
	case op == "json":
		// The Micropod engine's shape: no Parent, Comment, Author or
		// GraphDriver; Config is the image's OCI configuration.
		config := map[string]any{"Env": []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
			"Cmd": img.Cmd}
		if img.Labels != nil {
			config["Labels"] = img.Labels
		}
		if len(img.Volumes) > 0 {
			vols := map[string]any{}
			for _, v := range img.Volumes {
				vols[v] = map[string]any{}
			}
			config["Volumes"] = vols
		}
		if strings.Contains(strings.Join(img.RepoTags, ","), "alpine") {
			config["ExposedPorts"] = map[string]any{"5432/tcp": map[string]any{}}
			config["WorkingDir"] = "/srv"
		}
		writeJSON(w, 200, map[string]any{"Id": img.ID, "RepoTags": e.names(img.RepoTags), "RepoDigests": e.names(img.RepoDigests),
			"Size": img.Size, "Os": "linux", "Architecture": "arm64", "Config": config,
			"Created": img.Created.Format(time.RFC3339Nano),
			"RootFS":  map[string]any{"Type": "layers", "Layers": []string{"sha256:" + ID("layer", int(img.Size%89))}}})
	case op == "tag":
		tag := q(r, "tag")
		if tag == "" {
			tag = "latest"
		}
		repo := strings.TrimPrefix(strings.TrimPrefix(q(r, "repo"), "docker.io/"), "library/")
		img.RepoTags = append(img.RepoTags, repo+":"+tag)
		w.WriteHeader(201)
	case m == "DELETE":
		untagOnly := len(img.RepoTags) > 1 && !strings.HasPrefix(name, "sha256:")
		for _, c := range e.containers {
			if c.ImageID == img.ID && !truthy(q(r, "force")) && !untagOnly {
				return &apiError{409, fmt.Sprintf("conflict: unable to remove repository reference %q (must force) - container %s is using its referenced image %s", name, c.ID[:12], strings.TrimPrefix(img.ID, "sha256:")[:12])}
			}
		}
		var items []map[string]string
		norm := strings.TrimPrefix(strings.TrimPrefix(name, "docker.io/"), "library/")
		if !strings.Contains(norm, ":") {
			norm += ":latest"
		}
		if len(img.RepoTags) > 1 && !strings.HasPrefix(name, "sha256:") {
			var kept []string
			for _, t := range img.RepoTags {
				if t == norm {
					items = append(items, map[string]string{"Untagged": e.names([]string{t})[0]})
				} else {
					kept = append(kept, t)
				}
			}
			img.RepoTags = kept
		} else {
			for _, t := range e.names(img.RepoTags) {
				items = append(items, map[string]string{"Untagged": t})
			}
			for _, d := range e.names(img.RepoDigests) {
				items = append(items, map[string]string{"Untagged": d})
			}
			items = append(items, map[string]string{"Deleted": img.ID})
			for i, x := range e.images {
				if x == img {
					e.images = append(e.images[:i], e.images[i+1:]...)
					break
				}
			}
		}
		writeJSON(w, 200, items)
	default:
		return &apiError{404, "page not found"}
	}
	return nil
}

func (e *Engine) pull(w http.ResponseWriter, r *http.Request) *apiError {
	from := q(r, "fromImage")
	tag := q(r, "tag")
	repo := strings.TrimPrefix(strings.TrimPrefix(from, "docker.io/"), "library/")
	if path, private := strings.CutPrefix(repo, privateRegistry+"/"); private {
		if !authorized(r) {
			return &apiError{500, fmt.Sprintf("Head \"https://%s/v2/%s/manifests/%s\": unauthorized: authentication required",
				privateRegistry, path, tag)}
		}
	} else if repo != "busybox" && repo != "alpine" && repo != "hello-world" {
		return &apiError{404, fmt.Sprintf("pull access denied for %s, repository does not exist or may require 'docker login': denied: requested access to the resource is denied", repo)}
	}
	if tag == "" {
		tag = "latest"
	}
	ref := repo + ":" + tag
	from = "library/" + repo
	if path, private := strings.CutPrefix(repo, privateRegistry+"/"); private {
		from = path
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	enc := json.NewEncoder(w)
	layer := ID("layer", len(ref))[:12]
	msgs := []map[string]any{
		{"status": "Pulling from " + from, "id": tag},
		{"status": "Pulling fs layer", "progressDetail": map[string]any{}, "id": layer},
		{"status": "Downloading", "progressDetail": map[string]any{"current": 1048576, "total": 2097152}, "progress": "[=========================>                         ]  1.049MB/2.097MB", "id": layer},
		{"status": "Verifying Checksum", "progressDetail": map[string]any{}, "id": layer},
		{"status": "Download complete", "progressDetail": map[string]any{}, "id": layer},
		{"status": "Extracting", "progressDetail": map[string]any{"current": 2097152, "total": 2097152}, "progress": "[==================================================>]  2.097MB/2.097MB", "id": layer},
		{"status": "Pull complete", "progressDetail": map[string]any{}, "id": layer},
		{"status": "Digest: sha256:" + ID("digest", len(ref))},
	}
	existing := e.findImage(ref)
	if existing != nil {
		msgs = []map[string]any{{"status": "Pulling from " + from, "id": tag},
			{"status": "Digest: sha256:" + ID("digest", len(ref))},
			{"status": "Status: Image is up to date for " + ref}}
	} else {
		msgs = append(msgs, map[string]any{"status": "Status: Downloaded newer image for " + ref})
		e.seq++
		e.images = append(e.images, &Image{ID: "sha256:" + ID("image", 100+e.seq), RepoTags: []string{ref},
			RepoDigests: []string{repo + "@sha256:" + ID("digest", len(ref))}, Size: 2097152, Created: Epoch.Add(time.Minute),
			Cmd: []string{"sh"}})
	}
	for _, m := range msgs {
		_ = enc.Encode(m)
	}
	return nil
}

// Volumes.

func (e *Engine) volumeJSON(v *Volume) map[string]any {
	// The Micropod engine's shape (volumeInfo): no Options or UsageData.
	labels := v.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	return map[string]any{"Name": v.Name, "Driver": v.Driver, "Scope": "local",
		"Mountpoint": "/var/lib/micropod/volumes/" + v.Name, "CreatedAt": v.Created.Format(time.RFC3339Nano),
		"Labels": labels}
}

func (e *Engine) volumesRoute(w http.ResponseWriter, r *http.Request, parts []string, body []byte) *apiError {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := r.Method
	switch {
	case len(parts) == 1 && m == "GET":
		f := parseFilters(r)
		out := []map[string]any{}
		for _, v := range e.volumes {
			if len(f["label"]) > 0 && !labelMatch(v.Labels, f["label"]) {
				continue
			}
			if f["dangling"]["true"] && !v.Anonymous && v.Name != "data" {
				continue
			}
			out = append(out, e.volumeJSON(v))
		}
		writeJSON(w, 200, map[string]any{"Volumes": out, "Warnings": nil})
		return nil
	case len(parts) == 2 && parts[1] == "create" && m == "POST":
		var req struct {
			Name, Driver string
			Labels       map[string]string
		}
		_ = json.Unmarshal(body, &req)
		anon := req.Name == ""
		if anon {
			e.seq++
			req.Name = ID("volume", e.seq)
		}
		for _, v := range e.volumes {
			if v.Name == req.Name {
				writeJSON(w, 201, e.volumeJSON(v))
				return nil
			}
		}
		if req.Driver == "" {
			req.Driver = "local"
		}
		v := &Volume{Name: req.Name, Driver: req.Driver, Labels: req.Labels, Anonymous: anon, Created: Epoch.Add(time.Minute)}
		e.volumes = append(e.volumes, v)
		writeJSON(w, 201, e.volumeJSON(v))
		return nil
	case len(parts) == 2 && parts[1] == "prune" && m == "POST":
		f := parseFilters(r)
		all := f["all"]["true"] || f["all"]["1"]
		var deleted []string
		kept := e.volumes[:0]
		for _, v := range e.volumes {
			if !v.Anonymous && !all {
				kept = append(kept, v)
				continue
			}
			deleted = append(deleted, v.Name)
		}
		e.volumes = kept
		writeJSON(w, 200, map[string]any{"VolumesDeleted": deleted, "SpaceReclaimed": 4096 * len(deleted)})
		return nil
	}
	name := strings.Join(parts[1:], "/")
	for i, v := range e.volumes {
		if v.Name != name {
			continue
		}
		switch m {
		case "GET":
			writeJSON(w, 200, e.volumeJSON(v))
		case "DELETE":
			var users []string
			for _, c := range e.containers {
				for _, m := range c.Mounts {
					if m["Name"] == v.Name {
						users = append(users, c.ID)
					}
				}
			}
			if len(users) > 0 {
				return &apiError{409, fmt.Sprintf("remove %s: volume is in use - [%s]", v.Name, strings.Join(users, ", "))}
			}
			e.volumes = append(e.volumes[:i], e.volumes[i+1:]...)
			w.WriteHeader(204)
		}
		return nil
	}
	if m == "DELETE" && truthy(q(r, "force")) {
		w.WriteHeader(204)
		return nil
	}
	return &apiError{404, "get " + name + ": no such volume"}
}

// Networks.

func (e *Engine) networkJSON(n *Network, withContainers bool) map[string]any {
	// The Micropod engine's shape (docker_networks_linux.go).
	opts := map[string]string{}
	var ranges []map[string]string
	if n.Driver == "bridge" {
		subnet, gw := "172.17.0.0/16", "172.17.0.1"
		if n.Name != "bridge" {
			subnet, gw = "172.18.0.0/16", "172.18.0.1"
		}
		ranges = []map[string]string{{"Subnet": subnet, "Gateway": gw}}
		opts["com.docker.network.bridge.name"] = "mpci0"
	}
	labels := n.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	out := map[string]any{"Name": n.Name, "Id": n.ID, "Driver": n.Driver, "Scope": n.Scope, "Internal": n.Internal,
		"Attachable": false, "Labels": labels, "Created": n.Created.Format(time.RFC3339Nano), "EnableIPv4": true,
		"EnableIPv6": false, "Options": opts, "IPAM": map[string]any{"Driver": "default", "Config": ranges}}
	if withContainers {
		ctrs := map[string]any{}
		for _, c := range e.containers {
			for _, cn := range c.Networks {
				if cn == n.Name && c.State == "running" {
					ctrs[c.ID] = map[string]string{"Name": c.Name, "EndpointID": ID("endpoint", len(c.Name)),
						"MacAddress": "02:42:ac:11:00:02", "IPv4Address": "172.17.0.2/16", "IPv6Address": ""}
				}
			}
		}
		out["Containers"] = ctrs
	}
	return out
}

func (e *Engine) findNetwork(ref string) *Network {
	for _, n := range e.networks {
		if n.ID == ref || n.Name == ref {
			return n
		}
	}
	for _, n := range e.networks {
		if len(ref) >= 3 && strings.HasPrefix(n.ID, ref) {
			return n
		}
	}
	return nil
}

func (e *Engine) networksRoute(w http.ResponseWriter, r *http.Request, parts []string, body []byte) *apiError {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := r.Method
	switch {
	case len(parts) == 1 && m == "GET":
		f := parseFilters(r)
		out := []map[string]any{}
		for _, n := range e.networks {
			if len(f["driver"]) > 0 && !f["driver"][n.Driver] {
				continue
			}
			if len(f["label"]) > 0 && !labelMatch(n.Labels, f["label"]) {
				continue
			}
			out = append(out, e.networkJSON(n, false))
		}
		writeJSON(w, 200, out)
		return nil
	case len(parts) == 2 && parts[1] == "create" && m == "POST":
		var req struct {
			Name, Driver string
			Internal     bool
			Labels       map[string]string
		}
		_ = json.Unmarshal(body, &req)
		if e.findNetwork(req.Name) != nil {
			return &apiError{409, fmt.Sprintf("network with name %s already exists", req.Name)}
		}
		e.seq++
		n := &Network{ID: ID("network", 100+e.seq), Name: req.Name, Driver: req.Driver, Scope: "local", Internal: req.Internal,
			Labels: req.Labels, Created: Epoch.Add(time.Minute)}
		if n.Driver == "" {
			n.Driver = "bridge"
		}
		e.networks = append(e.networks, n)
		writeJSON(w, 201, map[string]any{"Id": n.ID, "Warning": ""})
		return nil
	case len(parts) == 2 && parts[1] == "prune" && m == "POST":
		var deleted []string
		kept := e.networks[:0]
		for _, n := range e.networks {
			if n.Builtin {
				kept = append(kept, n)
				continue
			}
			deleted = append(deleted, n.Name)
		}
		e.networks = kept
		writeJSON(w, 200, map[string]any{"NetworksDeleted": deleted})
		return nil
	}
	n := e.findNetwork(parts[1])
	if n == nil {
		return &apiError{404, "network " + parts[1] + " not found"}
	}
	switch {
	case len(parts) == 2 && m == "GET":
		writeJSON(w, 200, e.networkJSON(n, true))
	case len(parts) == 2 && m == "DELETE":
		if n.Builtin {
			return &apiError{403, n.Name + " is a pre-defined network and cannot be removed"}
		}
		for i, x := range e.networks {
			if x == n {
				e.networks = append(e.networks[:i], e.networks[i+1:]...)
			}
		}
		w.WriteHeader(204)
	case len(parts) == 3 && (parts[2] == "connect" || parts[2] == "disconnect") && m == "POST":
		var req struct{ Container string }
		_ = json.Unmarshal(body, &req)
		c, missing := e.lookupContainer(req.Container)
		if missing != nil {
			return missing
		}
		if parts[2] == "connect" {
			c.Networks = append(c.Networks, n.Name)
		} else {
			kept := c.Networks[:0]
			for _, cn := range c.Networks {
				if cn != n.Name {
					kept = append(kept, cn)
				}
			}
			c.Networks = kept
		}
		w.WriteHeader(200)
	default:
		return &apiError{404, "page not found"}
	}
	return nil
}

// System.

func (e *Engine) df(w http.ResponseWriter) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var layers int64
	imgs := []map[string]any{}
	for _, img := range e.images {
		layers += img.Size
		s := e.imageSummary(img, false)
		s["SharedSize"] = 0
		imgs = append(imgs, s)
	}
	ctrs := []map[string]any{}
	for _, c := range e.containers {
		ctrs = append(ctrs, e.summary(c, true))
	}
	vols := []map[string]any{}
	for _, v := range e.volumes {
		j := e.volumeJSON(v)
		ref := 0
		if v.Name == "data" {
			ref = 1
		}
		j["UsageData"] = map[string]any{"RefCount": ref, "Size": 8192}
		vols = append(vols, j)
	}
	writeJSON(w, 200, map[string]any{"LayersSize": layers, "Images": imgs, "Containers": ctrs, "Volumes": vols,
		"BuildCache": []map[string]any{
			{"ID": ID("cache", 1), "Parents": nil, "Type": "regular", "Description": "mount / from exec /bin/sh -c apk add curl",
				"InUse": false, "Shared": false, "Size": 524288, "CreatedAt": Epoch.Add(time.Hour).Format(time.RFC3339Nano),
				"LastUsedAt": Epoch.Add(2 * time.Hour).Format(time.RFC3339Nano), "UsageCount": 3},
			{"ID": ID("cache", 2), "Parents": []string{ID("cache", 1)}, "Type": "source.local", "Description": "local source for context",
				"InUse": true, "Shared": true, "Size": 2048, "CreatedAt": Epoch.Add(time.Hour).Format(time.RFC3339Nano),
				"LastUsedAt": nil, "UsageCount": 1}}})
}

func (e *Engine) eventsStream(w http.ResponseWriter, r *http.Request) {
	f := parseFilters(r)
	since, until := parseTime(q(r, "since")), parseTime(q(r, "until"))
	live := make(chan Event, 64)
	e.mu.Lock()
	events := append([]Event(nil), e.events...)
	if until.IsZero() {
		e.subscribers = append(e.subscribers, live)
	}
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.subscribers = slices.DeleteFunc(e.subscribers, func(ch chan Event) bool { return ch == live })
		e.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	// dockerd answers at once and streams: the headers go now.
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	enc := json.NewEncoder(w)
	send := func(ev Event) {
		if len(f["type"]) > 0 && !f["type"][ev.Type] || len(f["event"]) > 0 && !f["event"][ev.Action] ||
			len(f["label"]) > 0 && !labelMatch(ev.Attributes, f["label"]) {
			return
		}
		_ = enc.Encode(map[string]any{"status": ev.Action, "id": ev.ID, "from": ev.Attributes["image"], "Type": ev.Type,
			"Action": ev.Action, "Actor": map[string]any{"ID": ev.ID, "Attributes": ev.Attributes}, "scope": "local",
			"time": ev.Time.Unix(), "timeNano": ev.Time.UnixNano()})
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}
	for _, ev := range events {
		if !since.IsZero() && ev.Time.Before(since) || !until.IsZero() && ev.Time.After(until) {
			continue
		}
		send(ev)
	}
	if !until.IsZero() {
		return
	}
	for {
		select {
		case ev := <-live:
			send(ev)
		case <-r.Context().Done():
			return
		}
	}
}

func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	sec, frac, _ := strings.Cut(s, ".")
	n, err := strconv.ParseInt(sec, 10, 64)
	if err != nil {
		return time.Time{}
	}
	ns := int64(0)
	if frac != "" {
		frac = (frac + "000000000")[:9]
		ns, _ = strconv.ParseInt(frac, 10, 64)
	}
	return time.Unix(n, ns)
}

// Normalized is a request as the conformance suite compares it: method,
// path, query values sorted, and the JSON body with empty members
// dropped.
func (r Request) Normalized(normalizeBody func([]byte) string) string {
	vals, _ := url.ParseQuery(r.Query)
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var qs []string
	for _, k := range keys {
		v := append([]string(nil), vals[k]...)
		sort.Strings(v)
		qs = append(qs, k+"="+strings.Join(v, ","))
	}
	s := r.Method + " " + r.Path
	if len(qs) > 0 {
		s += "?" + strings.Join(qs, "&")
	}
	if len(bytes.TrimSpace(r.Body)) > 0 {
		s += " " + normalizeBody(r.Body)
	}
	switch {
	case r.Auth == nil:
	case string(bytes.TrimSpace(r.Auth)) == "{}":
		s += " X-Registry-Auth={}"
	default:
		s += " X-Registry-Auth=" + normalizeBody(r.Auth)
	}
	return s
}

// StartAt serves a new world (as the Micropod engine) on a socket at path,
// which Close removes.
func StartAt(path string) (*Engine, error) {
	e := New()
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	e.Socket, e.listener, e.Host = path, l, "unix://"+path
	e.srv = &http.Server{Handler: http.HandlerFunc(e.serve)}
	go func() { _ = e.srv.Serve(l) }()
	return e, nil
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}
