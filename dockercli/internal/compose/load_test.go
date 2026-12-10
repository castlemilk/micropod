package compose

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/cli"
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

// env_file's long syntax with `format: raw` loads as docker compose loads
// it: raw values verbatim, a later file over an earlier one, a missing
// optional file skipped, and environment over all of them.
// With no -f, a directory's Compose file is found by docker compose's
// names in its order (compose-go's cli.DefaultFileNames). micropod compose
// searches the same list (defaultFileNames in
// Sources/MicropodCLI/ComposeCommands.swift): both tools pick the same file.
func TestComposeDefaultFileNames(t *testing.T) {
	want := []string{"compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"}
	if !slices.Equal(cli.DefaultFileNames, want) {
		t.Fatalf("cli.DefaultFileNames = %v, want %v (keep micropod compose's list the same)", cli.DefaultFileNames, want)
	}
	for _, files := range [][]string{want, want[1:], want[2:], want[3:]} {
		dir := t.TempDir()
		for _, name := range files {
			body := "name: " + strings.NewReplacer(".", "-").Replace(name) + "\nservices:\n  web:\n    image: busybox:1.36.1\n"
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		p, err := Load(context.Background(), Options{ProjectDir: dir, Env: []string{"PWD=" + dir}}, nil)
		if err != nil {
			t.Fatalf("%v: %v", files, err)
		}
		if got := filepath.Base(p.ComposeFiles[0]); got != files[0] {
			t.Errorf("with %v present, loaded %s, want %s", files, got, files[0])
		}
	}
}

func TestComposeEnvFileRawFormat(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"compose.yaml": "services:\n" +
			"  web:\n" +
			"    image: busybox:1.36.1\n" +
			"    env_file:\n" +
			"      - path: raw.env\n" +
			"        format: raw\n" +
			"      - path: missing.env\n" +
			"        required: false\n" +
			"      - default.env\n" +
			"    environment:\n" +
			"      OVERRIDE: from-environment\n",
		"raw.env":     "QUOTED=\"a b\"\nDOLLAR=$HOME\\x\nOVERRIDE=raw\nLATER=raw\n  # comment\nINHERITED\nUNSET\n",
		"default.env": "LATER=\"default\"\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p, err := Load(context.Background(), Options{
		Files: []string{filepath.Join(dir, "compose.yaml")},
		Env:   []string{"HOME=/home/test", "INHERITED=from-host"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"QUOTED":    `"a b"`,
		"DOLLAR":    `$HOME\x`,
		"OVERRIDE":  "from-environment",
		"LATER":     "default",
		"INHERITED": "from-host",
	}
	env := p.Services["web"].Environment
	for key, value := range want {
		if got := env[key]; got == nil || *got != value {
			t.Errorf("%s = %v, want %q (environment %v)", key, got, value, envList(env))
		}
	}
	if _, ok := env["UNSET"]; ok {
		t.Errorf("UNSET is set (%v): a bare key with no value is left out", envList(env))
	}

	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"),
		[]byte("services:\n  web:\n    image: busybox:1.36.1\n    env_file:\n      - path: raw.env\n        format: yaml\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(context.Background(), Options{Files: []string{filepath.Join(dir, "compose.yaml")}, Env: []string{}}, nil); err == nil ||
		!strings.Contains(err.Error(), `unsupported env_file format "yaml"`) {
		t.Fatalf("load with format yaml: %v, want unsupported env_file format", err)
	}
}

// Exactly `env_file: [{path: x, required: false, format: raw}]`: read when
// the file is there, skipped when it is not.
func TestComposeEnvFileOptionalRaw(t *testing.T) {
	const yaml = "services:\n  web:\n    image: busybox:1.36.1\n    env_file: [{path: x, required: false, format: raw}]\n"
	for _, present := range []bool{true, false} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		if present {
			if err := os.WriteFile(filepath.Join(dir, "x"), []byte("RAW=\"kept\" $NOT\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		p, err := Load(context.Background(), Options{Files: []string{filepath.Join(dir, "compose.yaml")}, Env: []string{}}, nil)
		if err != nil {
			t.Fatalf("present %v: %v", present, err)
		}
		got, set := p.Services["web"].Environment["RAW"]
		switch {
		case present && (!set || got == nil || *got != `"kept" $NOT`):
			t.Errorf("present: RAW = %v, want %q", envList(p.Services["web"].Environment), `"kept" $NOT`)
		case !present && set:
			t.Errorf("absent: RAW is set: %v", envList(p.Services["web"].Environment))
		}
	}
}

// A malformed env file (or .env) fails to load with its path and line
// number, and never with a value: env files hold secrets, and the error
// reaches CI logs.
func TestComposeEnvFileErrorsCarryNoValues(t *testing.T) {
	const secret = "hunter2-s3cret"
	for _, tc := range []struct {
		name, format, content, want string
	}{
		{"unexpected character", "", "OK=1\nBAD!KEY=" + secret + "\n", `line 2: unexpected character "!" in a variable name`},
		// compose-go counts the line the file ends on.
		{"unterminated quote", "", "OK=1\nKEY=\"" + secret + "\n", "line 3: unterminated quoted value"},
		{"invalid template", "", "KEY=" + secret + "${\n", "Invalid template"},
		{"raw without a name", "raw", "OK=1\n=" + secret + "\n", "line 2: no variable name"},
		{"raw key with whitespace", "raw", secret + " " + secret + "\n", "line 1: variable name contains whitespace"},
		{"raw invalid utf-8", "raw", "KEY=" + secret + "\xff\n", "line 1: invalid UTF-8"},
		{".env", ".env", "BAD!KEY=" + secret + "\n", `line 1: unexpected character "!" in a variable name`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			file, yaml := "app.env", "services:\n  web:\n    image: busybox:1.36.1\n    env_file: [{path: app.env, format: "+tc.format+"}]\n"
			switch tc.format {
			case "":
				yaml = "services:\n  web:\n    image: busybox:1.36.1\n    env_file: app.env\n"
			case ".env":
				file, yaml = ".env", "services:\n  web:\n    image: busybox:1.36.1\n"
			}
			for name, content := range map[string]string{"compose.yaml": yaml, file: tc.content} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := Load(context.Background(), Options{Files: []string{filepath.Join(dir, "compose.yaml")}, Env: []string{}}, nil)
			if err == nil {
				t.Fatal("loaded a malformed env file")
			}
			if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "s3cret") {
				t.Errorf("the error quotes the file's value: %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), filepath.Join(dir, file)) {
				t.Errorf("error %q, want the path and %q", err, tc.want)
			}
		})
	}
}
