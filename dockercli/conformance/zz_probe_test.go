package conformance

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/castlemilk/micropod/dockercli/conformance/fakeengine"
)

func TestZZProbeCompose(t *testing.T) {
	oracle := os.Getenv("MICROPOD_DOCKER_ORACLE")
	plugin := os.Getenv("MICROPOD_DOCKER_COMPOSE_ORACLE")
	if oracle == "" {
		t.Skip()
	}
	fake, err := fakeengine.StartWith(os.Getenv("ZZ_MOBY") != "")
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "cfg", "cli-plugins"), 0o700)
	os.Symlink(plugin, filepath.Join(dir, "cfg", "cli-plugins", "docker-compose"))
	os.MkdirAll(filepath.Join(dir, "demo"), 0o700)
	os.WriteFile(filepath.Join(dir, "demo", "compose.yaml"), []byte(os.Getenv("ZZ_COMPOSE")), 0o600)
	for _, args := range strings.Split(os.Getenv("ZZ_STEPS"), ";") {
		fake.Reset()
		cmd := exec.Command(oracle, append([]string{"compose", "--project-directory", filepath.Join(dir, "demo")}, strings.Fields(args)...)...)
		cmd.Env = []string{"HOME=" + dir, "DOCKER_CONFIG=" + filepath.Join(dir, "cfg"), "DOCKER_HOST=" + fake.Host, "PATH=/usr/bin:/bin"}
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		fmt.Printf("=== %s: %v\n%s\n", args, err, out.String())
		for _, r := range fake.Requests() {
			fmt.Printf("  %s %s?%s %s\n", r.Method, r.Path, r.Query, string(r.Body))
		}
	}
}
