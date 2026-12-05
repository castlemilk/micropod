package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
)

// DefaultContext is the context docker builds from DOCKER_HOST and -H.
const DefaultContext = "default"

// DefaultDescription is the default context's description.
const DefaultDescription = "Current DOCKER_HOST based configuration"

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.+-]+$`)

// Endpoint is a context's docker endpoint.
type Endpoint struct {
	Host          string `json:"Host,omitempty"`
	SkipTLSVerify bool   `json:"SkipTLSVerify"`
}

// Context is one context's meta.json.
type Context struct {
	Name      string              `json:"Name"`
	Metadata  map[string]any      `json:"Metadata"`
	Endpoints map[string]Endpoint `json:"Endpoints"`
}

// Description is Metadata.Description.
func (c Context) Description() string {
	if d, ok := c.Metadata["Description"].(string); ok {
		return d
	}
	return ""
}

// DockerHost is Endpoints.docker.Host.
func (c Context) DockerHost() string { return c.Endpoints["docker"].Host }

// Store is the context store under a configuration directory.
type Store struct{ dir string }

// NewStore is the store in configuration directory dir.
func NewStore(dir string) *Store { return &Store{dir: dir} }

func digest(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}

// MetaDir is contexts/meta/<sha256 of name>.
func (s *Store) MetaDir(name string) string {
	return filepath.Join(s.dir, "contexts", "meta", digest(name))
}

// TLSDir is contexts/tls/<sha256 of name>.
func (s *Store) TLSDir(name string) string {
	return filepath.Join(s.dir, "contexts", "tls", digest(name))
}

// NotFoundError is docker's "context not found".
type NotFoundError struct {
	Name string
	Err  error
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("context %q: context not found: %v", e.Name, e.Err)
}

// Get reads a named context (not "default", which no file holds).
func (s *Store) Get(name string) (Context, error) {
	path := filepath.Join(s.MetaDir(name), "meta.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Context{}, &NotFoundError{Name: name, Err: err}
		}
		return Context{}, err
	}
	var c Context
	if err := json.Unmarshal(data, &c); err != nil {
		return Context{}, fmt.Errorf("context %q: parsing %s: %w", name, path, err)
	}
	return c, nil
}

// Exists reports whether a named context has a file.
func (s *Store) Exists(name string) bool {
	_, err := os.Stat(filepath.Join(s.MetaDir(name), "meta.json"))
	return err == nil
}

// List returns every stored context, sorted by name.
func (s *Store) List() ([]Context, error) {
	root := filepath.Join(s.dir, "contexts", "meta")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Context
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, e.Name(), "meta.json"))
		if err != nil {
			continue
		}
		var c Context
		if json.Unmarshal(data, &c) != nil || c.Name == "" {
			continue
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ValidateName is docker's check of a new context's name.
func ValidateName(name string) error {
	if name == DefaultContext {
		return fmt.Errorf("%q is a reserved context name", name)
	}
	if !validName.MatchString(name) {
		return fmt.Errorf("context name %q is invalid, names are validated against regexp %q", name, validName.String())
	}
	return nil
}

// Create writes a new context; it refuses a name in use.
func (s *Store) Create(c Context) error {
	if err := ValidateName(c.Name); err != nil {
		return err
	}
	if s.Exists(c.Name) {
		return fmt.Errorf("context %q already exists", c.Name)
	}
	if c.Metadata == nil {
		c.Metadata = map[string]any{}
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	dir := s.MetaDir(c.Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".meta.json.*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, "meta.json"))
}

// TLSFiles is a context's TLS material, as `docker context inspect` shows
// it: endpoint name → the file names under contexts/tls/<sha256>/<endpoint>.
func (s *Store) TLSFiles(name string) map[string][]string {
	out := map[string][]string{}
	endpoints, err := os.ReadDir(s.TLSDir(name))
	if err != nil {
		return out
	}
	for _, ep := range endpoints {
		if !ep.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(s.TLSDir(name), ep.Name()))
		if err != nil {
			continue
		}
		var names []string
		for _, f := range files {
			if !f.IsDir() {
				names = append(names, f.Name())
			}
		}
		if len(names) > 0 {
			sort.Strings(names)
			out[ep.Name()] = names
		}
	}
	return out
}

// Remove deletes a context's metadata and TLS material.
func (s *Store) Remove(name string) error {
	if !s.Exists(name) {
		return fmt.Errorf("context %q does not exist", name)
	}
	if err := os.RemoveAll(s.MetaDir(name)); err != nil {
		return err
	}
	return os.RemoveAll(s.TLSDir(name))
}
