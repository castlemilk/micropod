// Package credentials keeps registry logins for Micropod's docker command:
// in Micropod's own store (the login keychain, behind Micropod's signed API
// on its registry socket, ~/.micropod/registry.sock, which serves a secret
// only to Micropod's signed code), never as plaintext
// in ~/.docker/config.json, and with no docker-credential-* helper run.
// What docker's config.json already holds (its "auths" and the
// DOCKER_AUTH_CONFIG environment variable) is read, never written.
package credentials

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// IndexServer is Docker Hub's address as docker names it in config.json
// and in a login's answer.
const IndexServer = "https://index.docker.io/v1/"

// DockerHub is Docker Hub's key in Micropod's store.
const DockerHub = "docker.io"

var (
	hostPattern = regexp.MustCompile(`^(\[[0-9a-f:.]+\]|[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*)(:[0-9]{1,5})?$`)
	hubAliases  = map[string]bool{
		"docker.io": true, "index.docker.io": true, "registry-1.docker.io": true, "registry.hub.docker.com": true,
	}
)

// Key is a registry server's key in Micropod's store: its host (and
// port), lowercased, from a bare host, a host with a path or a URL; Docker
// Hub's names are "docker.io". false when it names no host. Micropod's API
// keys its logins the same way (Sources/MicropodAPI/RegistryCredentials.swift).
func Key(server string) (string, bool) {
	text := strings.ToLower(strings.TrimSpace(server))
	if _, rest, ok := strings.Cut(text, "://"); ok {
		text = rest
	}
	text, _, _ = strings.Cut(text, "/")
	if !hostPattern.MatchString(text) {
		return "", false
	}
	if hubAliases[text] {
		return DockerHub, true
	}
	return text, true
}

// Login is one registry login. Exactly one of Password and IdentityToken is
// set.
type Login struct {
	Server        string `json:"server"`
	Username      string `json:"username"`
	Password      string `json:"password,omitempty"`
	IdentityToken string `json:"identityToken,omitempty"`
}

// SocketEnv names the registry socket, as for Micropod's API server; "off"
// is none.
const SocketEnv = "MICROPOD_REGISTRY_SOCK"

// Socket is Micropod's registry socket: MICROPOD_REGISTRY_SOCK, else
// ~/.micropod/registry.sock; "" when MICROPOD_REGISTRY_SOCK is "off".
func Socket(getenv func(string) string, home string) string {
	switch v := getenv(SocketEnv); {
	case v == "off":
		return ""
	case v != "":
		if rest, ok := strings.CutPrefix(v, "~/"); ok {
			return filepath.Join(home, rest)
		}
		return v
	}
	return filepath.Join(home, ".micropod", "registry.sock")
}

// Store is Micropod's store, through its API.
type Store struct {
	socket string
	http   *http.Client
}

// NewStore is the store behind the API socket socket.
func NewStore(socket string) *Store {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	return &Store{socket: socket, http: &http.Client{
		Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true},
		Timeout:   30 * time.Second,
	}}
}

// UnavailableError is a store that could not be asked: no API socket, an
// API that is not running, or one that cannot use the keychain.
type UnavailableError struct {
	Socket string
	Reason string
}

func (e *UnavailableError) Error() string {
	if e.Socket == "" {
		return "Micropod's registry logins are off (MICROPOD_REGISTRY_SOCK=off)"
	}
	if e.Reason != "" {
		return "Micropod's registry logins are unavailable: " + e.Reason
	}
	return "Micropod's registry logins are unavailable: its API is not serving " + e.Socket +
		" (open Micropod, or start its API, and try again)"
}

func (s *Store) do(ctx context.Context, method, server string, in any, out any) (int, error) {
	if s == nil || s.socket == "" {
		return 0, &UnavailableError{}
	}
	path := "/v1/registry/credentials"
	if server != "" {
		path += "/" + url.PathEscape(server)
	}
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = strings.NewReader(string(data))
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://micropod"+path, body)
	if err != nil {
		return 0, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, &UnavailableError{Socket: s.socket}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusNotFound && !strings.HasPrefix(apiMessage(data), "no Micropod login") {
		// An API from before the store: no such route.
		return resp.StatusCode, &UnavailableError{Socket: s.socket,
			Reason: "this Micropod's API does not keep registry logins (update Micropod)"}
	}
	if resp.StatusCode >= 400 && resp.StatusCode != http.StatusNotFound {
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		msg := e.Error
		if msg == "" {
			msg = e.Message
		}
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		if resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusForbidden {
			return resp.StatusCode, &UnavailableError{Socket: s.socket, Reason: msg}
		}
		return resp.StatusCode, errors.New(msg)
	}
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("Micropod's API answered registry credentials unreadably: %w", err)
		}
	}
	return resp.StatusCode, nil
}

// apiMessage is an API error body's message.
func apiMessage(data []byte) string {
	var e struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(data, &e)
	if e.Error != "" {
		return e.Error
	}
	return e.Message
}

// Has reports whether the store holds a login for the server key, from its
// list (server and username only: no secret is read).
func (s *Store) Has(ctx context.Context, key string) (bool, error) {
	var out struct {
		Credentials []struct {
			Server string `json:"server"`
		} `json:"credentials"`
	}
	if _, err := s.do(ctx, http.MethodGet, "", nil, &out); err != nil {
		return false, err
	}
	for _, c := range out.Credentials {
		if c.Server == key {
			return true, nil
		}
	}
	return false, nil
}

// Get is the login for the server key; nil when there is none.
func (s *Store) Get(ctx context.Context, key string) (*Login, error) {
	var login Login
	status, err := s.do(ctx, http.MethodGet, key, nil, &login)
	if err != nil || status == http.StatusNotFound {
		return nil, err
	}
	return &login, nil
}

// Put stores a login under its server key.
func (s *Store) Put(ctx context.Context, login Login) error {
	body := map[string]string{"username": login.Username}
	if login.IdentityToken != "" {
		body["identityToken"] = login.IdentityToken
	} else {
		body["password"] = login.Password
	}
	_, err := s.do(ctx, http.MethodPut, login.Server, body, nil)
	return err
}

// Erase removes the login for the server key; false when there was none.
func (s *Store) Erase(ctx context.Context, key string) (bool, error) {
	var out struct {
		Removed bool `json:"removed"`
	}
	_, err := s.do(ctx, http.MethodDelete, key, nil, &out)
	return out.Removed, err
}

// AuthConfig is the engine API's registry authentication (X-Registry-Auth
// and POST /auth), in its field names.
type AuthConfig struct {
	Username      string `json:"username,omitempty"`
	Password      string `json:"password,omitempty"`
	Auth          string `json:"auth,omitempty"`
	ServerAddress string `json:"serveraddress,omitempty"`
	IdentityToken string `json:"identitytoken,omitempty"`
	RegistryToken string `json:"registrytoken,omitempty"`
}

// Encode is the X-Registry-Auth header's value, as docker encodes it
// ("e30=", {}, when there is no login).
func (a AuthConfig) Encode() string {
	data, _ := json.Marshal(a)
	return base64.URLEncoding.EncodeToString(data)
}

// Empty reports whether a carries no secret.
func (a AuthConfig) Empty() bool {
	return a.Password == "" && a.Auth == "" && a.IdentityToken == "" && a.RegistryToken == ""
}

// ConfigKey is docker's config.json key for a registry domain: Docker
// Hub's is IndexServer.
func ConfigKey(domain string) string {
	if domain == "docker.io" || domain == "index.docker.io" {
		return IndexServer
	}
	return domain
}

// ConvertToHostname is docker's host of a config.json key.
func ConvertToHostname(maybeURL string) string {
	stripped := maybeURL
	if strings.Contains(stripped, "://") {
		if u, err := url.Parse(stripped); err == nil && u.Hostname() != "" {
			if u.Port() == "" {
				return u.Hostname()
			}
			return net.JoinHostPort(u.Hostname(), u.Port())
		}
		_, stripped, _ = strings.Cut(stripped, "://")
	}
	host, _, _ := strings.Cut(stripped, "/")
	return host
}

// fileAuth is a config.json "auths" entry.
type fileAuth struct {
	Auth          string `json:"auth"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	IdentityToken string `json:"identitytoken"`
	RegistryToken string `json:"registrytoken"`
}

// Docker is what docker's own configuration holds: config.json's auths,
// credsStore and credHelpers, and DOCKER_AUTH_CONFIG (which docker reads
// before them).
type Docker struct {
	Auths       map[string]json.RawMessage `json:"auths"`
	CredsStore  string                     `json:"credsStore"`
	CredHelpers map[string]string          `json:"credHelpers"`
	// Env is DOCKER_AUTH_CONFIG's auths.
	Env map[string]json.RawMessage `json:"-"`
	// EnvErr is why DOCKER_AUTH_CONFIG could not be read.
	EnvErr error `json:"-"`
}

// ParseEnv reads DOCKER_AUTH_CONFIG ({"auths": {...}}, each with "auth").
func (d *Docker) ParseEnv(value string) {
	if value == "" {
		return
	}
	var env struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	dec := json.NewDecoder(strings.NewReader(value))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil && !errors.Is(err, io.EOF) {
		d.EnvErr = err
		return
	}
	d.Env = env.Auths
}

// Helper is the credential helper docker's configuration names for the
// config key ("" for none): credHelpers', else credsStore.
func (d *Docker) Helper(key string) string {
	if h, ok := d.CredHelpers[key]; ok {
		return h
	}
	return d.CredsStore
}

// Lookup is docker's own login for the config key: DOCKER_AUTH_CONFIG's,
// else config.json's auths entry (by key, else by a key whose host is
// key, as docker's file store looks). A helper's logins are not read: the
// docker command runs none.
func (d *Docker) Lookup(key string) (AuthConfig, bool) {
	for _, auths := range []map[string]json.RawMessage{d.Env, d.Auths} {
		if a, ok := LookupIn(auths, key); ok {
			return a, true
		}
	}
	return AuthConfig{}, false
}

// LookupIn is the login auths (config.json's "auths" or
// DOCKER_AUTH_CONFIG's) holds for the config key: by key, else by a key
// whose host is key, as docker's file store looks.
func LookupIn(auths map[string]json.RawMessage, key string) (AuthConfig, bool) {
	raw, ok := auths[key]
	addr := key
	if !ok {
		for k, v := range auths {
			if ConvertToHostname(k) == key {
				raw, addr, ok = v, k, true
				break
			}
		}
	}
	if !ok {
		return AuthConfig{}, false
	}
	var f fileAuth
	if json.Unmarshal(raw, &f) != nil {
		return AuthConfig{}, false
	}
	a := AuthConfig{Username: f.Username, Password: f.Password, ServerAddress: addr,
		IdentityToken: f.IdentityToken, RegistryToken: f.RegistryToken}
	if f.Auth != "" {
		decoded, err := base64.StdEncoding.DecodeString(f.Auth)
		user, password, found := strings.Cut(string(decoded), ":")
		if err != nil || !found || user == "" {
			return AuthConfig{}, false
		}
		a.Username, a.Password = user, strings.Trim(password, "\x00")
	}
	if a.Empty() && a.Username == "" {
		return AuthConfig{}, false
	}
	return a, true
}
