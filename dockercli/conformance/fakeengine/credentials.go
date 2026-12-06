package fakeengine

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
)

// Credentials is Micropod's API's registry logins in memory, on a registry
// socket and an API socket of its own (served by this one process, as
// Micropod's API serves both): what micropod-docker stores its logins in
// during a test, as docker stores its own in config.json. As the real
// service (Sources/MicropodAPI/RegistryCredentialSocket.swift) it reads a
// login out only with the descriptor of the engine connection it is for
// (SCM_RIGHTS), and only when that connection's listener is an engine it
// trusts: here, one TrustEngine named (the real service checks the
// listener's code signature). Every program may ask (the real service
// admits only Micropod's signed docker command; tests are unsigned, as with
// its debug-build bypass).
type Credentials struct {
	Registry, API string

	dir       string
	listeners []net.Listener

	mu      sync.Mutex
	logins  map[string]map[string]string
	trusted map[string]bool
	// seen are the engine listeners a request carried, and the verdicts.
	seen []string
}

// Seen are the engine listeners requests carried, with the verdicts, since
// the last ResetSeen.
func (c *Credentials) Seen() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.seen...)
}

// ResetSeen forgets what Seen reports.
func (c *Credentials) ResetSeen() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen = nil
}

// StartCredentials serves an empty store.
func StartCredentials() (*Credentials, error) {
	dir, err := os.MkdirTemp("", "mpd-api")
	if err != nil {
		return nil, err
	}
	c, err := StartCredentialsIn(dir)
	if c != nil {
		c.dir = dir
	}
	return c, err
}

// StartCredentialsIn serves an empty store on dir's registry.sock and
// api.sock (a home's .micropod, for a command run as its own process).
func StartCredentialsIn(dir string) (*Credentials, error) {
	c := &Credentials{Registry: filepath.Join(dir, "registry.sock"), API: filepath.Join(dir, "api.sock"),
		logins: map[string]map[string]string{}, trusted: map[string]bool{}}
	for _, path := range []string{c.Registry, c.API} {
		l, err := net.Listen("unix", path)
		if err != nil {
			c.Close()
			return nil, err
		}
		_ = os.Chmod(path, 0o600)
		c.listeners = append(c.listeners, l)
		go c.accept(l.(*net.UnixListener))
	}
	return c, nil
}

// TrustEngine makes the engine listening on path one whose connections a
// login may be read out for.
func (c *Credentials) TrustEngine(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	c.trusted[path] = true
}

// Close stops serving.
func (c *Credentials) Close() {
	for _, l := range c.listeners {
		_ = l.Close()
	}
	if c.dir != "" {
		_ = os.RemoveAll(c.dir)
	}
}

func (c *Credentials) accept(l *net.UnixListener) {
	for {
		conn, err := l.AcceptUnix()
		if err != nil {
			return
		}
		go c.serveConn(conn)
	}
}

// engineOf is the listener path of a connected socket passed with a
// request, and closes it.
func engineOf(oob []byte) (string, bool) {
	msgs, err := syscall.ParseSocketControlMessage(oob)
	if err != nil || len(msgs) == 0 {
		return "", false
	}
	fds, err := syscall.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) == 0 {
		return "", false
	}
	defer func() {
		for _, fd := range fds {
			_ = syscall.Close(fd)
		}
	}()
	sa, err := syscall.Getpeername(fds[0])
	if err != nil {
		return "", true
	}
	if u, ok := sa.(*syscall.SockaddrUnix); ok {
		if resolved, err := filepath.EvalSymlinks(u.Name); err == nil {
			return resolved, true
		}
		return u.Name, true
	}
	return "", true
}

func (c *Credentials) serveConn(conn *net.UnixConn) {
	defer conn.Close()
	buf := make([]byte, 65536)
	oob := make([]byte, syscall.CmsgSpace(4))
	n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		return
	}
	engine, passed := engineOf(oob[:oobn])
	req, err := http.ReadRequest(bufio.NewReader(io.MultiReader(bytes.NewReader(buf[:n]), conn)))
	if err != nil {
		return
	}
	body, _ := io.ReadAll(req.Body)
	status, answer := c.handle(req.Method, req.URL.EscapedPath(), body, engine, passed)
	data, _ := json.Marshal(answer)
	fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
		status, http.StatusText(status), len(data))
	_, _ = conn.Write(data)
}

func (c *Credentials) handle(method, path string, body []byte, engine string, passed bool) (int, any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rest, ok := strings.CutPrefix(path, "/v1/registry/credentials")
	if !ok {
		return 404, map[string]string{"error": "not found"}
	}
	verdict := func() (int, any, bool) {
		if !passed {
			c.seen = append(c.seen, "no engine connection")
			return 403, map[string]string{"error": "a login is read out only with the connection to Micropod's " +
				"engine it is for"}, false
		}
		if !c.trusted[engine] {
			c.seen = append(c.seen, "refused "+engine)
			return 403, map[string]string{"error": "its listener is not Micropod's signed engine (a Cuttlefish " +
				"runner's socket, for one)"}, false
		}
		c.seen = append(c.seen, "trusted "+engine)
		return 0, nil, true
	}
	if rest == "" {
		list := []map[string]string{}
		for server, l := range c.logins {
			list = append(list, map[string]string{"server": server, "username": l["username"]})
		}
		sort.Slice(list, func(a, b int) bool { return list[a]["server"] < list[b]["server"] })
		return 200, map[string]any{"credentials": list}
	}
	if rest == "/engine" && method == http.MethodPost {
		if status, answer, ok := verdict(); !ok {
			return status, answer
		}
		return 200, map[string]string{"engine": "micropod"}
	}
	server, _ := url.PathUnescape(strings.TrimPrefix(rest, "/"))
	switch method {
	case http.MethodGet:
		if status, answer, ok := verdict(); !ok {
			return status, answer
		}
		l, ok := c.logins[server]
		if !ok {
			return 404, map[string]string{"error": "no Micropod login for " + server}
		}
		out := map[string]string{"server": server}
		for k, v := range l {
			out[k] = v
		}
		return 200, out
	case http.MethodPut:
		var l map[string]string
		if json.Unmarshal(body, &l) != nil || (l["password"] == "") == (l["identityToken"] == "") {
			return 400, map[string]string{"error": "registry credentials: give a password or an identityToken"}
		}
		c.logins[server] = l
		return 200, map[string]string{"server": server, "username": l["username"]}
	case http.MethodDelete:
		_, had := c.logins[server]
		delete(c.logins, server)
		return 200, map[string]any{"server": server, "removed": had}
	}
	return 405, map[string]string{"error": "not served"}
}
