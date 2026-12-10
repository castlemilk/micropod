package engine

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/castlemilk/micropod/dockercli/internal/cassette"
)

func load(t *testing.T, name string) *cassette.Cassette {
	t.Helper()
	c, err := cassette.Load(filepath.Join("..", "..", "testdata", "cassettes", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func serve(t *testing.T, c *cassette.Cassette) *cassette.Server {
	t.Helper()
	s, err := cassette.Start(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	t.Cleanup(func() {
		for _, p := range s.Problems() {
			t.Errorf("cassette %s: %s", c.Name, p)
		}
	})
	return s
}

func withPing(c *cassette.Cassette, version string) *cassette.Cassette {
	out := &cassette.Cassette{Name: c.Name}
	for _, in := range c.Interactions {
		if in.Path == "/_ping" {
			h := map[string]string{}
			for k, v := range in.Headers {
				h[k] = v
			}
			h["Api-Version"] = version
			in.Headers = h
		}
		out.Interactions = append(out.Interactions, in)
	}
	return out
}

func TestNegotiatesTheLowerOfBothVersionsAndPrefixesRequests(t *testing.T) {
	for _, tc := range []struct{ server, want string }{
		{"1.47", "1.47"}, {"1.52", "1.47"}, {"1.45", "1.45"}, {"", "1.47"}, {"not-a-version", "1.47"},
	} {
		s := serve(t, withPing(load(t, "micropod-engine"), tc.server))
		c, err := New(s.Host, Options{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.APIVersion(context.Background())
		if err != nil || got != tc.want {
			t.Fatalf("engine %q: negotiated %q, %v; want %q", tc.server, got, err, tc.want)
		}
		var v map[string]any
		if err := c.GetJSON(context.Background(), "/version", nil, &v); err != nil {
			t.Fatal(err)
		}
		reqs := s.Requests()
		last := reqs[len(reqs)-1]
		if last.Path != "/v"+tc.want+"/version" {
			t.Fatalf("request path %q, want /v%s/version", last.Path, tc.want)
		}
		pings := 0
		for _, r := range reqs {
			if strings.HasSuffix(r.Path, "/_ping") {
				pings++
			}
		}
		if pings != 1 {
			t.Fatalf("%d pings for one negotiation", pings)
		}
	}
}

// A ping the engine refuses (a socket proxy that denies /_ping) fails
// nothing, as with docker's client: the version is what the refusal named,
// else this client's maximum, and the engine is no Micropod engine.
func TestARefusedPingFailsNothing(t *testing.T) {
	for _, tc := range []struct {
		header map[string]string
		want   string
	}{
		{map[string]string{"Api-Version": "1.45"}, "1.45"},
		{nil, "1.47"},
	} {
		s := serve(t, &cassette.Cassette{Name: "denied ping", Interactions: []cassette.Interaction{
			{Method: "HEAD", Path: "/_ping", Status: 403, Headers: tc.header},
			{Method: "GET", Path: "/_ping", Status: 403, Headers: tc.header, Body: []byte(`{"message":"denied"}`)},
		}})
		c, _ := New(s.Host, Options{})
		got, err := c.APIVersion(context.Background())
		if err != nil || got != tc.want {
			t.Fatalf("%v: negotiated %q, %v; want %q", tc.header, got, err, tc.want)
		}
		c, _ = New(s.Host, Options{})
		id, err := c.Identify(context.Background())
		if v, _ := c.Negotiated(); err != nil || id.Micropod || v != tc.want {
			t.Fatalf("%v: identified %+v, %v, version %q", tc.header, id, err, v)
		}
	}
}

func TestDockerAPIVersionSkipsNegotiation(t *testing.T) {
	s := serve(t, load(t, "micropod-engine"))
	c, err := New(s.Host, Options{APIVersion: "v1.44"})
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := c.GetJSON(context.Background(), "/version", nil, &v); err != nil {
		t.Fatal(err)
	}
	for _, r := range s.Requests() {
		if strings.HasSuffix(r.Path, "/_ping") {
			t.Fatal("pinged although DOCKER_API_VERSION pins the version")
		}
	}
	if got := s.Requests()[0].Path; got != "/v1.44/version" {
		t.Fatal(got)
	}
	if _, err := New(s.Host, Options{APIVersion: "latest"}); err == nil {
		t.Fatal("an invalid DOCKER_API_VERSION is refused")
	}
}

// A Micropod engine is known by its ping header alone: identification asks
// nothing but /_ping, so an engine that is not Micropod's (or a fixture
// that answers only what docker asks) gets no other request from it. An
// engine from before the header (0.14) counts as another engine.
func TestIdentifiesAMicropodEngineByItsPingHeaderAlone(t *testing.T) {
	for _, tc := range []struct {
		cassette string
		micropod bool
	}{
		{"micropod-engine", true},
		{"micropod-engine-before-identity-header", false},
		{"other-engine", false},
	} {
		s := serve(t, load(t, tc.cassette))
		c, err := New(s.Host, Options{})
		if err != nil {
			t.Fatal(err)
		}
		id, err := c.Identify(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if id.Micropod != tc.micropod {
			t.Fatalf("%s: %+v, want micropod=%v", tc.cassette, id, tc.micropod)
		}
		if _, ok := c.Negotiated(); !ok {
			t.Fatalf("%s: identification negotiates too", tc.cassette)
		}
		for _, r := range s.Requests() {
			if r.Path != "/_ping" {
				t.Fatalf("%s: identification asked %s %s", tc.cassette, r.Method, r.Path)
			}
		}
	}
}

// The ping is docker's client's: HEAD, and GET only when HEAD fails or
// answers anything but 200, whose headers then negotiate.
func TestPingFallsBackToGETAsDockersClientDoes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		head  int
		want  string
		pings []string
	}{
		{"HEAD answered", 200, "1.45", []string{"HEAD"}},
		{"HEAD 204 without headers", 204, "1.46", []string{"HEAD", "GET"}},
		{"HEAD not allowed", 405, "1.46", []string{"HEAD", "GET"}},
	} {
		headHeaders := map[string]string{"Api-Version": "1.45"}
		if tc.head != 200 {
			headHeaders = nil
		}
		s := serve(t, &cassette.Cassette{Name: tc.name, Interactions: []cassette.Interaction{
			{Method: "HEAD", Path: "/_ping", Status: tc.head, Headers: headHeaders},
			{Method: "GET", Path: "/_ping", Headers: map[string]string{"Api-Version": "1.46"}, Text: "OK"},
		}})
		c, _ := New(s.Host, Options{})
		got, err := c.APIVersion(context.Background())
		if err != nil || got != tc.want {
			t.Fatalf("%s: negotiated %q, %v; want %q", tc.name, got, err, tc.want)
		}
		var methods []string
		for _, r := range s.Requests() {
			methods = append(methods, r.Method)
		}
		if strings.Join(methods, " ") != strings.Join(tc.pings, " ") {
			t.Fatalf("%s: pinged %v, want %v", tc.name, methods, tc.pings)
		}
	}
}

// The lock guarding the negotiated version is never held while the engine
// is asked: a reader is answered while a ping is stuck in the engine.
func TestNoLockIsHeldWhileTheEngineIsAsked(t *testing.T) {
	dir, err := os.MkdirTemp("", "mpd-lock")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "docker.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/_ping") {
			close(entered)
			<-release
			w.Header().Set("Api-Version", "1.46")
		}
	})}
	go func() { _ = srv.Serve(l) }()
	defer srv.Close()

	c, err := New("unix://"+socket, Options{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan string)
	go func() {
		v, _ := c.APIVersion(context.Background())
		done <- v
	}()
	<-entered
	read := make(chan bool)
	go func() {
		_, ok := c.Negotiated()
		read <- ok
	}()
	select {
	case ok := <-read:
		if ok {
			t.Fatal("negotiated before the engine answered")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Negotiated blocked while a ping was in flight: the lock is held across I/O")
	}
	close(release)
	if v := <-done; v != "1.46" {
		t.Fatal(v)
	}
}

func TestConnectErrorsInDockersWords(t *testing.T) {
	dir, err := os.MkdirTemp("", "mpd-conn")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	missing := "unix://" + filepath.Join(dir, "absent.sock")
	c, _ := New(missing, Options{})
	_, err = c.APIVersion(context.Background())
	want := "failed to connect to the docker API at " + missing + "; check if the path is correct and if the daemon " +
		"is running: dial unix " + filepath.Join(dir, "absent.sock") + ": connect: no such file or directory"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v\nwant %s", err, want)
	}

	stale := filepath.Join(dir, "stale.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: stale, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	l.Close()
	c, _ = New("unix://"+stale, Options{})
	_, err = c.APIVersion(context.Background())
	if err == nil || err.Error() != "Cannot connect to the Docker daemon at unix://"+stale+". Is the docker daemon running?" {
		t.Fatalf("got %v", err)
	}
	var ce *ConnectError
	if !errors.As(err, &ce) {
		t.Fatal("not a ConnectError")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c, _ = New(missing, Options{})
	if _, err := c.Ping(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled request is reported as such, got %v", err)
	}
}

func TestAPIErrorsCarryTheEnginesMessage(t *testing.T) {
	s := serve(t, &cassette.Cassette{Name: "errors", Interactions: []cassette.Interaction{
		{Method: "HEAD", Path: "/_ping", Headers: map[string]string{"Api-Version": "1.47"}},
		{Method: "GET", Path: "/containers/x/json", Status: 404, Body: []byte(`{"message":"No such container: x"}`)},
		{Method: "GET", Path: "/plain", Status: 500, Text: "boom"},
	}})
	c, _ := New(s.Host, Options{})
	err := c.GetJSON(context.Background(), "/containers/x/json", nil, &struct{}{})
	var api *APIError
	if !errors.As(err, &api) || api.Status != 404 || err.Error() != "Error response from daemon: No such container: x" {
		t.Fatalf("%v", err)
	}
	if _, err := c.GetRaw(context.Background(), "/plain", nil); err == nil ||
		err.Error() != "Error response from daemon: boom" {
		t.Fatalf("%v", err)
	}
}

func TestHostsItCannotServeAreRefusedByName(t *testing.T) {
	for host, want := range map[string]string{
		"ssh://user@box":  "micropod docker: the ssh:// docker host scheme is not supported yet",
		"npipe:////./x":   "micropod docker: the npipe:// docker host scheme is not supported yet",
		"unix://":         "unable to parse docker host `unix://`",
		"tcp://":          "unable to parse docker host `tcp://`",
		"::not a url::xx": "unable to parse docker host `::not a url::xx`",
	} {
		if _, err := New(host, Options{}); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %s", host, err, want)
		}
	}
	if _, err := New("tcp://127.0.0.1:2375", Options{}); err != nil {
		t.Fatal(err)
	}
}

func TestLess(t *testing.T) {
	if !Less("1.9", "1.44") || Less("1.47", "1.47") || !Less("1.44", "2.0") {
		t.Fatal("numeric comparison")
	}
}

func TestDockerCustomHeadersForwardTraceParentOnEngineMutation(t *testing.T) {
	parent := "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"
	t.Setenv("DOCKER_CUSTOM_HEADERS", `"X-Worker=one,two",traceparent=`+parent)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Traceparent"); got != parent {
			t.Errorf("traceparent = %q, want %q", got, parent)
		}
		if r.Header.Get("X-Worker") != "" {
			t.Error("forwarded an unrelated custom header")
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	client, err := New(server.URL, Options{APIVersion: "1.47"})
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.do(context.Background(), http.MethodPost, "/v1.47/volumes/create", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	for _, invalid := range []string{parent + "\r\n", "00-00000000000000000000000000000000-0123456789abcdef-01"} {
		if got := customTraceParent("traceparent=" + invalid); got != "" {
			t.Errorf("accepted invalid traceparent %q", got)
		}
	}
}
