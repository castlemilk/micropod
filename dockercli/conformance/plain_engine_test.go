package conformance

// A plain Docker Engine API fixture, as another repository's tests serve
// one: /_ping, /info, one container's and one volume's inspect, nothing
// else. docker asks it only those; so must Micropod's docker, on an
// explicit -H and on DOCKER_HOST alike. The cassette answers any other
// request 501 and fails the case (newEnv), and strayRequests fails a GET
// /version outside `docker version`.

func init() {
	cases = append(cases, plainEngine)
}

var plainEngine = Case{Name: "plain-docker-engine", Engine: "plain-docker-engine", Steps: []Step{
	step(Stdout, whyNotMicropod, "-H", "{ENGINE}", "info", "--format", "{{.ServerVersion}} {{.Name}} {{.OSType}}/{{.Architecture}}"),
	step(Stdout, whyNotMicropod, "-H", "{ENGINE}", "inspect", "--format", "{{.Name}} {{.State.Status}} {{.Config.Image}}", "fixture-app"),
	step(Stdout, whyNotMicropod, "-H", "{ENGINE}", "volume", "inspect", "--format", "{{.Name}} {{.Driver}} {{.Mountpoint}}", "fixture-data"),
	{Args: []string{"info", "--format", "{{.ServerVersion}}"}, Env: map[string]string{"DOCKER_HOST": "{ENGINE}"},
		Mode: Stdout, Why: whyNotMicropod},
	{Args: []string{"inspect", "--format", "{{json .Mounts}}", "fixture-app"}, Env: map[string]string{"DOCKER_HOST": "{ENGINE}"},
		Mode: Stdout, Why: whyNotMicropod},
	{Args: []string{"volume", "inspect", "--format", "{{json .Labels}}", "fixture-data"},
		Env: map[string]string{"DOCKER_HOST": "{ENGINE}"}, Mode: Stdout, Why: whyNotMicropod},
}}
