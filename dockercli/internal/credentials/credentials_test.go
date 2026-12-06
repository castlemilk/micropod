package credentials

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

// fakeAPI serves handler on a unix socket, as Micropod's API serves
// api.sock.
func fakeAPI(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cred")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "api.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close() })
	return socket
}

func TestTheStoreAsksMicropodsAPI(t *testing.T) {
	var seen []string
	logins := map[string]string{}
	socket := fakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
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
	s := NewStore(socket)
	ctx := context.Background()
	if l, err := s.Get(ctx, "ghcr.io"); l != nil || err != nil {
		t.Fatalf("no login: %v %v", l, err)
	}
	if err := s.Put(ctx, Login{Server: "ghcr.io", Username: "octo", Password: "pw"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, Login{Server: "localhost:5000", Username: "u", IdentityToken: "tok"}); err != nil {
		t.Fatal(err)
	}
	if logins["localhost:5000"] != `{"identityToken":"tok","username":"u"}` {
		t.Errorf("an identity token stored as %s", logins["localhost:5000"])
	}
	if l, err := s.Get(ctx, "ghcr.io"); err != nil || l.Username != "octo" || l.Password != "pw" {
		t.Fatalf("%+v %v", l, err)
	}
	if removed, err := s.Erase(ctx, "ghcr.io"); !removed || err != nil {
		t.Fatalf("%v %v", removed, err)
	}
	if removed, _ := s.Erase(ctx, "ghcr.io"); removed {
		t.Fatal("erased twice")
	}
	if seen[1] != "PUT /v1/registry/credentials/ghcr.io" || seen[2] != "PUT /v1/registry/credentials/localhost:5000" {
		t.Errorf("asked %v", seen)
	}
}

func TestAStoreThatCannotBeAskedSaysWhy(t *testing.T) {
	ctx := context.Background()
	var unavailable *UnavailableError
	_, err := NewStore(filepath.Join(t.TempDir(), "api.sock")).Get(ctx, "ghcr.io")
	if !errors.As(err, &unavailable) || !strings.Contains(err.Error(), "its API is not serving ") {
		t.Errorf("no API: %v", err)
	}
	locked := fakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"error":"the login keychain is not available to Micropod (locked)"}`))
	})
	_, err = NewStore(locked).Get(ctx, "ghcr.io")
	if !errors.As(err, &unavailable) || err.Error() != "Micropod's registry logins are unavailable: the login keychain is not available to Micropod (locked)" {
		t.Errorf("a locked keychain: %v", err)
	}
	old := fakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"error":"not found: GET /v1/registry/credentials/ghcr.io"}`))
	})
	_, err = NewStore(old).Get(ctx, "ghcr.io")
	if !errors.As(err, &unavailable) || !strings.Contains(err.Error(), "does not keep registry logins (update Micropod)") {
		t.Errorf("an API from before the store: %v", err)
	}
	if _, err := NewStore("").Get(ctx, "ghcr.io"); !errors.As(err, &unavailable) {
		t.Errorf("MICROPOD_API_SOCK=off: %v", err)
	}
	if got := Socket(func(k string) string { return map[string]string{SocketEnv: "off"}[k] }, "/h"); got != "" {
		t.Errorf("off: %q", got)
	}
	if got := Socket(func(string) string { return "" }, "/h"); got != "/h/.micropod/registry.sock" {
		t.Errorf("default: %q", got)
	}
}
