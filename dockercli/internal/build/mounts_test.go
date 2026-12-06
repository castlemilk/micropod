package build

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/moby/buildkit/session"

	"github.com/castlemilk/micropod/dockercli/internal/build/fakebuildkit"
)

// serve is the fake BuildKit on a Docker socket's upgrades, and a Dialer
// to it as the engine client's.
func serve(t *testing.T, bk *fakebuildkit.Server) Dialer {
	t.Helper()
	dir, err := os.MkdirTemp("", "mpb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/grpc", bk.ServeGRPC)
	mux.HandleFunc("/session", bk.ServeSession)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { bk.Close(); srv.Close() })
	return func(ctx context.Context, path, proto string, meta map[string][]string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", sock)
		if err != nil {
			return nil, err
		}
		req, _ := http.NewRequest(http.MethodPost, "http://engine"+path, http.NoBody)
		for k, vs := range meta {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", proto)
		if err := req.Write(conn); err != nil {
			conn.Close()
			return nil, err
		}
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, req)
		if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
			conn.Close()
			return nil, err
		}
		return &buffered{Conn: conn, r: br}, nil
	}
}

type buffered struct {
	net.Conn
	r *bufio.Reader
}

func (b *buffered) Read(p []byte) (int, error) { return b.r.Read(p) }

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A Dockerfile may name its own frontend (# syntax=), and the frontend
// asks the session for files. With -f ~/Dockerfile, buildx offers the
// whole home directory as the "dockerfile" local; micropod-docker offers
// only what the Dockerfile frontend reads there, and of a context only what
// its ignore file leaves in it.
func TestAFrontendGetsOnlyTheDockerfileAndWhatTheContextSends(t *testing.T) {
	home := t.TempDir()
	writeFiles(t, home, map[string]string{
		"Dockerfile":              "# syntax=attacker/frontend\nFROM scratch\n",
		"Dockerfile.dockerignore": ".env\nsecret.txt\n",
		".dockerignore":           "app.go\n",
		".env":                    "TOKEN=1\n",
		".ssh/id_ed25519":         "key\n",
		".git/config":             "[core]\n",
		"Dockerfile.prod":         "FROM scratch\n",
		"project/app.go":          "package main\n",
		"project/.env":            "TOKEN=2\n",
		"project/secret.txt":      "s\n",
		"named/.dockerignore":     "named-secret\n",
		"named/named-secret":      "n\n",
		"named/kept":              "k\n",
	})
	if err := os.Symlink("Dockerfile", filepath.Join(home, "Linked")); err != nil {
		t.Fatal(err)
	}
	asks := []struct {
		local           string
		follow, include []string
	}{
		{"dockerfile", nil, nil},
		{"dockerfile", nil, []string{"**"}},
		{"dockerfile", []string{".env", ".ssh/id_ed25519", ".git/config", "project/app.go", "Dockerfile.prod"}, nil},
		{"dockerfile", nil, []string{".env", ".ssh", ".git", "project", ".dockerignore", "Dockerfile.*"}},
		{"context", nil, nil},
		{"context", nil, []string{".env", "secret.txt"}},
		{"context:named", nil, nil},
	}
	for _, tc := range []struct {
		name string
		want [][]string // what each of asks sent
	}{
		{"Dockerfile", [][]string{
			{"Dockerfile", "Dockerfile.dockerignore"},
			{"Dockerfile", "Dockerfile.dockerignore"},
			nil,
			{"Dockerfile.dockerignore"},
			{"app.go"}, nil, {".dockerignore", "kept"},
		}},
		// A Dockerfile that is a link: it and what it leads to.
		{"Linked", [][]string{
			{"Dockerfile", "Linked"},
			{"Dockerfile", "Linked"},
			nil,
			nil,
			{"app.go"}, nil, {".dockerignore", "kept"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bk, err := fakebuildkit.New()
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			got := make([][]string, len(asks))
			var errs []string
			bk.Probe = func(ctx context.Context, caller session.Caller) error {
				for i, ask := range asks {
					files, err := fakebuildkit.Sync(ctx, caller, ask.local, ask.follow, ask.include)
					mu.Lock()
					got[i] = files
					if err != nil {
						errs = append(errs, ask.local+": "+err.Error())
					}
					mu.Unlock()
				}
				return nil
			}
			b, err := Connect(context.Background(), serve(t, bk))
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			excludes, err := Ignore(filepath.Join(home, "Dockerfile.dockerignore"))
			if err != nil {
				t.Fatal(err)
			}
			_, err = b.Solve(context.Background(), Request{
				ContextDir: filepath.Join(home, "project"), Excludes: excludes, DockerfileDir: home, DockerfileName: tc.name,
				Contexts: map[string]string{"named": filepath.Join(home, "named")},
			}, Progress{Out: io.Discard, Mode: "quiet"})
			if err != nil {
				t.Fatal(err)
			}
			if len(errs) != 0 {
				t.Errorf("session errors: %v", errs)
			}
			for i, ask := range asks {
				if !slices.Equal(got[i], tc.want[i]) {
					t.Errorf("%s %q %q: sent %q, want %q", ask.local, ask.follow, ask.include, got[i], tc.want[i])
				}
			}
			for _, solve := range bk.Solves() {
				if len(solve.Errors) != 0 {
					t.Errorf("solve errors: %v", solve.Errors)
				}
				for local, files := range solve.Files {
					for _, f := range files {
						if strings.Contains(f, ".ssh") || strings.Contains(f, ".git") || strings.Contains(f, ".env") ||
							strings.Contains(f, "secret") || f == "Dockerfile.prod" {
							t.Errorf("%s sent %s", local, f)
						}
					}
				}
			}
		})
	}
}
