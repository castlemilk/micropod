package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// A plain Docker Engine API fixture on tcp://, as another repository's test
// serves one: /_ping (HEAD and GET, with API-Version), /info, one
// container's and one volume's inspect at the version it announces, 404 for
// anything else. docker asks it nothing more for info, inspect and volume
// inspect; neither may Micropod's docker (once it asked GET /version to
// learn whether the engine was Micropod's), and it negotiates the engine's
// version when that is lower than its own maximum.
func TestAPlainDockerEngineIsAskedOnlyWhatDockerAsks(t *testing.T) {
	for _, version := range []string{"1.47", "1.45"} {
		var mu sync.Mutex
		var asked []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			asked = append(asked, r.Method+" "+r.URL.Path)
			mu.Unlock()
			reply := func(body string) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, body)
			}
			switch r.URL.Path {
			case "/_ping":
				w.Header().Set("API-Version", version)
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, "OK")
				}
			case "/v" + version + "/info":
				reply(`{"ID":"fixture","Name":"fixture-host","ServerVersion":"28.5.2","OSType":"linux"}`)
			case "/v" + version + "/containers/fixture-app/json":
				reply(`{"Id":"4f7c0a4e1b2d","Name":"/fixture-app","State":{"Status":"running","Running":true}}`)
			case "/v" + version + "/volumes/fixture-data":
				reply(`{"Name":"fixture-data","Driver":"local","Mountpoint":"/var/lib/docker/volumes/fixture-data/_data"}`)
			default:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"message":"page not found"}`)
			}
		}))
		host := "tcp://" + srv.Listener.Addr().String()
		allowed := map[string]bool{"HEAD /_ping": true, "GET /_ping": true, "GET /v" + version + "/info": true,
			"GET /v" + version + "/containers/fixture-app/json": true, "GET /v" + version + "/volumes/fixture-data": true}
		f := newFixture(t, "")
		for _, tc := range []struct {
			args []string
			out  string
		}{
			{[]string{"info", "--format", "{{.ServerVersion}} {{.Name}}"}, "28.5.2 fixture-host\n"},
			{[]string{"inspect", "--format", "{{.Name}} {{.State.Status}}", "fixture-app"}, "/fixture-app running\n"},
			{[]string{"volume", "inspect", "--format", "{{.Driver}} {{.Mountpoint}}", "fixture-data"},
				"local /var/lib/docker/volumes/fixture-data/_data\n"},
		} {
			mu.Lock()
			asked = nil
			mu.Unlock()
			r := f.run(nil, append([]string{"--host", host}, tc.args...)...)
			if r.code != 0 || r.out != tc.out {
				t.Fatalf("engine %s, %v: %+v", version, tc.args, r)
			}
			mu.Lock()
			for _, a := range asked {
				if !allowed[a] {
					t.Errorf("engine %s, %v: asked %s (all: %v)", version, tc.args, a, asked)
				}
			}
			mu.Unlock()
		}
		srv.Close()
	}
}

// An engine behind a proxy that denies /_ping: the command still runs, at
// the version the refusal named, as docker's does.
func TestAnEngineThatDeniesThePingStillServesTheCommand(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_ping":
			w.Header().Set("API-Version", "1.46")
			w.WriteHeader(http.StatusForbidden)
		case "/v1.46/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ServerVersion":"28.5.2"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	f := newFixture(t, "")
	r := f.run(nil, "--host", "tcp://"+srv.Listener.Addr().String(), "info", "--format", "{{.ServerVersion}}")
	if r.code != 0 || r.out != "28.5.2\n" {
		t.Fatalf("%+v", r)
	}
}
