// Package engine is the docker command's Engine API client: HTTP over a
// unix socket or TCP, the API version negotiated from /_ping, and errors in
// the docker CLI's words.
//
// Locking: Client.mu guards only the negotiated version. It is never held
// across I/O: a slow or hung engine blocks the request that waits for it,
// never another goroutine that only reads what was negotiated.
package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/castlemilk/micropod/dockercli/internal/buildinfo"
)

// IdentityHeader is the header a Micropod engine (and a proxy in front of
// one, such as Cuttlefish's per-runner socket) sends on /_ping.
const IdentityHeader = "Micropod-Engine"

// Timeouts the client applies itself; streaming requests get none.
const (
	// PingTimeout bounds identification and negotiation.
	PingTimeout = 3 * time.Second
	// VersionTimeout bounds GET /version for `docker version`.
	VersionTimeout = 5 * time.Second
	// DialTimeout bounds connecting to the socket.
	DialTimeout = 5 * time.Second
)

// Client talks to one engine endpoint.
type Client struct {
	host        string
	scheme      string // "http"
	addr        string // the URL host for requests
	http        *http.Client
	dial        func(ctx context.Context) (net.Conn, error)
	userAgent   string
	traceParent string
	// fixed is DOCKER_API_VERSION: no negotiation when set.
	fixed string

	mu         sync.Mutex
	version    string
	negotiated bool
}

// Options configure a Client.
type Options struct {
	// APIVersion pins the version (DOCKER_API_VERSION); "" negotiates.
	APIVersion string
}

// New returns a client for a docker host URL: unix:///path or
// tcp://host:port (no TLS yet).
func New(host string, opts Options) (*Client, error) {
	u, err := url.Parse(host)
	if err != nil || u.Scheme == "" {
		return nil, fmt.Errorf("unable to parse docker host `%s`", host)
	}
	transport := &http.Transport{DisableCompression: true, MaxIdleConns: 4, IdleConnTimeout: 30 * time.Second}
	c := &Client{host: host, scheme: "http", userAgent: userAgent(), traceParent: customTraceParent(os.Getenv("DOCKER_CUSTOM_HEADERS")), fixed: strings.TrimPrefix(opts.APIVersion, "v")}
	switch u.Scheme {
	case "unix":
		path := u.Path
		if path == "" {
			path = u.Opaque
		}
		if path == "" {
			return nil, fmt.Errorf("unable to parse docker host `%s`", host)
		}
		c.dial = func(ctx context.Context) (net.Conn, error) {
			d := net.Dialer{Timeout: DialTimeout}
			return d.DialContext(ctx, "unix", path)
		}
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) { return c.dial(ctx) }
		c.addr = "api.moby.localhost"
	case "tcp", "http":
		if u.Host == "" {
			return nil, fmt.Errorf("unable to parse docker host `%s`", host)
		}
		d := net.Dialer{Timeout: DialTimeout}
		transport.DialContext = d.DialContext
		addr := u.Host
		c.dial = func(ctx context.Context) (net.Conn, error) { return d.DialContext(ctx, "tcp", addr) }
		c.addr = u.Host
	default:
		return nil, &UnsupportedError{What: fmt.Sprintf("the %s:// docker host scheme", u.Scheme)}
	}
	c.http = &http.Client{Transport: transport}
	if c.fixed != "" {
		if !validVersion(c.fixed) {
			return nil, fmt.Errorf("invalid DOCKER_API_VERSION %q", opts.APIVersion)
		}
		c.version, c.negotiated = c.fixed, true
	}
	return c, nil
}

var traceParentV0 = regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$`)

// Read only W3C trace context from Docker's custom header setting. Arbitrary
// headers are not part of this client contract.
func customTraceParent(value string) string {
	fields, err := csv.NewReader(strings.NewReader(value)).Read()
	if err != nil || strings.ContainsAny(value, "\r\n") {
		return ""
	}
	for _, field := range fields {
		key, parent, _ := strings.Cut(field, "=")
		if strings.EqualFold(strings.TrimSpace(key), "traceparent") && traceParentV0.MatchString(parent) &&
			parent[3:35] != "00000000000000000000000000000000" && parent[36:52] != "0000000000000000" {
			return parent
		}
	}
	return ""
}

func userAgent() string {
	return "Docker-Client/" + buildinfo.ClientVersion() + " (Micropod)"
}

// Host is the docker host URL.
func (c *Client) Host() string { return c.host }

// Ping is what GET /_ping says.
type Ping struct {
	APIVersion     string
	OSType         string
	BuilderVersion string
	// Micropod is the identity header's value; "" when absent.
	Micropod string
}

// Ping asks /_ping as docker's client does: HEAD, then GET when HEAD fails
// or answers anything but 200 (a HEAD answer has no body to explain an
// error). It never takes the lock.
func (c *Client) Ping(ctx context.Context) (Ping, error) {
	resp, err := c.do(ctx, http.MethodHead, "/_ping", nil, nil, nil)
	if err == nil && resp.StatusCode != http.StatusOK {
		resp.Body.Close()
	}
	if err != nil || resp.StatusCode != http.StatusOK {
		resp, err = c.do(ctx, http.MethodGet, "/_ping", nil, nil, nil)
	}
	if err != nil {
		return Ping{}, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	p := Ping{
		APIVersion:     resp.Header.Get("Api-Version"),
		OSType:         resp.Header.Get("Ostype"),
		BuilderVersion: resp.Header.Get("Builder-Version"),
		Micropod:       resp.Header.Get(IdentityHeader),
	}
	if resp.StatusCode >= 400 {
		return p, &APIError{Status: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
	}
	return p, nil
}

// Seed negotiates from a ping already made (the identity check's), so
// the command does not ping again.
func (c *Client) Seed(p Ping) {
	v := negotiate(p.APIVersion)
	c.mu.Lock()
	if !c.negotiated {
		c.version, c.negotiated = v, true
	}
	c.mu.Unlock()
}

// Negotiated is the version once negotiated, without I/O.
func (c *Client) Negotiated() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.version, c.negotiated
}

// APIVersion is the version requests use: DOCKER_API_VERSION, else the
// lower of this client's maximum and the engine's. It pings at most once
// per call while not yet negotiated, outside the lock. A ping the engine
// answers with an error status (a socket proxy that denies /_ping) fails
// nothing, as with docker's client: the version is what its answer named,
// else this client's maximum. Only an engine that cannot be reached fails.
func (c *Client) APIVersion(ctx context.Context) (string, error) {
	if v, ok := c.Negotiated(); ok {
		return v, nil
	}
	pctx, cancel := context.WithTimeout(ctx, PingTimeout)
	defer cancel()
	p, err := c.Ping(pctx)
	if err != nil && !pingRefused(err) {
		return "", err
	}
	c.Seed(p)
	v, _ := c.Negotiated()
	return v, nil
}

// pingRefused is a ping the engine answered with an error status.
func pingRefused(err error) bool {
	var api *APIError
	return errors.As(err, &api)
}

// negotiate picks the version for an engine that announces server: the
// lower of the two, and this client's maximum for an engine that announces
// none or one that is not a version, as docker's client picks.
func negotiate(server string) string {
	server = strings.TrimPrefix(server, "v")
	if server == "" || !validVersion(server) {
		return buildinfo.MaxAPIVersion
	}
	if Less(server, buildinfo.MaxAPIVersion) {
		return server
	}
	return buildinfo.MaxAPIVersion
}

func validVersion(v string) bool {
	major, minor, ok := strings.Cut(v, ".")
	if !ok {
		return false
	}
	_, e1 := strconv.Atoi(major)
	_, e2 := strconv.Atoi(minor)
	return e1 == nil && e2 == nil
}

// Less compares "1.44" < "1.47" numerically.
func Less(a, b string) bool {
	am, an, _ := strings.Cut(a, ".")
	bm, bn, _ := strings.Cut(b, ".")
	ai, _ := strconv.Atoi(am)
	bi, _ := strconv.Atoi(bm)
	if ai != bi {
		return ai < bi
	}
	aj, _ := strconv.Atoi(an)
	bj, _ := strconv.Atoi(bn)
	return aj < bj
}

// Get sends GET /v<version><path>; a status of 400 or more is an
// *APIError.
func (c *Client) Get(ctx context.Context, path string, query url.Values) (*http.Response, error) {
	v, err := c.APIVersion(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, http.MethodGet, "/v"+v+path, query, nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		return nil, readAPIError(resp)
	}
	return resp, nil
}

// Request sends a versioned request; a status of 400 or more is an
// *APIError. The caller closes the response body.
func (c *Client) Request(ctx context.Context, method, path string, query url.Values, body io.Reader,
	header http.Header) (*http.Response, error) {
	v, err := c.APIVersion(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, method, "/v"+v+path, query, body, header)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		return nil, readAPIError(resp)
	}
	return resp, nil
}

// JSON sends in (when not nil) as a JSON body and decodes the answer into
// out (when not nil).
func (c *Client) JSON(ctx context.Context, method, path string, query url.Values, in, out any) error {
	var body io.Reader
	header := http.Header{}
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
		header.Set("Content-Type", "application/json")
	}
	resp, err := c.Request(ctx, method, path, query, body, header)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if raw, ok := out.(*json.RawMessage); ok {
		*raw = append((*raw)[:0], bytes.TrimSpace(data)...)
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("error reading the engine's answer to %s %s: %w", method, path, err)
	}
	return nil
}

// Hijack sends a request that upgrades the connection to a raw stream
// (attach, exec start) and returns the connection and a reader of what
// the engine sends; the caller closes the connection.
func (c *Client) Hijack(ctx context.Context, method, path string, query url.Values, in any) (net.Conn,
	*bufio.Reader, error) {
	v, err := c.APIVersion(ctx)
	if err != nil {
		return nil, nil, err
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, nil, c.connectError(ctx, err)
	}
	u := url.URL{Scheme: c.scheme, Host: c.addr, Path: "/v" + v + path}
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	var body []byte
	if in != nil {
		if body, err = json.Marshal(in); err != nil {
			conn.Close()
			return nil, nil, err
		}
	}
	req, err := http.NewRequest(method, u.String(), bytes.NewReader(body))
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, nil, c.connectError(ctx, err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, nil, c.connectError(ctx, err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		defer conn.Close()
		return nil, nil, readAPIError(resp)
	}
	return conn, br, nil
}

// GetJSON decodes GET <path> into out.
func (c *Client) GetJSON(ctx context.Context, path string, query url.Values, out any) error {
	resp, err := c.Get(ctx, path, query)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("error reading the engine's answer to GET %s: %w", path, err)
	}
	return nil
}

// GetRaw returns the body of GET <path>.
func (c *Client) GetRaw(ctx context.Context, path string, query url.Values) ([]byte, error) {
	resp, err := c.Get(ctx, path, query)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body io.Reader,
	header http.Header) (*http.Response, error) {
	u := url.URL{Scheme: c.scheme, Host: c.addr, Path: path}
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if method == http.MethodPost && c.traceParent != "" && req.Header.Get("Traceparent") == "" {
		req.Header.Set("Traceparent", c.traceParent)
	}
	req.Header.Set("User-Agent", c.userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, c.connectError(ctx, err)
	}
	return resp, nil
}

// connectError turns a transport failure into docker's message.
func (c *Client) connectError(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	return &ConnectError{Host: c.host, Err: err}
}

// ConnectError is docker's message for an engine it cannot reach: a
// socket that does not exist is named with the dial error, anything else
// is "Cannot connect to the Docker daemon".
type ConnectError struct {
	Host string
	Err  error
}

func (e *ConnectError) Error() string {
	var op *net.OpError
	if errors.Is(e.Err, os.ErrNotExist) && errors.As(e.Err, &op) {
		return fmt.Sprintf("failed to connect to the docker API at %s; check if the path is correct and if the "+
			"daemon is running: %v", e.Host, op)
	}
	return fmt.Sprintf("Cannot connect to the Docker daemon at %s. Is the docker daemon running?", e.Host)
}

func (e *ConnectError) Unwrap() error { return e.Err }

// APIError is an engine's error answer.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return "Error response from daemon: " + e.Message }

func readAPIError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var m struct {
		Message string `json:"message"`
	}
	msg := strings.TrimSpace(string(data))
	if json.Unmarshal(data, &m) == nil && m.Message != "" {
		msg = m.Message
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return &APIError{Status: resp.StatusCode, Message: msg}
}

// UnsupportedError is a feature this command does not serve yet.
type UnsupportedError struct{ What string }

func (e *UnsupportedError) Error() string {
	return "micropod docker: " + e.What + " is not supported yet"
}

// Identity says whether an endpoint is a Micropod engine.
type Identity struct {
	Ping     Ping
	Micropod bool
}

// Identify pings the endpoint and decides whether it is a Micropod engine:
// the identity header on /_ping, which every Micropod engine since the
// first docker command (0.15) sends, and Cuttlefish's runner sockets pass
// on. The ping is the one docker's client makes to negotiate, so an engine
// that is not Micropod's is asked nothing docker would not ask it (a
// test's fixture that answers only what docker asks keeps working). It
// decides only what the command says about the endpoint: a stored registry
// login is released by Micropod's service, which verifies the socket's
// listener itself (cli/registry.go). Bounded by PingTimeout.
func (c *Client) Identify(ctx context.Context) (Identity, error) {
	ctx, cancel := context.WithTimeout(ctx, PingTimeout)
	defer cancel()
	p, err := c.Ping(ctx)
	if err != nil && !pingRefused(err) {
		return Identity{}, err
	}
	c.Seed(p)
	return Identity{Ping: p, Micropod: p.Micropod != ""}, nil
}

// DialUnix is a new connection to a unix socket engine; nil, nil for an
// engine reached another way. A request that carries a registry login is
// sent on such a connection once Micropod's service has verified its
// listener (RequestOn), never on one the pool may open later.
func (c *Client) DialUnix(ctx context.Context) (*net.UnixConn, error) {
	if !strings.HasPrefix(c.host, "unix://") {
		return nil, nil
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, c.connectError(ctx, err)
	}
	unix, ok := conn.(*net.UnixConn)
	if !ok {
		conn.Close()
		return nil, nil
	}
	return unix, nil
}

// RequestOn is Request on conn alone: that connection, and no other, carries
// it (and is closed with the response's body). A status of 400 or more is an
// *APIError.
func (c *Client) RequestOn(ctx context.Context, conn net.Conn, method, path string, query url.Values,
	body io.Reader, header http.Header) (*http.Response, error) {
	v, err := c.APIVersion(ctx)
	if err != nil {
		conn.Close()
		return nil, err
	}
	used := false
	var mu sync.Mutex
	transport := &http.Transport{
		DisableCompression: true,
		DisableKeepAlives:  true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			mu.Lock()
			defer mu.Unlock()
			if used {
				return nil, errors.New("the verified connection was already used")
			}
			used = true
			return conn, nil
		},
	}
	u := url.URL{Scheme: c.scheme, Host: c.addr, Path: "/v" + v + path}
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		conn.Close()
		return nil, err
	}
	for k, vs := range header {
		for _, val := range vs {
			req.Header.Add(k, val)
		}
	}
	req.Header.Set("User-Agent", c.userAgent)
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		conn.Close()
		return nil, c.connectError(ctx, err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		return nil, readAPIError(resp)
	}
	return resp, nil
}

// DialHijack upgrades a POST to path (unversioned, as buildx asks /grpc
// and /session) to proto, with meta as headers, and returns the raw
// connection; unix is the socket underneath (nil on tcp://), whose
// listener Micropod's service can verify.
func (c *Client) DialHijack(ctx context.Context, path, proto string, meta map[string][]string) (net.Conn,
	*net.UnixConn, error) {
	v, err := c.APIVersion(ctx)
	if err != nil {
		return nil, nil, err
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, nil, c.connectError(ctx, err)
	}
	u := url.URL{Scheme: c.scheme, Host: c.addr, Path: "/v" + v + path}
	req, err := http.NewRequest(http.MethodPost, u.String(), http.NoBody)
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	for k, vs := range meta {
		for _, val := range vs {
			req.Header.Add(k, val)
		}
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", proto)
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, nil, c.connectError(ctx, err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, nil, c.connectError(ctx, err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer conn.Close()
		return nil, nil, readAPIError(resp)
	}
	unix, _ := conn.(*net.UnixConn)
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, unix, nil
	}
	return conn, unix, nil
}

// bufferedConn is a connection whose first bytes were read ahead.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }
