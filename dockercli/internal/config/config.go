// Package config reads and writes the docker client's own files, in the
// format and places the docker CLI uses (DOCKER_CONFIG, else ~/.docker):
// config.json and the context store. Every key this program does not
// manage is kept as it was.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// EnvConfig names the configuration directory, as for docker.
const EnvConfig = "DOCKER_CONFIG"

// Dir is the configuration directory: flag (--config), else
// DOCKER_CONFIG, else ~/.docker.
func Dir(flag string, getenv func(string) string) string {
	if flag != "" {
		return flag
	}
	if dir := getenv(EnvConfig); dir != "" {
		return dir
	}
	home := getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, ".docker")
}

// File is config.json, every key kept.
type File struct {
	path string
	raw  map[string]json.RawMessage
	// CurrentContext is "currentContext"; "" when absent.
	CurrentContext string
}

// Load reads <dir>/config.json; a missing file is an empty configuration.
func Load(dir string) (*File, error) {
	f := &File{path: filepath.Join(dir, "config.json"), raw: map[string]json.RawMessage{}}
	data, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return f, nil
	}
	if err := json.Unmarshal(data, &f.raw); err != nil {
		return nil, fmt.Errorf("loading config file: %s: %w", f.path, err)
	}
	if v, ok := f.raw["currentContext"]; ok {
		_ = json.Unmarshal(v, &f.CurrentContext)
	}
	return f, nil
}

// Path is the file's path.
func (f *File) Path() string { return f.path }

// String is a string key's value ("psFormat", "detachKeys"); "" when
// absent or not a string.
func (f *File) String(key string) string {
	var s string
	if v, ok := f.raw[key]; ok {
		_ = json.Unmarshal(v, &s)
	}
	return s
}

// Decode decodes a key's value into v; false when absent or not v's shape.
func (f *File) Decode(key string, v any) bool {
	raw, ok := f.raw[key]
	return ok && json.Unmarshal(raw, v) == nil
}

// Strings is a string list key's value ("pruneFilters").
func (f *File) Strings(key string) []string {
	var s []string
	if v, ok := f.raw[key]; ok {
		_ = json.Unmarshal(v, &s)
	}
	return s
}

// SetCurrentContext records name as the current context; "default" (or "")
// removes the key, as docker does.
func (f *File) SetCurrentContext(name string) {
	if name == "" || name == "default" {
		delete(f.raw, "currentContext")
		f.CurrentContext = ""
		return
	}
	v, _ := json.Marshal(name)
	f.raw["currentContext"] = v
	f.CurrentContext = name
}

// SetAuth records entry under "auths"[server], keeping every other key in
// config.json unchanged.
func (f *File) SetAuth(server string, entry any) error {
	auths := map[string]json.RawMessage{}
	if v, ok := f.raw["auths"]; ok {
		_ = json.Unmarshal(v, &auths)
	}
	if auths == nil {
		auths = map[string]json.RawMessage{}
	}
	encoded, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	auths[server] = encoded
	raw, err := json.Marshal(auths)
	if err != nil {
		return err
	}
	f.raw["auths"] = raw
	return nil
}

// RemoveAuth deletes every key in "auths" for which match returns true,
// keeping every other key in config.json unchanged. Reports whether any
// key was removed.
func (f *File) RemoveAuth(match func(string) bool) bool {
	v, ok := f.raw["auths"]
	if !ok {
		return false
	}
	auths := map[string]json.RawMessage{}
	if json.Unmarshal(v, &auths) != nil || len(auths) == 0 {
		return false
	}
	removed := false
	for k := range auths {
		if match(k) {
			delete(auths, k)
			removed = true
		}
	}
	if !removed {
		return false
	}
	if raw, err := json.Marshal(auths); err == nil {
		f.raw["auths"] = raw
	}
	return true
}

// Save writes the file atomically with mode 0600, tab-indented as docker
// writes it. A config.json that is a symlink is written through.
func (f *File) Save() error {
	data, err := json.MarshalIndent(f.raw, "", "\t")
	if err != nil {
		return err
	}
	path := f.path
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config.json.*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
