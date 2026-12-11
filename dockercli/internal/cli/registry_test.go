package cli

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/castlemilk/micropod/dockercli/conformance/fakeengine"
	"github.com/castlemilk/micropod/dockercli/internal/credentials"
)

// registryFixture is a fake Micropod engine, Micropod's API's logins, and a
// configuration directory.
type registryFixture struct {
	t      *testing.T
	engine *fakeengine.Engine
	creds  *fakeengine.Credentials
	config string
	env    map[string]string
	// registry is the registry socket the command asks ("" for creds').
	registry string
}

func newRegistryFixture(t *testing.T) *registryFixture {
	t.Helper()
	engine, err := fakeengine.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	creds, err := fakeengine.StartCredentials()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(creds.Close)
	home, config := t.TempDir(), t.TempDir()
	// A short path: a unix socket's is limited to 104 bytes.
	machine, err := os.MkdirTemp("", "mpm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(machine) })
	// The fake is this Mac's own engine: the machine's socket links to it,
	// as ~/.micropod/docker.sock links to the machine's.
	if err := os.MkdirAll(filepath.Join(machine, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(engine.Socket, filepath.Join(machine, "run", "docker.sock")); err != nil {
		t.Fatal(err)
	}
	creds.TrustEngine(engine.Socket)
	return &registryFixture{t: t, engine: engine, creds: creds, config: config, env: map[string]string{
		"HOME": home, "DOCKER_CONFIG": config, "MICROPOD_HVF_ROOT": machine,
	}}
}

func (f *registryFixture) run(stdin string, args ...string) result {
	if f.registry == "" {
		f.registry = f.creds.Registry
	}
	credentials.TestSockets = &credentials.Sockets{Registry: f.registry, API: f.creds.API}
	defer func() { credentials.TestSockets = nil }()
	var out, errOut bytes.Buffer
	code := Main(context.Background(), append([]string{"docker"}, args...),
		Streams{In: strings.NewReader(stdin), Out: &out, Err: &errOut}, func(k string) string { return f.env[k] })
	return result{out.String(), errOut.String(), code}
}

// A login is kept in Micropod's store, never in config.json, and is what
// a later pull and push send.
func TestALoginIsKeptByMicropodNeverInConfigJSON(t *testing.T) {
	f := newRegistryFixture(t)
	if r := f.run("ok-pass\n", "login", "-u", "ok-user", "--password-stdin", "registry.example"); r.code != 0 ||
		r.out != "Login Succeeded\n" || r.err != "" {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(filepath.Join(f.config, "config.json")); !os.IsNotExist(err) {
		data, _ := os.ReadFile(filepath.Join(f.config, "config.json"))
		t.Fatalf("login wrote config.json: %s", data)
	}
	if r := f.run("", "pull", "registry.example/team/app:1"); r.code != 0 {
		t.Fatalf("the login was not sent: %+v", r)
	}
	f.engine.Reset()
	if r := f.run("", "push", "registry.example/team/app:1"); r.code != 0 || !strings.Contains(r.out, "1: digest:") {
		t.Fatalf("%+v", r)
	}
	if reqs := f.engine.Requests(); len(reqs) != 1 || !strings.Contains(string(reqs[0].Auth), `"username":"ok-user"`) {
		t.Fatalf("push sent %+v", reqs)
	}
	// With Micropod's API unreachable, a login fails rather than fall back
	// to plaintext.
	f.registry = filepath.Join(t.TempDir(), "gone.sock")
	r := f.run("ok-pass\n", "login", "-u", "ok-user", "--password-stdin", "registry.example")
	if r.code != 1 || !strings.HasPrefix(r.err, "micropod docker: Micropod's registry logins are unavailable: its API is not serving ") {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(filepath.Join(f.config, "config.json")); !os.IsNotExist(err) {
		t.Fatal("a failed save wrote config.json")
	}
}

// A registry whose login docker keeps in a credential helper: nothing is
// run, and the registry's refusal says where the login is and how to give
// Micropod one.
func TestALoginInADockerHelperIsNamedNotRun(t *testing.T) {
	f := newRegistryFixture(t)
	if err := os.WriteFile(filepath.Join(f.config, "config.json"), []byte(`{"credsStore":"osxkeychain"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.env["PATH"] = t.TempDir() // no docker-credential-osxkeychain to run, were it tried
	r := f.run("", "pull", "registry.example/team/app:1")
	want := "Error response from daemon: Head \"https://registry.example/v2/team/app/manifests/1\": unauthorized: " +
		"authentication required\nmicropod docker: " + filepath.Join(f.config, "config.json") + " keeps the login for " +
		"registry.example in docker-credential-osxkeychain, which Micropod's docker command does not run; " +
		"`docker login registry.example` stores one for Micropod\n"
	if r.code != 1 || r.err != want {
		t.Fatalf("%+v\nwant %q", r, want)
	}
	// A pull that needs no login says nothing about it.
	if r := f.run("", "pull", "busybox:1.36.1"); r.code != 0 || r.err != "" {
		t.Fatalf("%+v", r)
	}
}

// A Micropod engine does not search (501): the command asks the
// registry's search API itself, as dockerd would, with dockerd's filters.
func TestSearchAsksTheRegistryWhenTheEngineDoesNot(t *testing.T) {
	var asked []string
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		asked = append(asked, r.URL.RequestURI()+" token="+r.Header.Get("X-Docker-Token")+" auth="+user+":"+pass)
		_, _ = w.Write([]byte(`{"num_results":3,"query":"busybox","results":[
			{"name":"busybox","description":"Busybox base image.","star_count":3420,"is_official":true,"is_automated":false},
			{"name":"radial/busyboxplus","description":"Full-chain busybox","star_count":42,"is_official":false,"is_automated":true},
			{"name":"nobody/busybox","description":"","star_count":0,"is_official":false,"is_automated":false}]}`))
	}))
	defer registry.Close()
	old := searchIndexURL
	searchIndexURL = func(index string) string { return registry.URL + "/" + index + "/v1/" }
	defer func() { searchIndexURL = old }()

	f := newRegistryFixture(t)
	r := f.run("", "search", "--format", "{{.Name}} {{.StarCount}} {{.IsOfficial}}", "library/busybox")
	if r.code != 0 || r.out != "busybox 3420 [OK]\nradial/busyboxplus 42 \nnobody/busybox 0 \n" || r.err != "" {
		t.Fatalf("%+v", r)
	}
	if r := f.run("", "search", "-f", "stars=5", "-f", "is-official=false", "--limit", "3", "busybox"); r.code != 0 ||
		!strings.Contains(r.out, "radial/busyboxplus") || strings.Contains(r.out, "nobody") || strings.Contains(r.out, "[OK]") {
		t.Fatalf("filters: %+v", r)
	}
	for args, want := range map[string]string{
		"--limit 101 busybox":        "Error response from daemon: limit 101 is outside the range of [1, 100]\n",
		"-f bogus=1 busybox":         "Error response from daemon: invalid filter 'bogus'\n",
		"-f is-official=x busybox":   "Error response from daemon: invalid filter 'is-official=[x]'\n",
		"https://registry.example/x": "Error response from daemon: invalid repository name: repository name (https://registry.example/x) should not have a scheme\n",
	} {
		if r := f.run("", append([]string{"search"}, strings.Fields(args)...)...); r.code != 1 || r.err != want {
			t.Errorf("search %s: %+v, want %q", args, r, want)
		}
	}
	if r := f.run("", "search", "registry.example/team/app"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if r := f.run("ok-pass\n", "login", "-u", "ok-user", "--password-stdin"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if r := f.run("", "search", "busybox"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	want := []string{
		"/docker.io/v1/search?q=busybox&n=25 token=true auth=:",
		"/docker.io/v1/search?q=busybox&n=3 token=true auth=:",
		"/registry.example/v1/search?q=team%2Fapp&n=25 token=true auth=:",
		// A stored login goes only to Micropod's engine: the registry's own
		// search API gets none.
		"/docker.io/v1/search?q=busybox&n=25 token=true auth=:",
	}
	if strings.Join(asked, "\n") != strings.Join(want, "\n") {
		t.Fatalf("asked the registry\n%s\nwant\n%s", strings.Join(asked, "\n"), strings.Join(want, "\n"))
	}
}

func TestPlatformsAreReadAsContainerdReadsThem(t *testing.T) {
	for spec, want := range map[string]platform{
		"linux/amd64":    {OS: "linux", Architecture: "amd64"},
		"linux/x86_64":   {OS: "linux", Architecture: "amd64"},
		"Linux/AArch64":  {OS: "linux", Architecture: "arm64"},
		"linux/arm64/v8": {OS: "linux", Architecture: "arm64"},
		"linux/arm":      {OS: "linux", Architecture: "arm", Variant: "v7"},
		"linux/armhf":    {OS: "linux", Architecture: "arm", Variant: "v7"},
		"linux/arm/6":    {OS: "linux", Architecture: "arm", Variant: "v6"},
		"windows/amd64":  {OS: "windows", Architecture: "amd64"},
		"linux/riscv64":  {OS: "linux", Architecture: "riscv64"},
		"macos/arm64":    {OS: "darwin", Architecture: "arm64"},
		"linux/amd64/v3": {OS: "linux", Architecture: "amd64", Variant: "v3"},
	} {
		if got, err := parsePlatform(spec); err != nil || got != want {
			t.Errorf("%s: %+v %v, want %+v", spec, got, err, want)
		}
	}
	for _, spec := range []string{"", "linux/", "linux/amd64/v3/x", "not a platform", "nothing"} {
		if got, err := parsePlatform(spec); err == nil {
			t.Errorf("%q: %+v, want an error", spec, got)
		}
	}
}

// Micropod's stored logins go only to this Mac's own engine, decided by
// the socket's path, never by what the engine answers: an engine elsewhere
// (here the same fake, answering Micropod-Engine: 1, on its own socket)
// gets no stored login from Micropod's keychain, and one stderr line says so.
// A login the user gives docker (config.json, or `docker login` against that
// engine) is sent to that engine without exposing Micropod's keychain.
// An impostor bound under the machine's run directory (or behind the machine
// socket's symlink) always fails closed on both pull and login.
func TestStoredLoginsGoOnlyToThisMacsEngine(t *testing.T) {
	f := newRegistryFixture(t)
	if r := f.run("ok-pass\n", "login", "-u", "ok-user", "--password-stdin", "registry.example"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	elsewhere, err := fakeengine.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer elsewhere.Close()
	f.env["DOCKER_HOST"] = elsewhere.Host
	r := f.run("", "pull", "registry.example/team/app:1")
	line := "micropod docker: Micropod's login for registry.example is not sent to " + elsewhere.Host +
		": it is not this Mac's Micropod engine; this engine gets DOCKER_AUTH_CONFIG's or config.json's logins only\n"
	if r.code != 1 || !strings.HasPrefix(r.err, line) || !strings.Contains(r.err, "unauthorized") {
		t.Fatalf("%+v", r)
	}
	reqs := elsewhere.Requests()
	if len(reqs) != 1 || string(reqs[0].Auth) != "{}" {
		t.Fatalf("the engine elsewhere received %+v", reqs)
	}
	// docker's own plaintext login is the user's choice: sent as set, with no
	// spurious withhold warning once config.json holds a login for that engine.
	if err := os.WriteFile(filepath.Join(f.config, "config.json"),
		[]byte(`{"auths":{"registry.example":{"auth":"b2stdXNlcjpvay1wYXNz"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	elsewhere.Reset()
	if r := f.run("", "pull", "registry.example/team/app:1"); r.code != 0 || strings.Contains(r.err, "is not sent to") {
		t.Fatalf("%+v", r)
	}
	if reqs := elsewhere.Requests(); len(reqs) != 1 || !strings.Contains(string(reqs[0].Auth), `"username":"ok-user"`) {
		t.Fatalf("config.json's login was not sent: %+v", reqs)
	}
	// A listener under the machine's run directory that is not Micropod's
	// engine (a Cuttlefish runner's socket, or one anybody bound there):
	// the service sees the connection's descriptor and refuses, the engine
	// gets {}, and stderr says why.
	if err := os.Remove(filepath.Join(f.config, "config.json")); err != nil {
		t.Fatal(err)
	}
	impostor, err := fakeengine.StartAt(filepath.Join(f.env["MICROPOD_HVF_ROOT"], "run", "x.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer impostor.Close()
	f.env["DOCKER_HOST"] = impostor.Host
	f.creds.ResetSeen()
	r = f.run("", "pull", "registry.example/team/app:1")
	if r.code != 1 || !strings.Contains(r.err, "its listener is not Micropod's signed engine") {
		t.Fatalf("an impostor under the run directory: %+v", r)
	}
	if reqs := impostor.Requests(); len(reqs) != 1 || string(reqs[0].Auth) != "{}" {
		t.Fatalf("the impostor received %+v", reqs)
	}
	if seen := f.creds.Seen(); len(seen) != 1 || !strings.HasPrefix(seen[0], "refused ") {
		t.Fatalf("the service saw %v", seen)
	}
	if r := f.run("ok-pass\n", "login", "-u", "ok-user", "--password-stdin", "registry.example"); r.code != 1 ||
		!strings.Contains(r.err, "no login is sent to "+impostor.Host) {
		t.Fatalf("login through the impostor: %+v", r)
	}
	// Replacing the machine's own docker.sock symlink with one pointing at an
	// untrusted socket outside hvf/run must still fail closed (never fall back
	// to the external login path).
	delete(f.env, "DOCKER_HOST")
	machineSock := filepath.Join(f.env["MICROPOD_HVF_ROOT"], "run", "docker.sock")
	if err := os.Remove(machineSock); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere.Socket, machineSock); err != nil {
		t.Fatal(err)
	}
	if r := f.run("ok-pass\n", "login", "-u", "ok-user", "--password-stdin", "registry.example"); r.code != 1 ||
		!strings.Contains(r.err, "its listener is not Micropod's signed engine") {
		t.Fatalf("hijacked machine socket: %+v", r)
	}
	if err := os.Remove(machineSock); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.engine.Socket, machineSock); err != nil {
		t.Fatal(err)
	}
	// The machine's own socket (Micropod's engine): the login goes.
	if r := f.run("", "pull", "registry.example/team/app:1"); r.code != 0 || r.err != "" {
		t.Fatalf("%+v", r)
	}
}

// Against a non-Micropod engine (Docker Desktop, OrbStack, Colima, a remote
// daemon), `docker login` authenticates via that engine's POST /auth, keeps
// the login in config.json (0600, keeping credsStore/currentContext intact),
// and works even when Micropod's API and machine are not running. Subsequent
// pull/push/login/logout use config.json without touching Micropod's keychain.
func TestExternalEngineLoginPullPushLogout(t *testing.T) {
	f := newRegistryFixture(t)
	// Seed a Micropod keychain login first to verify external logout leaves it untouched.
	if r := f.run("ok-pass\n", "login", "-u", "ok-user", "--password-stdin", "registry.example"); r.code != 0 {
		t.Fatalf("seed micropod login: %+v", r)
	}

	desktop, err := fakeengine.StartWith(true)
	if err != nil {
		t.Fatal(err)
	}
	defer desktop.Close()

	// Configure a Docker Desktop-style context + config.json (with credsStore),
	// and point Micropod's registry socket at a missing path so we prove
	// Docker Desktop workflows do not require Micropod's API to be running.
	if r := f.run("", "context", "create", "desktop-linux", "--docker", "host="+desktop.Host); r.code != 0 {
		t.Fatalf("create desktop context: %+v", r)
	}
	if err := os.WriteFile(filepath.Join(f.config, "config.json"),
		[]byte(`{"auths":{"https://index.docker.io/v1/":{}},"credsStore":"osxkeychain","currentContext":"desktop-linux"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.registry = filepath.Join(t.TempDir(), "no-micropod-api.sock")

	// Rejected credentials write nothing.
	if r := f.run("nope\n", "login", "-u", "bad", "--password-stdin", "registry.example"); r.code != 1 ||
		!strings.Contains(strings.ToLower(r.err), "unauthorized") {
		t.Fatalf("bad login: %+v", r)
	}
	data, _ := os.ReadFile(filepath.Join(f.config, "config.json"))
	if strings.Contains(string(data), "registry.example") {
		t.Fatalf("failed login wrote config.json: %s", data)
	}

	// Accepted password login writes config.json (0600), preserves credsStore
	// and currentContext, and warns that the password is stored unencrypted.
	r := f.run("ok-pass\n", "login", "-u", "ok-user", "--password-stdin", "registry.example")
	if r.code != 0 || r.out != "Login Succeeded\n" || !strings.Contains(r.err, "stored unencrypted") {
		t.Fatalf("external login: %+v", r)
	}
	if st, _ := os.Stat(filepath.Join(f.config, "config.json")); st.Mode().Perm() != 0o600 {
		t.Fatalf("config.json mode = %v, want 0600", st.Mode())
	}
	data, _ = os.ReadFile(filepath.Join(f.config, "config.json"))
	if !strings.Contains(string(data), `"credsStore": "osxkeychain"`) ||
		!strings.Contains(string(data), `"currentContext": "desktop-linux"`) ||
		!strings.Contains(string(data), `"registry.example"`) {
		t.Fatalf("unexpected config.json:\n%s", data)
	}

	// Pull and push against Docker Desktop send the saved login cleanly.
	if r := f.run("", "pull", "registry.example/team/app:1"); r.code != 0 || r.err != "" {
		t.Fatalf("external pull: %+v", r)
	}
	desktop.Reset()
	if r := f.run("", "push", "registry.example/team/app:1"); r.code != 0 || !strings.Contains(r.out, "1: digest:") {
		t.Fatalf("external push: %+v", r)
	}
	if reqs := desktop.Requests(); len(reqs) != 1 || !strings.Contains(string(reqs[0].Auth), `"username":"ok-user"`) {
		t.Fatalf("external push sent %+v", reqs)
	}

	// Re-login with no flags authenticates with the stored config.json credentials.
	if r := f.run("", "login", "registry.example"); r.code != 0 || r.out != "Login Succeeded\n" ||
		!strings.Contains(r.err, "Authenticating with existing credentials... [Username: ok-user]") {
		t.Fatalf("external stored login: %+v", r)
	}

	// IdentityToken login stores identitytoken rather than a plaintext password
	// and prints no unencrypted password warning.
	if r := f.run("token-pass\n", "login", "-u", "token-user", "--password-stdin", "registry.example"); r.code != 0 ||
		r.out != "Login Succeeded\n" || strings.Contains(r.err, "stored unencrypted") {
		t.Fatalf("external token login: %+v", r)
	}
	data, _ = os.ReadFile(filepath.Join(f.config, "config.json"))
	if !strings.Contains(string(data), `"identitytoken"`) || strings.Contains(string(data), "token-pass") {
		t.Fatalf("token login config.json:\n%s", data)
	}

	// Docker Hub login and logout map to https://index.docker.io/v1/.
	if r := f.run("ok-pass\n", "login", "-u", "ok-user", "--password-stdin"); r.code != 0 || r.out != "Login Succeeded\n" {
		t.Fatalf("external hub login: %+v", r)
	}
	data, _ = os.ReadFile(filepath.Join(f.config, "config.json"))
	if !strings.Contains(string(data), `"https://index.docker.io/v1/"`) || !strings.Contains(string(data), `"auth":`) {
		t.Fatalf("hub login config.json:\n%s", data)
	}
	if r := f.run("", "logout", "docker.io"); r.code != 0 || r.err != "" ||
		r.out != "Removing login credentials for docker.io\n" {
		t.Fatalf("external hub logout: %+v", r)
	}
	data, _ = os.ReadFile(filepath.Join(f.config, "config.json"))
	if strings.Contains(string(data), "index.docker.io") {
		t.Fatalf("hub logout left entry:\n%s", data)
	}

	// External logout removes registry.example from config.json, leaves
	// credsStore/currentContext intact, and does NOT erase Micropod's keychain.
	if r := f.run("", "logout", "registry.example"); r.code != 0 || r.err != "" ||
		r.out != "Removing login credentials for registry.example\n" {
		t.Fatalf("external logout: %+v", r)
	}
	desktop.Reset()
	if r := f.run("", "pull", "registry.example/team/app:1"); r.code != 1 || !strings.Contains(r.err, "unauthorized") {
		t.Fatalf("pull after external logout: %+v", r)
	}
	if reqs := desktop.Requests(); len(reqs) != 1 || string(reqs[0].Auth) != "{}" {
		t.Fatalf("pull after external logout sent %+v", reqs)
	}

	// Switching back to Micropod's own engine still has its keychain login intact.
	f.registry = f.creds.Registry
	if r := f.run("", "context", "use", "default"); r.code != 0 {
		t.Fatalf("switch back to default context: %+v", r)
	}
	if r := f.run("", "pull", "registry.example/team/app:1"); r.code != 0 || r.err != "" {
		t.Fatalf("micropod pull after external logout: %+v", r)
	}
}

// search's own request to a registry: HTTPS only, and a login never
// follows a redirect to another host, a subdomain included.
func TestSearchNeverSendsALoginToAnotherHost(t *testing.T) {
	var seen []string
	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Host+" "+r.Header.Get("Authorization"))
		switch r.Host {
		case "registry.test":
			http.Redirect(w, r, "https://mirror.registry.test/v1/search?"+r.URL.RawQuery, http.StatusFound)
		case "plain.test":
			http.Redirect(w, r, "http://mirror.plain.test/v1/search", http.StatusFound)
		default:
			_, _ = w.Write([]byte(`{"results":[{"name":"busybox","star_count":1}]}`))
		}
	}))
	defer registry.Close()
	addr := registry.Listener.Addr().String()
	oldClient, oldURL := searchClient, searchIndexURL
	defer func() { searchClient, searchIndexURL = oldClient, oldURL }()
	client := *searchClient
	transport := registry.Client().Transport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	transport.TLSClientConfig.InsecureSkipVerify = true
	client.Transport = transport
	searchClient = &client
	searchIndexURL = func(index string) string { return "https://" + index + "/v1/" }

	f := newRegistryFixture(t)
	// The user's own login for registry.test (a stored one never goes to a
	// registry directly).
	if err := os.WriteFile(filepath.Join(f.config, "config.json"),
		[]byte(`{"auths":{"registry.test":{"auth":"b2stdXNlcjpvay1wYXNz"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := f.run("", "search", "registry.test/busybox"); r.code != 0 || !strings.Contains(r.out, "busybox") {
		t.Fatalf("%+v", r)
	}
	want := []string{"registry.test Basic b2stdXNlcjpvay1wYXNz", "mirror.registry.test "}
	if strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the registry saw\n%s\nwant\n%s", strings.Join(seen, "\n"), strings.Join(want, "\n"))
	}
	if r := f.run("", "search", "plain.test/busybox"); r.code != 1 || !strings.Contains(r.err, "not HTTPS") {
		t.Fatalf("a redirect to http: %+v", r)
	}
}

// credentialsPut stores a login in the fixture's store, as login would.
func credentialsPut(f *registryFixture, server, user, password string) error {
	return credentials.NewStore(credentials.Sockets{Registry: f.creds.Registry, API: f.creds.API}).Put(context.Background(),
		credentials.Login{Server: server, Username: user, Password: password})
}
