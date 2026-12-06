// Package credentials keeps registry logins for Micropod's docker command:
// in Micropod's own store (the login keychain, behind Micropod's signed API
// on its registry socket, ~/.micropod/registry.sock, which serves a secret
// only to Micropod's signed code), never as plaintext
// in ~/.docker/config.json, and with no docker-credential-* helper run.
// What docker's config.json already holds (its "auths" and the
// DOCKER_AUTH_CONFIG environment variable) is read, never written.
package credentials

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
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

// Sockets are Micropod's registry socket and the owner's API socket. Their
// places are fixed (~/.micropod/registry.sock, ~/.micropod/api.sock): no
// environment variable moves them, so no environment can point
// micropod-docker's logins at another server. Tests set TestSockets.
type Sockets struct{ Registry, API string }

// TestSockets, when set, replaces the fixed places (tests only: the
// conformance suite and unit tests run the command in-process).
var TestSockets *Sockets

// Socket is Micropod's registry socket.
func Socket(home string) Sockets {
	if TestSockets != nil {
		return *TestSockets
	}
	return Sockets{Registry: filepath.Join(home, ".micropod", "registry.sock"),
		API: filepath.Join(home, ".micropod", "api.sock")}
}

// Store is Micropod's store, through its registry socket.
type Store struct {
	sockets Sockets
}

// NewStore is the store behind sockets.
func NewStore(sockets Sockets) *Store { return &Store{sockets: sockets} }

// UnavailableError is a store that could not be asked: no API socket, an
// API that is not running, or one that cannot use the keychain.
type UnavailableError struct {
	Socket string
	Reason string
}

func (e *UnavailableError) Error() string {
	if e.Reason != "" {
		return "Micropod's registry logins are unavailable: " + e.Reason
	}
	return "Micropod's registry logins are unavailable: its API is not serving " + e.Socket +
		" (open Micropod, or start its API, and try again)"
}

// RefusedError is the store refusing a request on identity: this program's
// (it is not Micropod's signed docker command) or the engine's (the
// connection it would send a login on is not Micropod's signed engine).
type RefusedError struct{ Reason string }

func (e *RefusedError) Error() string { return e.Reason }

// do sends one request on a connection of its own to the registry socket,
// with engine's descriptor attached (SCM_RIGHTS) when engine is not nil:
// the service reads that connection's listener's code identity.
func (s *Store) do(ctx context.Context, method, server string, in any, out any, engine *net.UnixConn) (int, error) {
	path := "/v1/registry/credentials"
	if server != "" {
		path += "/" + url.PathEscape(server)
	}
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return 0, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://micropod"+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Close = true
	var raw bytes.Buffer
	if err := req.Write(&raw); err != nil {
		return 0, err
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", s.sockets.Registry)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, &UnavailableError{Socket: s.sockets.Registry}
	}
	conn := c.(*net.UnixConn)
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	}
	if err := sendWith(conn, raw.Bytes(), engine); err != nil {
		return 0, &UnavailableError{Socket: s.sockets.Registry}
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		return 0, &UnavailableError{Socket: s.sockets.Registry}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusNotFound && !strings.HasPrefix(apiMessage(data), "no Micropod login") {
		// An API from before the store: no such route.
		return resp.StatusCode, &UnavailableError{Socket: s.sockets.Registry,
			Reason: "this Micropod's API does not keep registry logins (update Micropod)"}
	}
	if resp.StatusCode >= 400 && resp.StatusCode != http.StatusNotFound {
		msg := apiMessage(data)
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		switch resp.StatusCode {
		case http.StatusForbidden:
			return resp.StatusCode, &RefusedError{Reason: msg}
		case http.StatusServiceUnavailable:
			return resp.StatusCode, &UnavailableError{Socket: s.sockets.Registry, Reason: msg}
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

// peerPID is the pid of the process that accepts connections on a unix
// socket (LOCAL_PEERPID).
func peerPID(path string) (int, error) {
	c, err := net.Dial("unix", path)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	raw, err := c.(*net.UnixConn).SyscallConn()
	if err != nil {
		return 0, err
	}
	var pid int
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		pid, sockErr = unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	}); err != nil {
		return 0, err
	}
	return pid, sockErr
}

// checkServer is what a program without code-signing checks can know of
// the registry socket before it hands it a password: a socket of this
// user's, mode 0600, served by the same process that serves the owner's
// API socket (Micropod's API). A process of the user's own could still
// stand in for both; see docs/docker-cli.md, "Registry logins".
func (s *Store) checkServer() error {
	var st syscall.Stat_t
	if err := syscall.Stat(s.sockets.Registry, &st); err != nil {
		return &UnavailableError{Socket: s.sockets.Registry}
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFSOCK || int(st.Uid) != os.Getuid() || st.Mode&0o077 != 0 {
		return &RefusedError{Reason: s.sockets.Registry + " is not Micropod's: not a socket of this user's with mode 0600"}
	}
	registry, err := peerPID(s.sockets.Registry)
	if err != nil {
		return &UnavailableError{Socket: s.sockets.Registry}
	}
	api, err := peerPID(s.sockets.API)
	if err != nil || api != registry {
		return &RefusedError{Reason: s.sockets.Registry + " is not served by Micropod's API (the process serving " +
			s.sockets.API + ")"}
	}
	return nil
}

// sendWith writes request to conn, with engine's descriptor (SCM_RIGHTS)
// when engine is not nil. The descriptor is engine's own, sent while engine
// holds it open: a copy (engine.File) shares its file status flags, and
// taking the copy's number (Fd) turns them blocking, so a read already
// waiting on engine (a build's session) would outlive engine.Close until
// the engine next wrote.
func sendWith(conn *net.UnixConn, request []byte, engine *net.UnixConn) error {
	if engine == nil {
		_, _, err := conn.WriteMsgUnix(request, nil, nil)
		return err
	}
	rc, err := engine.SyscallConn()
	if err != nil {
		return err
	}
	var werr error
	if err := rc.Control(func(fd uintptr) {
		_, _, werr = conn.WriteMsgUnix(request, syscall.UnixRights(int(fd)), nil)
	}); err != nil {
		return err
	}
	return werr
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
	if _, err := s.do(ctx, http.MethodGet, "", nil, &out, nil); err != nil {
		return false, err
	}
	for _, c := range out.Credentials {
		if c.Server == key {
			return true, nil
		}
	}
	return false, nil
}

// GetFor is the login for the server key, to be sent on engine: the service
// reads it out only to Micropod's signed docker command, and only for a
// connection whose listener is Micropod's signed engine (a *RefusedError
// otherwise). nil when there is none.
func (s *Store) GetFor(ctx context.Context, key string, engine *net.UnixConn) (*Login, error) {
	var login Login
	status, err := s.do(ctx, http.MethodGet, key, nil, &login, engine)
	if err != nil || status == http.StatusNotFound {
		return nil, err
	}
	return &login, nil
}

// VerifyEngine asks the service whether engine's listener is Micropod's
// signed engine, before a password is sent on it (`login`'s POST /auth).
func (s *Store) VerifyEngine(ctx context.Context, engine *net.UnixConn) error {
	_, err := s.do(ctx, http.MethodPost, "engine", nil, nil, engine)
	return err
}

// Put stores a login under its server key, once the registry socket shows
// it is Micropod's API's (checkServer).
func (s *Store) Put(ctx context.Context, login Login) error {
	if err := s.checkServer(); err != nil {
		return err
	}
	body := map[string]string{"username": login.Username}
	if login.IdentityToken != "" {
		body["identityToken"] = login.IdentityToken
	} else {
		body["password"] = login.Password
	}
	_, err := s.do(ctx, http.MethodPut, login.Server, body, nil, nil)
	return err
}

// Erase removes the login for the server key; false when there was none.
func (s *Store) Erase(ctx context.Context, key string) (bool, error) {
	var out struct {
		Removed bool `json:"removed"`
	}
	_, err := s.do(ctx, http.MethodDelete, key, nil, &out, nil)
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
