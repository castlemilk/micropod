package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDir(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if got := Dir("/flag", env(map[string]string{EnvConfig: "/env", "HOME": "/h"})); got != "/flag" {
		t.Fatal(got)
	}
	if got := Dir("", env(map[string]string{EnvConfig: "/env", "HOME": "/h"})); got != "/env" {
		t.Fatal(got)
	}
	if got := Dir("", env(map[string]string{"HOME": "/h"})); got != "/h/.docker" {
		t.Fatal(got)
	}
}

// Every key this program does not manage survives a save, and the default
// context is recorded by removing the key, as docker does.
func TestSaveKeepsEveryOtherKey(t *testing.T) {
	dir := t.TempDir()
	original := `{"auths":{"ghcr.io":{"auth":"eDp5"}},"credsStore":"osxkeychain","proxies":{"default":{"httpProxy":"p"}},"x-future":[1,2]}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	f.SetCurrentContext("micropod")
	if err := f.Save(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	_ = json.Unmarshal([]byte(original), &want)
	want["currentContext"] = "micropod"
	if mustJSON(got) != mustJSON(want) {
		t.Fatalf("got %s\nwant %s", mustJSON(got), mustJSON(want))
	}
	if !strings.Contains(string(data), "\n\t\"auths\"") {
		t.Fatalf("tab-indented as docker writes it:\n%s", data)
	}
	if st, _ := os.Stat(filepath.Join(dir, "config.json")); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	f, _ = Load(dir)
	if f.CurrentContext != "micropod" {
		t.Fatal(f.CurrentContext)
	}
	f.SetCurrentContext("default")
	_ = f.Save()
	data, _ = os.ReadFile(filepath.Join(dir, "config.json"))
	if strings.Contains(string(data), "currentContext") {
		t.Fatalf("default removes the key:\n%s", data)
	}
}

func TestSetAndRemoveAuthKeepEveryOtherKey(t *testing.T) {
	dir := t.TempDir()
	original := `{"auths":{"https://index.docker.io/v1/":{},"other.example":{"auth":"YTpi"}},"credsStore":"osxkeychain","currentContext":"desktop-linux","proxies":{"default":{"httpProxy":"p"}}}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetAuth("ghcr.io", map[string]string{"auth": "dXNlcjpwYXNz"}); err != nil {
		t.Fatal(err)
	}
	if err := f.Save(); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(filepath.Join(dir, "config.json")); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	f2, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if f2.String("credsStore") != "osxkeychain" || f2.CurrentContext != "desktop-linux" {
		t.Fatalf("lost keys: credsStore=%q currentContext=%q", f2.String("credsStore"), f2.CurrentContext)
	}
	var auths map[string]map[string]string
	if !f2.Decode("auths", &auths) || auths["ghcr.io"]["auth"] != "dXNlcjpwYXNz" || auths["other.example"]["auth"] != "YTpi" {
		t.Fatalf("unexpected auths: %+v", auths)
	}
	if removed := f2.RemoveAuth(func(k string) bool { return k == "ghcr.io" }); !removed {
		t.Fatal("expected ghcr.io to be removed")
	}
	if err := f2.Save(); err != nil {
		t.Fatal(err)
	}
	f3, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	auths = nil
	if !f3.Decode("auths", &auths) || auths["ghcr.io"] != nil || auths["other.example"]["auth"] != "YTpi" {
		t.Fatalf("after remove: %+v", auths)
	}
	if f3.String("credsStore") != "osxkeychain" || f3.CurrentContext != "desktop-linux" {
		t.Fatalf("lost keys after remove: credsStore=%q currentContext=%q", f3.String("credsStore"), f3.CurrentContext)
	}
}

func TestSaveWritesThroughASymlinkedConfig(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "dotfiles-config.json")
	_ = os.WriteFile(real, []byte(`{"auths":{}}`), 0o600)
	cfg := filepath.Join(dir, "docker")
	_ = os.MkdirAll(cfg, 0o700)
	if err := os.Symlink(real, filepath.Join(cfg, "config.json")); err != nil {
		t.Fatal(err)
	}
	f, _ := Load(cfg)
	f.SetCurrentContext("x")
	if err := f.Save(); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Lstat(filepath.Join(cfg, "config.json")); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the link was replaced by a file")
	}
	if data, _ := os.ReadFile(real); !strings.Contains(string(data), `"currentContext": "x"`) {
		t.Fatalf("%s", data)
	}
}

func TestLoadRefusesABrokenConfig(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "config.json"), []byte("{not json"), 0o600)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "loading config file") {
		t.Fatal(err)
	}
	empty := t.TempDir()
	_ = os.WriteFile(filepath.Join(empty, "config.json"), []byte("\n"), 0o600)
	if f, err := Load(empty); err != nil || f.CurrentContext != "" {
		t.Fatal(err)
	}
}

// The store is docker's layout: contexts/meta/<sha256 of the name>.
func TestStore(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	// docker 29 names this directory for "nope".
	if got := s.MetaDir("nope"); got != filepath.Join(dir, "contexts/meta/ca3704aa0b06f5954c79ee837faa152d84d6b2d42838f0637a15eda8337dbdce") {
		t.Fatal(got)
	}
	c := Context{Name: "micropod", Metadata: map[string]any{"Description": "d"},
		Endpoints: map[string]Endpoint{"docker": {Host: "unix:///m.sock"}}}
	if err := s.Create(c); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(c); err == nil {
		t.Fatal("a name in use")
	}
	got, err := s.Get("micropod")
	if err != nil || got.DockerHost() != "unix:///m.sock" || got.Description() != "d" {
		t.Fatalf("%+v %v", got, err)
	}
	data, _ := os.ReadFile(filepath.Join(s.MetaDir("micropod"), "meta.json"))
	if string(data) != `{"Name":"micropod","Metadata":{"Description":"d"},"Endpoints":{"docker":{"Host":"unix:///m.sock","SkipTLSVerify":false}}}` {
		t.Fatalf("meta.json as docker writes it: %s", data)
	}
	_ = s.Create(Context{Name: "alpha", Endpoints: map[string]Endpoint{"docker": {Host: "unix:///a"}}})
	list, _ := s.List()
	if len(list) != 2 || list[0].Name != "alpha" || list[1].Name != "micropod" {
		t.Fatalf("%+v", list)
	}
	if err := s.Remove("micropod"); err != nil || s.Exists("micropod") {
		t.Fatal(err)
	}
	var nf *NotFoundError
	if _, err := s.Get("micropod"); !errors.As(err, &nf) {
		t.Fatal(err)
	}
	if err := s.Remove("micropod"); err == nil {
		t.Fatal("removing a context that does not exist")
	}
	for name, want := range map[string]string{
		"default":  `"default" is a reserved context name`,
		"bad name": `context name "bad name" is invalid`,
		"x":        `context name "x" is invalid`,
	} {
		if err := ValidateName(name); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
