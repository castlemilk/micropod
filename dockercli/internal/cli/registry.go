package cli

import (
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

	"github.com/distribution/reference"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/term"

	"github.com/castlemilk/micropod/dockercli/internal/credentials"
	"github.com/castlemilk/micropod/dockercli/internal/endpoint"
	"github.com/castlemilk/micropod/dockercli/internal/engine"
	"github.com/castlemilk/micropod/dockercli/internal/stream"
)

// Registry logins. Against this Mac's Micropod engine, `docker login` stores
// in Micropod's store (the login keychain, behind Micropod's API on the
// registry socket), never in config.json; pull, push, run, build and search
// send Micropod's login for the registry, else DOCKER_AUTH_CONFIG's or
// config.json's. Against another engine (Docker Desktop, OrbStack, Colima, a
// remote daemon), Micropod's stored logins are never read or sent: `docker
// login` authenticates through that engine and keeps the login in docker's
// config.json (0600, keeping every other key), and `docker logout` removes it
// there. No docker-credential-* helper is run: a registry whose login docker
// keeps in a helper is named, with the way to log in again, when the registry
// refuses the request.

const (
	registerSuggest = "Log in with your Docker ID or email address to push and pull images from Docker Hub. " +
		"If you don't have a Docker ID, head over to https://hub.docker.com/ to create one."
	patOrOatSuggest = "You can use a personal access token (PAT) or organization access token (OAT) instead of a password. " +
		"Scoped tokens improve security; a PAT is required for password-based login with SSO. " +
		"When using an OAT, use your organization name as the username. " +
		"Learn more at https://docs.docker.com/go/access-tokens/"
	envAuthConfig = "DOCKER_AUTH_CONFIG"
)

// credentialStore is Micropod's store of registry logins.
func (c *CLI) credentialStore() *credentials.Store {
	return credentials.NewStore(credentials.Socket(c.home))
}

// dockerAuth is what docker's own configuration holds.
func (c *CLI) dockerAuth() *credentials.Docker {
	d := &credentials.Docker{}
	if cfg, err := c.Config(); err == nil {
		cfg.Decode("auths", &d.Auths)
		d.CredsStore = cfg.String("credsStore")
		cfg.Decode("credHelpers", &d.CredHelpers)
	}
	d.ParseEnv(c.getenv(envAuthConfig))
	return d
}

// isMachineHost reports whether host addresses this Mac's own Micropod
// machine socket (or a socket under its run directory). A path directly
// naming the machine socket or its run directory always returns true so that
// login and secret checks fail closed in verifiedConn/GetFor rather than
// falling back to a non-Micropod path.
func (c *CLI) isMachineHost(host string) bool {
	path, ok := strings.CutPrefix(host, "unix://")
	if !ok {
		return false
	}
	machine := strings.TrimPrefix(c.machineHost(), "unix://")
	cleanPath := filepath.Clean(path)
	cleanMachine := filepath.Clean(machine)
	cleanDir := filepath.Clean(filepath.Dir(machine))
	if cleanPath == cleanMachine || strings.HasPrefix(cleanPath, cleanDir+string(filepath.Separator)) {
		return true
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	run, err := filepath.EvalSymlinks(filepath.Dir(machine))
	if err != nil {
		return false
	}
	inside := resolved == filepath.Join(run, filepath.Base(machine)) || strings.HasPrefix(resolved, run+string(filepath.Separator))
	if m, err := filepath.EvalSymlinks(machine); err == nil && m == resolved {
		inside = true
	}
	var st syscall.Stat_t
	if !inside || syscall.Stat(resolved, &st) != nil || st.Mode&syscall.S_IFMT != syscall.S_IFSOCK ||
		int(st.Uid) != os.Getuid() {
		return false
	}
	return true
}

// machineEngine is a cheap first check of whether the engine this command
// talks to may be this Mac's own Micropod engine: a unix socket that, its
// links resolved, is the machine's Docker socket or lies under the
// machine's run directory, and is a socket of this user's. It decides
// nothing alone: a stored login is read out only once Micropod's service
// has verified the listener on the very connection it will be sent on
// (registryRequest). host is the engine's address.
func (c *CLI) machineEngine(ctx context.Context) (bool, string) {
	d, err := c.Decide(ctx)
	if err != nil {
		return false, ""
	}
	return c.isMachineHost(d.Host), d.Host
}

// resolvedIsMachineEngine reports whether the configured endpoint addresses
// this Mac's Micropod engine without contacting any engine (for `logout`,
// which never pings the daemon).
func (c *CLI) resolvedIsMachineEngine() bool {
	r, err := c.resolved()
	if err != nil || r.Err != nil {
		return true
	}
	if r.Source == endpoint.SourceDefault && !c.passthrough() {
		return true
	}
	return c.isMachineHost(r.Host)
}

// withhold says, once per registry, that Micropod's login for it was not
// sent, and why.
func (c *CLI) withhold(domain, host, why string) {
	if c.withheld[domain] {
		return
	}
	if c.withheld == nil {
		c.withheld = map[string]bool{}
	}
	c.withheld[domain] = true
	fmt.Fprintf(c.streams.Err, "micropod docker: Micropod's login for %s is not sent to %s: %s; this engine gets "+
		"DOCKER_AUTH_CONFIG's or config.json's logins only\n", domain, host, why)
}

// helperHint is why a registry may refuse for want of a login this command
// could not read: one docker keeps in a credential helper.
func (c *CLI) helperHint(d *credentials.Docker, domain, key string) string {
	helper := d.Helper(key)
	if helper == "" {
		return ""
	}
	arg := domain
	if key == credentials.IndexServer {
		arg = ""
	}
	path := "config.json"
	if cfg, _ := c.Config(); cfg != nil {
		path = cfg.Path()
	}
	return fmt.Sprintf("micropod docker: %s keeps the login for %s in docker-credential-%s, which Micropod's "+
		"docker command does not run; `docker login%s` stores one for Micropod", path, domain, helper,
		strings.TrimRight(" "+arg, " "))
}

// dockerLogin is the login the user gave docker itself for domain:
// DOCKER_AUTH_CONFIG's, else config.json's plaintext auths (read, never
// written): theirs to send wherever they point the command.
func (c *CLI) dockerLogin(domain string, fromEnv bool) (credentials.AuthConfig, bool) {
	key := credentials.ConfigKey(domain)
	d := c.dockerAuth()
	if fromEnv {
		return credentials.LookupIn(d.Env, key)
	}
	return credentials.LookupIn(d.Auths, key)
}

// registryRequest sends one request to the engine with the registry login
// docker would send for domain:
//   - DOCKER_AUTH_CONFIG's, the user's own;
//   - else Micropod's stored login, which Micropod's service reads out only
//     to Micropod's signed docker command and only for a connection to this
//     engine whose listener it has verified to be Micropod's signed engine
//     (the descriptor travels with the request, SCM_RIGHTS); the request
//     then goes on that connection alone;
//   - else config.json's plaintext login;
//   - else none ({}), as docker sends.
//
// A stored login held back is said once on stderr. hint is why a refusal
// by the registry may be for want of a login this command could not read.
func (c *CLI) registryRequest(ctx context.Context, client *engine.Client, domain, method, path string,
	q url.Values, body io.Reader, header http.Header) (*http.Response, string, error) {
	if header == nil {
		header = http.Header{}
	}
	if a, ok := c.dockerLogin(domain, true); ok {
		header.Set("X-Registry-Auth", a.Encode())
		resp, err := client.Request(ctx, method, path, q, body, header)
		return resp, "", err
	}
	key := credentials.ConfigKey(domain)
	storeKey, _ := credentials.Key(domain)
	store := c.credentialStore()
	var hint string
	if mine, host := c.machineEngine(ctx); mine {
		conn, err := client.DialUnix(ctx)
		if err != nil {
			return nil, "", err
		}
		if conn != nil {
			login, err := store.GetFor(ctx, storeKey, conn)
			var refused *credentials.RefusedError
			var unavailable *credentials.UnavailableError
			switch {
			case login != nil:
				a := credentials.AuthConfig{Username: login.Username, Password: login.Password,
					IdentityToken: login.IdentityToken, ServerAddress: key}
				header.Set("X-Registry-Auth", a.Encode())
				resp, err := client.RequestOn(ctx, conn, method, path, q, body, header)
				return resp, "", err
			case errors.As(err, &refused):
				c.withhold(domain, host, refused.Reason)
			case errors.As(err, &unavailable):
				hint = "micropod docker: " + unavailable.Error()
			}
			conn.Close()
		}
	} else {
		if a, ok := c.dockerLogin(domain, false); ok {
			header.Set("X-Registry-Auth", a.Encode())
			resp, err := client.Request(ctx, method, path, q, body, header)
			return resp, "", err
		}
		if has, _ := store.Has(ctx, storeKey); has {
			c.withhold(domain, host, "it is not this Mac's Micropod engine")
		}
	}
	a, _ := c.dockerLogin(domain, false)
	header.Set("X-Registry-Auth", a.Encode())
	if a.Empty() && a.Username == "" {
		if h := c.helperHint(c.dockerAuth(), domain, key); h != "" {
			hint = h
		}
	}
	resp, err := client.Request(ctx, method, path, q, body, header)
	return resp, hint, err
}

// domainOf is an image reference's registry ("docker.io" for Docker Hub).
func domainOf(image string) string {
	if named, err := reference.ParseNormalizedNamed(image); err == nil {
		return reference.Domain(named)
	}
	return "docker.io"
}

// withAuthHint adds hint to err when err is the registry refusing a
// request (a missing or rejected login).
func withAuthHint(err error, hint string) error {
	if err == nil || hint == "" {
		return err
	}
	text := strings.ToLower(err.Error())
	var api *engine.APIError
	refused := errors.As(err, &api) && (api.Status == http.StatusUnauthorized || api.Status == http.StatusForbidden)
	for _, word := range []string{"unauthorized", "denied", "authentication required", "no basic auth credentials", "forbidden"} {
		refused = refused || strings.Contains(text, word)
	}
	if !refused {
		return err
	}
	return &hintedError{err: err, hint: hint}
}

type hintedError struct {
	err  error
	hint string
}

func (e *hintedError) Error() string { return e.err.Error() + "\n" + e.hint }
func (e *hintedError) Unwrap() error { return e.err }

// printNote is docker's note (tui PrintNote/PrintWarning): a blank line,
// the header, and each line of text below it indented.
func printNote(w io.Writer, terminal bool, warning bool, text string) {
	header := " Info -> "
	fancy := "\x1b[1m\x1b[106m\x1b[30mi\x1b[0m\x1b[0m \x1b[96mInfo → \x1b[0m\x1b[0m"
	if warning {
		header = " Warn -> "
		fancy = "\x1b[1m\x1b[103m\x1b[30mw\x1b[0m\x1b[0m \x1b[93mWarn → \x1b[0m\x1b[0m"
	}
	color := terminal && os.Getenv("NO_COLOR") == ""
	shown := header
	if color {
		shown = fancy
	}
	if color {
		text = strings.ReplaceAll(text, "--platform", "\x1b[1m--platform\x1b[0m")
	}
	fmt.Fprint(w, "\n", shown)
	for i, line := range strings.Split(text, "\n") {
		if i > 0 {
			fmt.Fprint(w, strings.Repeat(" ", displayWidth(header)))
		}
		if color {
			line = "\x1b[3m" + line + "\x1b[0m"
		}
		fmt.Fprintln(w, line)
	}
}

func (c *CLI) maybePrintEnvAuthWarning() {
	if c.getenv(envAuthConfig) != "" {
		printNote(c.streams.Err, stream.IsTerminal(c.streams.Err), true, fmt.Sprintf(
			"%[1]s is set and takes precedence.\nUnset %[1]s to restore the CLI auth behaviour.\n", envAuthConfig))
	}
}

type loginOptions struct {
	server, user, password string
	passwordStdin          bool
}

func (c *CLI) loginCommand() *cobra.Command {
	var o loginOptions
	cmd := &cobra.Command{
		Use:   "login [OPTIONS] [SERVER]",
		Short: "Authenticate to a registry",
		Long:  "Authenticate to a registry.\nDefaults to Docker Hub if no server is specified.",
		Args:  maxArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				o.server = args[0]
			}
			if err := verifyLoginFlags(cmd.Flags(), o); err != nil {
				return err
			}
			return c.runLogin(cmd, o)
		},
		DisableFlagsInUseLine: true,
	}
	fl := cmd.Flags()
	fl.StringVarP(&o.user, "username", "u", "", "Username or organization name (for OATs)")
	fl.StringVarP(&o.password, "password", "p", "", `Password or access token. Use "-" to read from stdin`)
	fl.BoolVar(&o.passwordStdin, "password-stdin", false, "Read password or access token from stdin")
	return cmd
}

func verifyLoginFlags(fl *pflag.FlagSet, o loginOptions) error {
	if fl.Changed("password-stdin") || o.password == "-" {
		if fl.Changed("password") && o.password != "-" {
			return errors.New("conflicting options: cannot specify both --password and --password-stdin")
		}
		if !fl.Changed("username") {
			return errors.New("the --password-stdin option requires --username to be set")
		}
	}
	if fl.Changed("username") && o.user == "" {
		return errors.New("username is empty")
	}
	if fl.Changed("password") && o.password == "" {
		return errors.New("password is empty")
	}
	return nil
}

// readSecret is stdin up to its end, one trailing line ending removed.
func readSecret(r io.Reader) (string, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	for _, eol := range [][]byte{[]byte("\r\n"), []byte("\n"), []byte("\r")} {
		var ok bool
		if b, ok = bytes.CutSuffix(b, eol); ok {
			break
		}
	}
	return string(b), nil
}

// loginServer is docker's address for a login's server argument and
// whether it is Docker Hub's.
func loginServer(arg string) (address string, hub bool) {
	if arg == "" || arg == "docker.io" {
		return credentials.IndexServer, true
	}
	return credentials.ConvertToHostname(arg), false
}

func (c *CLI) runLogin(cmd *cobra.Command, o loginOptions) error {
	ctx := cmd.Context()
	if o.password == "-" {
		o.password, o.passwordStdin = "", true
	}
	if o.password != "" {
		fmt.Fprintln(c.streams.Err, "WARNING! Using --password via the CLI is insecure. Use --password-stdin.")
	}
	if o.passwordStdin {
		if o.user == "" {
			return errors.New("username is empty")
		}
		p, err := readSecret(c.streams.In)
		if err != nil {
			return err
		}
		if strings.TrimSpace(p) == "" {
			return errors.New("password is empty")
		}
		o.password = p
	}
	c.maybePrintEnvAuthWarning()
	address, hub := loginServer(o.server)
	key, ok := credentials.Key(address)
	if !ok {
		return fmt.Errorf("invalid registry address %q", o.server)
	}
	client, _, err := c.api(cmd)
	if err != nil {
		return err
	}
	mine, host := c.machineEngine(ctx)
	if !mine {
		return c.runExternalLogin(ctx, client, o, address, key, hub)
	}
	store := c.credentialStore()
	var stored credentials.AuthConfig
	var storedConn *net.UnixConn
	if o.user == "" && o.password == "" {
		conn, err := client.DialUnix(ctx)
		if err != nil {
			return err
		}
		login, err := store.GetFor(ctx, key, conn)
		var refused *credentials.RefusedError
		switch {
		case errors.As(err, &refused):
			conn.Close()
			return loginRefused(host, refused)
		case login != nil && login.Password != "":
			stored = credentials.AuthConfig{Username: login.Username, Password: login.Password, ServerAddress: address}
			storedConn = conn
		default:
			conn.Close()
			if a, ok := credentials.LookupIn(c.dockerAuth().Auths, address); ok && a.Username != "" && a.Password != "" {
				// A plaintext login docker left in config.json: tried, and
				// kept in Micropod's store when it works.
				a.ServerAddress = address
				stored = a
			}
		}
	}
	var status string
	err = errors.New("no stored login")
	if stored.Username != "" && stored.Password != "" {
		status, err = c.loginWithStored(ctx, client, storedConn, host, store, key, stored)
	}
	if err != nil {
		var refused *credentials.RefusedError
		if errors.As(err, &refused) {
			return err
		}
		status, err = c.loginUser(ctx, client, host, store, key, o, stored.Username, address, hub)
		if err != nil {
			return err
		}
	}
	if status != "" {
		fmt.Fprintln(c.streams.Out, status)
	}
	return nil
}

// loginRefused is a login refused because the connection it would go on is
// not to Micropod's signed engine (or this program is not Micropod's).
func loginRefused(host string, refused *credentials.RefusedError) error {
	return &credentials.RefusedError{Reason: fmt.Sprintf("micropod docker: no login is sent to %s: %s", host,
		refused.Reason)}
}

// verifiedConn is a new connection to the engine whose listener Micropod's
// service has verified to be Micropod's signed engine: the only kind a
// password is sent on.
func (c *CLI) verifiedConn(ctx context.Context, client *engine.Client, host string,
	store *credentials.Store) (*net.UnixConn, error) {
	conn, err := client.DialUnix(ctx)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, loginRefused(host, &credentials.RefusedError{Reason: "it is not a unix socket"})
	}
	if err := store.VerifyEngine(ctx, conn); err != nil {
		conn.Close()
		var refused *credentials.RefusedError
		if errors.As(err, &refused) {
			return nil, loginRefused(host, refused)
		}
		return nil, fmt.Errorf("micropod docker: %w", err)
	}
	return conn, nil
}

func (c *CLI) loginWithStored(ctx context.Context, client *engine.Client, conn *net.UnixConn, host string,
	store *credentials.Store, key string, auth credentials.AuthConfig) (string, error) {
	if conn == nil {
		var err error
		if conn, err = c.verifiedConn(ctx, client, host, store); err != nil {
			return "", err
		}
	}
	fmt.Fprint(c.streams.Err, "Authenticating with existing credentials...")
	if auth.Username != "" {
		fmt.Fprintf(c.streams.Err, " [Username: %s]", auth.Username)
	}
	fmt.Fprint(c.streams.Err, "\n")
	printNote(c.streams.Err, stream.IsTerminal(c.streams.Err), false,
		"To login with a different account, run 'docker logout' followed by 'docker login'")
	fmt.Fprint(c.streams.Err, "\n\n")
	status, token, err := registryLogin(ctx, client, conn, auth)
	if err != nil {
		var api *engine.APIError
		if errors.As(err, &api) && api.Status == http.StatusUnauthorized {
			fmt.Fprintln(c.streams.Err, "Stored credentials invalid or expired")
		} else {
			fmt.Fprintln(c.streams.Err, "Login did not succeed, error:", err)
		}
		return "", err
	}
	if err := storeLogin(ctx, store, key, auth, token); err != nil {
		return "", err
	}
	return status, nil
}

func (c *CLI) promptCredentials(o loginOptions, defaultUser string, hub bool) (string, string, error) {
	in := c.stdinFile()
	terminal := in != nil && term.IsTerminal(int(in.Fd()))
	if (o.user == "" || o.password == "") && !terminal {
		return "", "", errors.New("error: cannot perform an interactive login from a non-TTY device")
	}
	user := strings.TrimSpace(o.user)
	if user == "" {
		if hub {
			fmt.Fprintln(c.streams.Out, registerSuggest)
			if hintsEnabled(c.getenv) {
				fmt.Fprintln(c.streams.Out, patOrOatSuggest)
				fmt.Fprintln(c.streams.Out)
			}
		}
		msg := "Username: "
		if d := strings.TrimSpace(defaultUser); d != "" {
			msg = fmt.Sprintf("Username (%s): ", d)
		}
		fmt.Fprint(c.streams.Out, msg)
		line, err := readLine(in)
		if err != nil {
			return "", "", err
		}
		user = line
		if user == "" {
			user = strings.TrimSpace(defaultUser)
		}
		if user == "" {
			return "", "", errors.New("error: username is required")
		}
	}
	password := o.password
	if strings.TrimSpace(password) == "" {
		if hub {
			printNote(c.streams.Err, stream.IsTerminal(c.streams.Err), false,
				"You can use a personal access token (PAT) or organization access token (OAT) instead of a password.\n"+
					"Learn more at https://docs.docker.com/go/access-tokens/\n\n")
		}
		fmt.Fprint(c.streams.Out, "Password: ")
		b, err := term.ReadPassword(int(in.Fd()))
		if err != nil {
			return "", "", err
		}
		fmt.Fprintln(c.streams.Out)
		password = strings.TrimSpace(string(b))
		if password == "" {
			return "", "", errors.New("error: password is required")
		}
	}
	return user, password, nil
}

func (c *CLI) loginUser(ctx context.Context, client *engine.Client, host string, store *credentials.Store, key string,
	o loginOptions, defaultUser, address string, hub bool) (string, error) {
	user, password, err := c.promptCredentials(o, defaultUser, hub)
	if err != nil {
		return "", err
	}
	auth := credentials.AuthConfig{Username: user, Password: password, ServerAddress: address}
	conn, err := c.verifiedConn(ctx, client, host, store)
	if err != nil {
		return "", err
	}
	status, token, err := registryLogin(ctx, client, conn, auth)
	if err != nil {
		return "", err
	}
	if err := storeLogin(ctx, store, key, auth, token); err != nil {
		return "", err
	}
	return status, nil
}

// runExternalLogin authenticates through a non-Micropod engine (Docker
// Desktop, OrbStack, Colima, a remote daemon, …) via POST /auth and stores the
// login in docker's config.json (mode 0600, keeping every other key).
// Micropod's keychain store (~/.micropod/registry.sock) is never read or
// written: Micropod's stored logins never go to another engine, and this works
// even when Micropod's API is not running.
func (c *CLI) runExternalLogin(ctx context.Context, client *engine.Client, o loginOptions,
	address, key string, hub bool) error {
	var stored credentials.AuthConfig
	if o.user == "" && o.password == "" {
		if a, ok := credentials.LookupIn(c.dockerAuth().Auths, address); ok &&
			(a.IdentityToken != "" || (a.Username != "" && a.Password != "")) {
			a.ServerAddress = address
			stored = a
		}
	}
	var status string
	err := errors.New("no stored login")
	if stored.IdentityToken != "" || (stored.Username != "" && stored.Password != "") {
		status, err = c.loginExternalStored(ctx, client, address, key, stored)
	}
	if err != nil {
		status, err = c.loginExternalUser(ctx, client, o, stored.Username, address, key, hub)
		if err != nil {
			return err
		}
	}
	if status != "" {
		fmt.Fprintln(c.streams.Out, status)
	}
	return nil
}

func (c *CLI) loginExternalStored(ctx context.Context, client *engine.Client, address, key string,
	auth credentials.AuthConfig) (string, error) {
	fmt.Fprint(c.streams.Err, "Authenticating with existing credentials...")
	if auth.Username != "" {
		fmt.Fprintf(c.streams.Err, " [Username: %s]", auth.Username)
	}
	fmt.Fprint(c.streams.Err, "\n")
	printNote(c.streams.Err, stream.IsTerminal(c.streams.Err), false,
		"To login with a different account, run 'docker logout' followed by 'docker login'")
	fmt.Fprint(c.streams.Err, "\n\n")
	status, token, err := registryLogin(ctx, client, nil, auth)
	if err != nil {
		var api *engine.APIError
		if errors.As(err, &api) && api.Status == http.StatusUnauthorized {
			fmt.Fprintln(c.streams.Err, "Stored credentials invalid or expired")
		} else {
			fmt.Fprintln(c.streams.Err, "Login did not succeed, error:", err)
		}
		return "", err
	}
	if token != "" && token != auth.IdentityToken {
		if err := c.saveConfigLogin(address, key, auth, token, false); err != nil {
			return "", err
		}
	}
	return status, nil
}

func (c *CLI) loginExternalUser(ctx context.Context, client *engine.Client, o loginOptions,
	defaultUser, address, key string, hub bool) (string, error) {
	user, password, err := c.promptCredentials(o, defaultUser, hub)
	if err != nil {
		return "", err
	}
	auth := credentials.AuthConfig{Username: user, Password: password, ServerAddress: address}
	status, token, err := registryLogin(ctx, client, nil, auth)
	if err != nil {
		return "", err
	}
	if err := c.saveConfigLogin(address, key, auth, token, true); err != nil {
		return "", err
	}
	return status, nil
}

// saveConfigLogin keeps a non-Micropod engine's verified login in docker's
// config.json (0600, atomic write, keeping every other key such as credsStore
// and currentContext). An identity token is stored in place of the password
// when the registry returned one.
func (c *CLI) saveConfigLogin(address, key string, auth credentials.AuthConfig, token string, warnUnencrypted bool) error {
	cfg, err := c.Config()
	if err != nil {
		return fmt.Errorf("error saving credentials: %v", err)
	}
	cfg.RemoveAuth(func(k string) bool {
		ck, ok := credentials.Key(k)
		return k == address || (ok && ck == key)
	})
	var entry map[string]string
	switch {
	case token != "":
		entry = map[string]string{"identitytoken": token}
	case !strings.Contains(auth.Username, ":"):
		entry = map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(auth.Username + ":" + auth.Password))}
	default:
		entry = map[string]string{"username": auth.Username, "password": auth.Password}
	}
	if err := cfg.SetAuth(address, entry); err != nil {
		return fmt.Errorf("error saving credentials: %v", err)
	}
	if err := cfg.Save(); err != nil {
		return fmt.Errorf("error saving credentials: %v", err)
	}
	if warnUnencrypted && token == "" {
		fmt.Fprintf(c.streams.Err, "WARNING! Your password will be stored unencrypted in %s.\n", cfg.Path())
	}
	return nil
}

// registryLogin is POST /auth on conn (a verified connection to Micropod's
// engine) when conn is non-nil, or on client for another engine: the engine
// checks the login with the registry and answers its status and, from some
// registries, an identity token to keep in place of the password.
func registryLogin(ctx context.Context, client *engine.Client, conn *net.UnixConn,
	auth credentials.AuthConfig) (status, token string, _ error) {
	data, err := json.Marshal(auth)
	if err != nil {
		if conn != nil {
			conn.Close()
		}
		return "", "", err
	}
	var resp *http.Response
	if conn != nil {
		resp, err = client.RequestOn(ctx, conn, http.MethodPost, "/auth", nil, bytes.NewReader(data),
			http.Header{"Content-Type": {"application/json"}})
	} else {
		resp, err = client.Request(ctx, http.MethodPost, "/auth", nil, bytes.NewReader(data),
			http.Header{"Content-Type": {"application/json"}})
	}
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	var out struct {
		Status        string
		IdentityToken string
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", "", fmt.Errorf("error reading the engine's answer to POST /auth: %w", err)
	}
	return out.Status, out.IdentityToken, nil
}

// storeLogin keeps a login that worked in Micropod's store: an identity
// token in place of the password when the registry gave one.
func storeLogin(ctx context.Context, store *credentials.Store, key string, auth credentials.AuthConfig, token string) error {
	login := credentials.Login{Server: key, Username: auth.Username, Password: auth.Password}
	if token != "" {
		login.Password, login.IdentityToken = "", token
	}
	if err := store.Put(ctx, login); err != nil {
		return fmt.Errorf("error saving credentials: %v", err)
	}
	return nil
}

// readLine is one line of f, trimmed.
func readLine(f *os.File) (string, error) {
	var b []byte
	one := make([]byte, 1)
	for {
		n, err := f.Read(one)
		if n == 1 {
			if one[0] == '\n' {
				break
			}
			b = append(b, one[0])
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", err
		}
	}
	return strings.TrimSpace(string(b)), nil
}

// hintsEnabled is docker's DOCKER_CLI_HINTS: on unless it parses as false.
func hintsEnabled(getenv func(string) string) bool {
	v := getenv("DOCKER_CLI_HINTS")
	switch strings.ToLower(v) {
	case "0", "f", "false":
		return false
	}
	return true
}

func (c *CLI) logoutCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "logout [SERVER]",
		Short: "Log out from a registry",
		Long:  "Log out from a registry.\nIf no server is specified, the default is defined by the daemon.",
		Args:  maxArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			server := ""
			if len(args) > 0 {
				server = args[0]
			}
			return c.runLogout(cmd.Context(), server)
		},
		DisableFlagsInUseLine: true,
	}
}

func (c *CLI) runLogout(ctx context.Context, server string) error {
	c.maybePrintEnvAuthWarning()
	shown := server
	if server == "" {
		server, shown = credentials.IndexServer, credentials.IndexServer
	} else {
		shown = credentials.ConvertToHostname(server)
	}
	fmt.Fprintln(c.streams.Out, "Removing login credentials for", shown)
	key, ok := credentials.Key(server)
	if !ok {
		return nil
	}
	address := credentials.ConfigKey(key)
	if key == credentials.DockerHub {
		address = credentials.IndexServer
	}
	if !c.resolvedIsMachineEngine() {
		cfg, err := c.Config()
		if err != nil {
			fmt.Fprintln(c.streams.Err, "WARNING: could not erase credentials:")
			fmt.Fprintf(c.streams.Err, "%s: %s\n", shown, err)
			return nil
		}
		if cfg.RemoveAuth(func(k string) bool {
			ck, ok := credentials.Key(k)
			return k == address || (ok && ck == key)
		}) {
			if err := cfg.Save(); err != nil {
				fmt.Fprintln(c.streams.Err, "WARNING: could not erase credentials:")
				fmt.Fprintf(c.streams.Err, "%s: %s\n", shown, err)
			}
		}
		return nil
	}
	if _, err := c.credentialStore().Erase(ctx, key); err != nil {
		fmt.Fprintln(c.streams.Err, "WARNING: could not erase credentials:")
		fmt.Fprintf(c.streams.Err, "%s: %s\n", shown, err)
		return nil
	}
	// docker would remove a plaintext login from config.json; this
	// command never writes that file for Micropod's engine, so it says the
	// login is still there.
	if _, ok := credentials.LookupIn(c.dockerAuth().Auths, address); ok {
		cfg, _ := c.Config()
		fmt.Fprintf(c.streams.Err, "micropod docker: %s still holds a login for %s; Micropod's docker command "+
			"does not edit that file\n", cfg.Path(), shown)
	}
	return nil
}

func (c *CLI) pushCommand(name string) *cobra.Command {
	var all, quiet bool
	var platform string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] NAME[:TAG]",
		Short: "Upload an image to a registry",
		Args:  exactly(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return c.runPush(cmd, args[0], all, quiet, platform)
		},
		DisableFlagsInUseLine: true,
	}
	fl := cmd.Flags()
	fl.BoolVarP(&all, "all-tags", "a", false, "Push all tags of an image to the repository")
	fl.BoolVarP(&quiet, "quiet", "q", false, "Suppress verbose output")
	fl.Bool("disable-content-trust", true, "Skip image verification (deprecated)")
	_ = fl.MarkDeprecated("disable-content-trust", "support for docker content trust was removed")
	fl.StringVar(&platform, "platform", "", `Push a platform-specific manifest as a single-platform image to the registry.
Image index won't be pushed, meaning that other manifests, including attestations won't be preserved.
'os[/arch[/variant]]': Explicit platform (eg. linux/amd64)`)
	_ = fl.SetAnnotation("platform", "version", []string{"1.46"})
	return cmd
}

func (c *CLI) runPush(cmd *cobra.Command, remote string, all, quiet bool, platform string) error {
	var platformJSON string
	if platform != "" {
		p, err := parsePlatform(platform)
		if err != nil {
			fmt.Fprintf(c.streams.Err, "Invalid platform %s", platform)
			return err
		}
		data, _ := json.Marshal(p)
		platformJSON = string(data)
		printNote(c.streams.Out, stream.IsTerminal(c.streams.Out), false,
			"Using --platform pushes only the specified platform manifest of a multi-platform image index.\n"+
				"Other components, like attestations, will not be included.\n"+
				"To push the complete multi-platform image, remove the --platform flag.\n")
	}
	ref, err := reference.ParseNormalizedNamed(remote)
	if err != nil {
		return err
	}
	switch {
	case all && !reference.IsNameOnly(ref):
		return errors.New("tag can't be used with --all-tags/-a")
	case !all && reference.IsNameOnly(ref):
		ref = reference.TagNameOnly(ref)
		if t, ok := ref.(reference.Tagged); ok && !quiet {
			fmt.Fprintln(c.streams.Out, "Using default tag:", t.Tag())
		}
	}
	if _, ok := ref.(reference.Digested); ok {
		return errors.New("cannot push a digest reference")
	}
	client, ctx, err := c.api(cmd)
	if err != nil {
		return err
	}
	q := url.Values{}
	if !all {
		if t, ok := reference.TagNameOnly(ref).(reference.Tagged); ok {
			q.Set("tag", t.Tag())
		}
	}
	if platformJSON != "" {
		q.Set("platform", platformJSON)
	}
	resp, hint, err := c.registryRequest(ctx, client, reference.Domain(ref), http.MethodPost, "/images/"+ref.Name()+"/push",
		q, http.NoBody, nil)
	if err != nil {
		return withAuthHint(err, hint)
	}
	defer resp.Body.Close()
	var notes []string
	aux := func(raw json.RawMessage) {
		var m struct {
			ManifestPushedInsteadOfIndex bool
			OriginalIndex                struct{ Digest string }
			SelectedManifest             struct{ Digest string }
			ContentMissing               bool
		}
		if json.Unmarshal(raw, &m) != nil {
			return
		}
		if m.ManifestPushedInsteadOfIndex {
			notes = append(notes, fmt.Sprintf("Not all multiplatform-content is present and only the available "+
				"single-platform image was pushed\n%s -> %s", m.OriginalIndex.Digest, m.SelectedManifest.Digest))
		}
		if m.ContentMissing {
			notes = append(notes, "You're trying to push a manifest list/index which \n"+
				"\t\t\t\treferences multiple platform specific manifests, but not all of them are available locally\n"+
				"\t\t\t\tor available to the remote repository.\n"+
				"\t\t\t\tMake sure you have all the referenced content and try again.\n"+
				"\t\t\t\tYou can also push only a single platform specific manifest directly by specifying the platform you want to push with the --platform flag.")
		}
	}
	var out io.Writer = c.streams.Out
	if quiet {
		out = io.Discard
	}
	err = stream.DisplayMessages(resp.Body, out, stream.IsTerminal(out), stream.Width(out), aux)
	for _, n := range notes {
		printNote(c.streams.Out, stream.IsTerminal(c.streams.Out), false, n)
	}
	if err != nil {
		return withAuthHint(err, hint)
	}
	if quiet {
		fmt.Fprintln(c.streams.Out, ref.String())
	}
	return nil
}

// platform is an OCI platform as docker's client sends it (JSON).
type platform struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Variant      string `json:"variant,omitempty"`
}

var platformPart = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// parsePlatform reads "os[/arch[/variant]]" as containerd's platforms
// package does (docker's client uses it), normalized: x86_64 is amd64,
// aarch64 arm64 (its v8 variant dropped), armhf arm/v7.
func parsePlatform(spec string) (platform, error) {
	parts := strings.Split(strings.ToLower(spec), "/")
	for _, p := range parts {
		if !platformPart.MatchString(p) {
			return platform{}, fmt.Errorf("%q: invalid platform specifier: invalid argument", spec)
		}
	}
	knownOS := map[string]bool{"linux": true, "darwin": true, "windows": true, "freebsd": true, "netbsd": true,
		"openbsd": true, "solaris": true, "illumos": true, "aix": true, "android": true, "ios": true, "js": true,
		"plan9": true, "dragonfly": true, "wasip1": true, "macos": true}
	arch := func(a, v string) (string, string) {
		switch a {
		case "i386":
			return "386", ""
		case "x86_64", "x86-64", "amd64":
			if v == "v1" {
				v = ""
			}
			return "amd64", v
		case "aarch64", "arm64":
			if v == "8" || v == "v8" {
				v = ""
			}
			return "arm64", v
		case "armhf":
			return "arm", "v7"
		case "armel":
			return "arm", "v6"
		case "arm":
			switch v {
			case "", "7":
				v = "v7"
			case "5", "6", "8":
				v = "v" + v
			}
			return "arm", v
		}
		return a, v
	}
	osName := func(o string) string {
		if o == "macos" {
			return "darwin"
		}
		return o
	}
	switch len(parts) {
	case 1:
		if knownOS[parts[0]] {
			a, v := arch(runtimeArch(), "")
			return platform{OS: osName(parts[0]), Architecture: a, Variant: v}, nil
		}
		a, v := arch(parts[0], "")
		if a == parts[0] && !knownArch(a) {
			return platform{}, fmt.Errorf("%q: unknown operating system or architecture: invalid argument", spec)
		}
		return platform{OS: runtimeOS(), Architecture: a, Variant: v}, nil
	case 2:
		a, v := arch(parts[1], "")
		return platform{OS: osName(parts[0]), Architecture: a, Variant: v}, nil
	case 3:
		a, v := arch(parts[1], parts[2])
		return platform{OS: osName(parts[0]), Architecture: a, Variant: v}, nil
	}
	return platform{}, fmt.Errorf("%q: cannot parse platform specifier: invalid argument", spec)
}

func knownArch(a string) bool {
	switch a {
	case "386", "amd64", "arm", "arm64", "ppc64", "ppc64le", "riscv64", "s390x", "mips", "mipsle", "mips64",
		"mips64le", "loong64", "wasm", "sparc64":
		return true
	}
	return false
}
