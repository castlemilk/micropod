package fakeengine

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Credentials is Micropod's API's registry logins
// (/v1/registry/credentials, Sources/MicropodAPI/RegistryCredentials.swift)
// in memory, on a unix socket of its own: what micropod-docker stores its
// logins in during a case, as docker stores its own in config.json.
type Credentials struct {
	Socket string

	dir      string
	listener net.Listener
	srv      *http.Server

	mu     sync.Mutex
	logins map[string]map[string]string
}

// StartCredentials serves an empty store.
func StartCredentials() (*Credentials, error) {
	dir, err := os.MkdirTemp("", "mpd-api")
	if err != nil {
		return nil, err
	}
	c := &Credentials{dir: dir, Socket: filepath.Join(dir, "api.sock"), logins: map[string]map[string]string{}}
	l, err := net.Listen("unix", c.Socket)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	c.listener = l
	c.srv = &http.Server{Handler: http.HandlerFunc(c.serve)}
	go func() { _ = c.srv.Serve(l) }()
	return c, nil
}

// Close stops serving.
func (c *Credentials) Close() {
	_ = c.srv.Close()
	_ = os.RemoveAll(c.dir)
}

func (c *Credentials) serve(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/v1/registry/credentials")
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	if rest == "" {
		list := []map[string]string{}
		for server, l := range c.logins {
			list = append(list, map[string]string{"server": server, "username": l["username"]})
		}
		sort.Slice(list, func(a, b int) bool { return list[a]["server"] < list[b]["server"] })
		writeJSON(w, 200, map[string]any{"credentials": list})
		return
	}
	server, _ := url.PathUnescape(strings.TrimPrefix(rest, "/"))
	switch r.Method {
	case http.MethodGet:
		l, ok := c.logins[server]
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "no Micropod login for " + server})
			return
		}
		out := map[string]string{"server": server}
		for k, v := range l {
			out[k] = v
		}
		writeJSON(w, 200, out)
	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		var l map[string]string
		if json.Unmarshal(body, &l) != nil || (l["password"] == "") == (l["identityToken"] == "") {
			writeJSON(w, 400, map[string]string{"error": "registry credentials: give a password or an identityToken"})
			return
		}
		c.logins[server] = l
		writeJSON(w, 200, map[string]string{"server": server, "username": l["username"]})
	case http.MethodDelete:
		_, had := c.logins[server]
		delete(c.logins, server)
		writeJSON(w, 200, map[string]any{"server": server, "removed": had})
	default:
		writeJSON(w, 405, map[string]string{"error": "not served"})
	}
}
