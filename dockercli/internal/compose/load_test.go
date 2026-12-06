package compose

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattn/go-shellwords"
)

// go-shellwords, which compose-go splits command strings with, can run a
// backtick's text with $SHELL -c. It does only when ParseBacktick is set,
// and nothing linked sets it: a Compose file's backticks (and $( )) stay
// text, whatever the command, entrypoint or healthcheck holds, and nothing
// on the Mac runs. Traps stand in for $SHELL and for sh first on PATH.
func TestComposeBackticksNeverRunAnything(t *testing.T) {
	if shellwords.ParseBacktick || shellwords.ParseEnv {
		t.Fatalf("go-shellwords' package settings: ParseBacktick %v, ParseEnv %v", shellwords.ParseBacktick, shellwords.ParseEnv)
	}
	dir := t.TempDir()
	markers := filepath.Join(dir, "markers")
	traps := filepath.Join(dir, "traps")
	for _, d := range []string{markers, traps} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	trap := "#!/bin/sh\necho \"$0 $*\" >> '" + filepath.Join(markers, "started") + "'\n"
	for _, name := range []string{"sh", "bash", "zsh", "shell"} {
		if err := os.WriteFile(filepath.Join(traps, name), []byte(trap), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("SHELL", filepath.Join(traps, "shell"))
	t.Setenv("PATH", traps+":/usr/bin:/bin")
	file := filepath.Join(dir, "compose.yaml")
	touch := filepath.Join(dir, "touched")
	tick := func(s string) string { return "`" + s + "`" }
	yaml := strings.ReplaceAll("services:\n"+
		"  web:\n"+
		"    image: busybox:1.36.1\n"+
		"    command: echo "+tick("touch TOUCH")+" and $$(touch TOUCH)\n"+
		"    entrypoint: sh -c \""+tick("touch TOUCH")+"\"\n"+
		"    healthcheck:\n"+
		"      test: '"+tick("touch TOUCH")+"'\n"+
		"    labels:\n"+
		"      run: '"+tick("touch TOUCH")+"'\n"+
		"  job:\n"+
		"    image: busybox:1.36.1\n"+
		"    command: [\""+tick("touch TOUCH")+"\"]\n", "TOUCH", touch)
	if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := Load(context.Background(), Options{Files: []string{file}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.MarshalYAML(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(markers, "started")); err == nil {
		t.Fatalf("loading the project started a program: %s", data)
	}
	if _, err := os.Stat(touch); err == nil {
		t.Fatal("loading the project ran a backtick")
	}
	web := p.Services["web"]
	if got, want := strings.Join(web.Command, " "), "echo "+tick("touch "+touch)+" and $(touch "+touch+")"; got != want {
		t.Errorf("command %q, want %q: a backtick or $( ) was not kept as text", got, want)
	}
	if got, want := strings.Join(web.Entrypoint, " "), "sh -c "+tick("touch "+touch); got != want {
		t.Errorf("entrypoint %q, want %q", got, want)
	}

	// The control: with ParseBacktick set, the same file starts $SHELL,
	// and the trap says so.
	shellwords.ParseBacktick = true
	defer func() { shellwords.ParseBacktick = false }()
	if _, err := Load(context.Background(), Options{Files: []string{file}}, nil); err == nil {
		t.Log("loaded with ParseBacktick set")
	}
	if _, err := os.Stat(filepath.Join(markers, "started")); err != nil {
		t.Fatal("with ParseBacktick set, the trap saw nothing: this test would not notice a backtick running")
	}
}

// An include or extends from a git repository or an OCI registry is
// refused by name, before anything is fetched: Micropod's compose does not
// reach the network (or run git) to load a project.
func TestComposeRefusesRemoteIncludesAndExtends(t *testing.T) {
	for _, tc := range []struct{ name, yaml, ref string }{
		{"git include", "include:\n  - git@github.com:example/stack.git\nservices:\n  web:\n    image: busybox:1.36.1\n",
			"git@github.com:example/stack.git"},
		{"oci include", "include:\n  - oci://registry.example.com/stack:1\nservices:\n  web:\n    image: busybox:1.36.1\n",
			"oci://registry.example.com/stack:1"},
		{"https extends", "services:\n  web:\n    extends:\n      file: https://example.com/base.yaml\n      service: base\n",
			"https://example.com/base.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "compose.yaml")
			if err := os.WriteFile(file, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(context.Background(), Options{Files: []string{file}}, nil)
			want := tc.ref + ": an include or extends from a git repository or an OCI registry is not supported yet"
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("load: %v, want %q", err, want)
			}
		})
	}
}
