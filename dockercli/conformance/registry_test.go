package conformance

// Stage 1, registries: login and logout, the login a pull, push and run
// send (X-Registry-Auth, compared decoded), push, and search. docker keeps
// its logins in the case's config.json (plaintext, no helper); Micropod's
// command keeps them in its API's store (a fake on MICROPOD_REGISTRY_SOCK).
// Both reach the fake as this Mac's own engine (the machine's socket, a
// link to it): Micropod's command sends its stored logins to no other.

func init() {
	cases = append(cases, registries...)
}

const (
	whyUnencrypted = "docker warns that it stored the password unencrypted in config.json; Micropod's command stores " +
		"it in the login keychain through Micropod's API and has nothing to warn about"
	whyLogoutDockerIO = "`docker logout docker.io` leaves docker's own Docker Hub login (its key is " +
		"https://index.docker.io/v1/), so docker still sends it; Micropod's command removed its Docker Hub login"
	hubAuth = `{"auths":{"https://index.docker.io/v1/":{"auth":"b2stdXNlcjpvay1wYXNz"}}}`
)

// onMachine reaches the fake engine through the machine's socket.
func onMachine(c Case) Case {
	for i := range c.Steps {
		c.Steps[i].Env["DOCKER_HOST"] = "{MACHINE_SOCKET}"
	}
	return c
}

func env(k, v string, s Step) Step {
	if s.Env == nil {
		s.Env = map[string]string{}
	}
	s.Env[k] = v
	return s
}

var registries = []Case{
	onMachine(fake("registry-login",
		// Flags refused before anything is asked.
		exact("login", "--password-stdin"),
		exact("login", "-u", "a", "-p", "x", "--password-stdin"),
		exact("login", "-u", ""),
		exact("login", "-u", "a", "-p", ""),
		in("", exact("login", "-u", "a", "--password-stdin")),
		exact("login", "a", "b"),
		// Not a terminal: no prompt.
		exact("login", "-u", "ok-user", "registry.example"),
		exact("login", "registry.example"),
		// A login the registry refuses: nothing stored.
		in("nope\n", exact("login", "-u", "bad", "--password-stdin", "registry.example")),
		exact("pull", "registry.example/team/app:1"),
		// One it takes, then used by pull and push.
		in("ok-pass\n", step(Stdout, whyUnencrypted, "login", "-u", "ok-user", "--password-stdin", "registry.example")),
		exact("pull", "registry.example/team/app:1"),
		exact("tag", "registry.example/team/app:1", "registry.example/team/app:2"),
		exact("push", "registry.example/team/app:1"),
		exact("push", "-q", "registry.example/team/app:2"),
		exact("push", "-a", "registry.example/team/app"),
		exact("push", "registry.example/team/app"),
		exact("push", "--platform", "linux/amd64", "registry.example/team/app:1"),
		exact("push", "-a", "registry.example/team/app:1"),
		exact("push", "registry.example/team/app@sha256:"+
			"0000000000000000000000000000000000000000000000000000000000000000"),
		exact("push", "registry.example/team/nothing:1"),
		exact("image", "push", "registry.example/team/app:1"),
		// The stored login, tried first.
		exact("login", "registry.example"),
		exact("logout", "registry.example"),
		exact("pull", "registry.example/team/app:1"),
		exact("push", "registry.example/team/app:1"),
		exact("logout", "registry.example"),
		// -p with a warning; an identity token kept in place of the password.
		step(Stdout, whyUnencrypted, "login", "-u", "ok-user", "-p", "ok-pass", "https://registry.example/v2/"),
		exact("logout", "https://registry.example/v2/"),
		in("token-pass\n", exact("login", "-u", "token-user", "--password-stdin", "registry.example")),
		exact("push", "registry.example/team/app:1"),
		exact("logout", "registry.example"),
		// Docker Hub.
		in("ok-pass\n", step(Stdout, whyUnencrypted, "login", "-u", "ok-user", "--password-stdin")),
		exact("pull", "busybox"),
		exact("logout"),
		in("ok-pass\n", step(Stdout, whyUnencrypted, "login", "-u", "ok-user", "--password-stdin", "docker.io")),
		exact("logout", "docker.io"),
		anyRequests(whyLogoutDockerIO, exact("pull", "busybox")),
		exact("logout"),
		// DOCKER_AUTH_CONFIG: read before any store, with docker's warning.
		env("DOCKER_AUTH_CONFIG", hubAuth, exact("pull", "alpine")),
		env("DOCKER_AUTH_CONFIG", hubAuth, exact("logout")),
		env("DOCKER_AUTH_CONFIG", hubAuth, in("ok-pass\n", step(Stdout, whyUnencrypted,
			"login", "-u", "ok-user", "--password-stdin", "registry.example"))),
		exact("logout", "registry.example"),
	)),
	onMachine(moby(fake("registry-search",
		exact("search", "busybox"),
		exact("search", "--limit", "2", "busybox"),
		exact("search", "--no-trunc", "busybox"),
		exact("search", "--format", "{{.Name}}: {{.StarCount}} {{.IsOfficial}}", "busybox"),
		exact("search", "--format", "json", "busybox"),
		exact("search", "--format", "{{json .}}", "--no-trunc", "busybox"),
		exact("search", "--format", "table {{.Name}}\t{{.IsOfficial}}", "busybox"),
		exact("search", "-f", "is-official=true", "busybox"),
		exact("search", "-f", "stars=10", "-f", "stars=5", "busybox"),
		exact("search", "-f", "is-automated=true", "busybox"),
		exact("search", "-f", "is-official=maybe", "busybox"),
		exact("search", "-f", "stars=lots", "busybox"),
		exact("search", "-f", "bogus=1", "busybox"),
		exact("search", "--limit", "101", "busybox"),
		exact("search", "--format", "{{.Nope}}", "busybox"),
		exact("search"),
		exact("search", "registry.example/team/app"),
		// A login sent with a search (docker.io's key).
		in("ok-pass\n", step(Stdout, whyUnencrypted, "login", "-u", "ok-user", "--password-stdin")),
		exact("search", "busybox"),
		exact("logout"),
	))),
}
