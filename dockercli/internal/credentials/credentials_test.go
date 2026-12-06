package credentials

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestKeysAgreeWithMicropodsAPI(t *testing.T) {
	// The same table as Sources/MicropodAPI's RegistryServer.key tests.
	for raw, want := range map[string]string{
		"ghcr.io": "ghcr.io", "https://ghcr.io/v2/": "ghcr.io", "GHCR.IO": "ghcr.io",
		"localhost:5000": "localhost:5000", "http://localhost:5000/v2": "localhost:5000",
		"https://index.docker.io/v1/": "docker.io", "index.docker.io": "docker.io",
		"registry-1.docker.io": "docker.io", "registry.hub.docker.com": "docker.io",
		"us-docker.pkg.dev/project/repo":               "us-docker.pkg.dev",
		"123456789012.dkr.ecr.us-east-1.amazonaws.com": "123456789012.dkr.ecr.us-east-1.amazonaws.com",
		"[::1]:5000": "[::1]:5000",
	} {
		if got, ok := Key(raw); !ok || got != want {
			t.Errorf("Key(%q) = %q %v, want %q", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"", "not a host", "-bad.example", "host:port", "https://"} {
		if got, ok := Key(raw); ok {
			t.Errorf("Key(%q) = %q, want none", raw, got)
		}
	}
}

func TestDockersOwnLoginsAreReadAsDockerReadsThem(t *testing.T) {
	var d Docker
	if err := json.Unmarshal([]byte(`{
		"auths": {
			"https://index.docker.io/v1/": {"auth": "aHViOnB3"},
			"https://ghcr.io": {"auth": "b2N0bzpzZWNyZXQ="},
			"registry.example": {"identitytoken": "tok"},
			"empty.example": {},
			"broken.example": {"auth": "!!"}
		},
		"credsStore": "desktop",
		"credHelpers": {"us-docker.pkg.dev": "gcloud"}
	}`), &d); err != nil {
		t.Fatal(err)
	}
	if a, ok := d.Lookup(ConfigKey("docker.io")); !ok || a.Username != "hub" || a.Password != "pw" || a.ServerAddress != IndexServer {
		t.Errorf("Docker Hub: %+v %v", a, ok)
	}
	// By host, as docker's file store matches an older URL key.
	if a, ok := d.Lookup("ghcr.io"); !ok || a.Username != "octo" || a.Password != "secret" || a.ServerAddress != "https://ghcr.io" {
		t.Errorf("ghcr.io: %+v %v", a, ok)
	}
	if a, ok := d.Lookup("registry.example"); !ok || a.IdentityToken != "tok" {
		t.Errorf("identity token: %+v %v", a, ok)
	}
	for _, key := range []string{"empty.example", "broken.example", "quay.io"} {
		if a, ok := d.Lookup(key); ok {
			t.Errorf("%s: %+v", key, a)
		}
	}
	if d.Helper("us-docker.pkg.dev") != "gcloud" || d.Helper("quay.io") != "desktop" {
		t.Errorf("helpers: %q %q", d.Helper("us-docker.pkg.dev"), d.Helper("quay.io"))
	}
	// DOCKER_AUTH_CONFIG comes first, and refuses what docker refuses.
	d.ParseEnv(`{"auths":{"https://index.docker.io/v1/":{"auth":"ZW52OnB3"}}}`)
	if a, _ := d.Lookup(IndexServer); a.Username != "env" {
		t.Errorf("DOCKER_AUTH_CONFIG not first: %+v", a)
	}
	var bad Docker
	bad.ParseEnv(`{"auths":{},"credsStore":"x"}`)
	if bad.EnvErr == nil {
		t.Error("DOCKER_AUTH_CONFIG with another key was accepted")
	}
}

func TestEncodeIsDockers(t *testing.T) {
	if got := (AuthConfig{}).Encode(); got != "e30=" {
		t.Errorf("no login: %q", got)
	}
	a := AuthConfig{Username: "u", Password: "p", ServerAddress: "ghcr.io"}
	if got := a.Encode(); got != "eyJ1c2VybmFtZSI6InUiLCJwYXNzd29yZCI6InAiLCJzZXJ2ZXJhZGRyZXNzIjoiZ2hjci5pbyJ9" {
		t.Errorf("a login: %q", got)
	}
}

// fakeAPI serves handler on a registry socket (0600) and an API socket of
// this one process, as Micropod's API serves both.
func fakeAPI(t *testing.T, handler http.HandlerFunc) Sockets {
	t.Helper()
	dir, err := os.MkdirTemp("", "cred")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sockets := Sockets{Registry: filepath.Join(dir, "registry.sock"), API: filepath.Join(dir, "api.sock")}
	for _, socket := range []string{sockets.Registry, sockets.API} {
		l, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(socket, 0o600)
		srv := &http.Server{Handler: handler}
		go func() { _ = srv.Serve(l) }()
		t.Cleanup(func() { srv.Close() })
	}
	return sockets
}

func TestTheStoreAsksMicropodsAPI(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	logins := map[string]string{}
	sockets := fakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		// A socket is no happens-before edge the race detector sees.
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, r.Method+" "+r.URL.EscapedPath())
		server := strings.TrimPrefix(r.URL.Path, "/v1/registry/credentials/")
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			logins[server] = string(body)
			_, _ = w.Write([]byte(`{}`))
		case http.MethodGet:
			body, ok := logins[server]
			if !ok {
				w.WriteHeader(404)
				_, _ = w.Write([]byte(`{"error":"no Micropod login"}`))
				return
			}
			var m map[string]string
			_ = json.Unmarshal([]byte(body), &m)
			m["server"] = server
			_ = json.NewEncoder(w).Encode(m)
		case http.MethodDelete:
			_, had := logins[server]
			delete(logins, server)
			_ = json.NewEncoder(w).Encode(map[string]bool{"removed": had})
		}
	})
	s := NewStore(sockets)
	ctx := context.Background()
	if l, err := s.GetFor(ctx, "ghcr.io", nil); l != nil || err != nil {
		t.Fatalf("no login: %v %v", l, err)
	}
	if err := s.Put(ctx, Login{Server: "ghcr.io", Username: "octo", Password: "pw"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, Login{Server: "localhost:5000", Username: "u", IdentityToken: "tok"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	stored := logins["localhost:5000"]
	mu.Unlock()
	if stored != `{"identityToken":"tok","username":"u"}` {
		t.Errorf("an identity token stored as %s", stored)
	}
	if l, err := s.GetFor(ctx, "ghcr.io", nil); err != nil || l.Username != "octo" || l.Password != "pw" {
		t.Fatalf("%+v %v", l, err)
	}
	if removed, err := s.Erase(ctx, "ghcr.io"); !removed || err != nil {
		t.Fatalf("%v %v", removed, err)
	}
	if removed, _ := s.Erase(ctx, "ghcr.io"); removed {
		t.Fatal("erased twice")
	}
	mu.Lock()
	defer mu.Unlock()
	if seen[1] != "PUT /v1/registry/credentials/ghcr.io" || seen[2] != "PUT /v1/registry/credentials/localhost:5000" {
		t.Errorf("asked %v", seen)
	}
}

func TestAStoreThatCannotBeAskedSaysWhy(t *testing.T) {
	ctx := context.Background()
	var unavailable *UnavailableError
	var refused *RefusedError
	dir := t.TempDir()
	_, err := NewStore(Sockets{Registry: filepath.Join(dir, "registry.sock"), API: filepath.Join(dir, "api.sock")}).
		GetFor(ctx, "ghcr.io", nil)
	if !errors.As(err, &unavailable) || !strings.Contains(err.Error(), "its API is not serving ") {
		t.Errorf("no API: %v", err)
	}
	locked := fakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"error":"the login keychain is not available to Micropod (locked)"}`))
	})
	_, err = NewStore(locked).GetFor(ctx, "ghcr.io", nil)
	if !errors.As(err, &unavailable) || err.Error() != "Micropod's registry logins are unavailable: the login keychain is not available to Micropod (locked)" {
		t.Errorf("a locked keychain: %v", err)
	}
	forbidden := fakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"error":"its listener is not Micropod's signed engine"}`))
	})
	if _, err := NewStore(forbidden).GetFor(ctx, "ghcr.io", nil); !errors.As(err, &refused) ||
		err.Error() != "its listener is not Micropod's signed engine" {
		t.Errorf("refused: %v", err)
	}
	old := fakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"error":"not found: GET /v1/registry/credentials/ghcr.io"}`))
	})
	_, err = NewStore(old).GetFor(ctx, "ghcr.io", nil)
	if !errors.As(err, &unavailable) || !strings.Contains(err.Error(), "does not keep registry logins (update Micropod)") {
		t.Errorf("an API from before the store: %v", err)
	}
	if got := Socket("/h"); got.Registry != "/h/.micropod/registry.sock" || got.API != "/h/.micropod/api.sock" {
		t.Errorf("default: %+v", got)
	}
}

// Before a PUT (a password) the registry socket must be a 0600 socket of
// this user's served by the process that serves the API socket.
func TestAPasswordGoesOnlyToTheAPIsOwnRegistrySocket(t *testing.T) {
	ctx := context.Background()
	ok := fakeAPI(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{}`)) })
	if err := NewStore(ok).Put(ctx, Login{Server: "ghcr.io", Username: "u", Password: "p"}); err != nil {
		t.Fatalf("the API's own sockets: %v", err)
	}
	if err := os.Chmod(ok.Registry, 0o666); err != nil {
		t.Fatal(err)
	}
	var refused *RefusedError
	if err := NewStore(ok).Put(ctx, Login{Server: "ghcr.io", Username: "u", Password: "p"}); !errors.As(err, &refused) {
		t.Fatalf("a socket others may open: %v", err)
	}
	_ = os.Chmod(ok.Registry, 0o600)
	// An API socket served by another process: a stand-in registry socket.
	other := filepath.Join(t.TempDir(), "x")
	cmd := exec.Command("/usr/bin/python3", "-c", `import socket,sys,time
s=socket.socket(socket.AF_UNIX); s.bind(sys.argv[1]); s.listen(1); print("ready", flush=True); time.sleep(30)`, other)
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Skip("no python3 to stand in another process")
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	_, _ = bufio.NewReader(out).ReadString('\n')
	err := NewStore(Sockets{Registry: ok.Registry, API: other}).Put(ctx, Login{Server: "ghcr.io", Username: "u", Password: "p"})
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "is not served by Micropod's API") {
		t.Fatalf("a registry socket another process serves: %v", err)
	}
}

// A request that carries the engine connection (a build's session) leaves
// that connection as it was: a read waiting on it still ends when it is
// closed. (A copy's Fd turned the shared descriptor blocking, and a build
// with a Micropod login waited for the engine's next health check.)
func TestSendingTheEngineConnectionLeavesItAsItWas(t *testing.T) {
	dir, err := os.MkdirTemp("", "mpc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	pair := func(name string) (*net.UnixConn, *net.UnixConn) {
		l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, name), Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		client, err := net.DialUnix("unix", nil, l.Addr().(*net.UnixAddr))
		if err != nil {
			t.Fatal(err)
		}
		server, err := l.AcceptUnix()
		if err != nil {
			t.Fatal(err)
		}
		return client, server
	}
	engine, engineSide := pair("e")
	defer engineSide.Close()
	registry, registrySide := pair("r")
	defer registry.Close()
	defer registrySide.Close()
	read := make(chan error, 1)
	go func() {
		_, err := engine.Read(make([]byte, 1))
		read <- err
	}()
	if err := sendWith(registry, []byte("GET / HTTP/1.1\r\n\r\n"), engine); err != nil {
		t.Fatal(err)
	}
	oob := make([]byte, 64)
	_, oobn, _, _, err := registrySide.ReadMsgUnix(make([]byte, 64), oob)
	if err != nil || oobn == 0 {
		t.Fatalf("the request came without the engine's descriptor: %v", err)
	}
	if msgs, err := syscall.ParseSocketControlMessage(oob[:oobn]); err == nil && len(msgs) == 1 {
		if fds, err := syscall.ParseUnixRights(&msgs[0]); err == nil {
			for _, fd := range fds {
				syscall.Close(fd)
			}
		}
	}
	time.Sleep(50 * time.Millisecond) // the read is waiting
	// On a blocking descriptor Close itself waits for the read.
	go engine.Close()
	select {
	case <-read:
	case <-time.After(2 * time.Second):
		t.Fatal("a read waiting on the engine connection outlived its Close")
	}
}
