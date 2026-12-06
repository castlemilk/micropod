package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/engine"
	"github.com/castlemilk/micropod/dockercli/internal/opts"
	"github.com/castlemilk/micropod/dockercli/internal/stream"
)

// Detach keys.

// controlKeys are docker's names for the control characters, by code.
var controlKeys = []string{
	"ctrl-@", "ctrl-a", "ctrl-b", "ctrl-c", "ctrl-d", "ctrl-e", "ctrl-f", "ctrl-g", "ctrl-h", "ctrl-i", "ctrl-j",
	"ctrl-k", "ctrl-l", "ctrl-m", "ctrl-n", "ctrl-o", "ctrl-p", "ctrl-q", "ctrl-r", "ctrl-s", "ctrl-t", "ctrl-u",
	"ctrl-v", "ctrl-w", "ctrl-x", "ctrl-y", "ctrl-z", "ctrl-[", "ctrl-\\", "ctrl-]", "ctrl-^", "ctrl-_",
}

// defaultDetachKeys are ctrl-p, ctrl-q.
var defaultDetachKeys = []byte{16, 17}

// detachKeyBytes reads "ctrl-p,ctrl-q" (single characters and DEL too).
func detachKeyBytes(keys string) ([]byte, error) {
	var codes []byte
next:
	for _, key := range strings.Split(keys, ",") {
		if len(key) == 1 {
			codes = append(codes, key[0])
			continue
		}
		for code, name := range controlKeys {
			if name == key {
				codes = append(codes, byte(code))
				continue next
			}
		}
		if key != "DEL" {
			return nil, fmt.Errorf("Unknown character: '%s'", key)
		}
		codes = append(codes, 127)
	}
	return codes, nil
}

func validateDetachKeys(keys string) error {
	if keys == "" {
		return nil
	}
	if _, err := detachKeyBytes(keys); err != nil {
		return fmt.Errorf("invalid detach keys (%s): %w", keys, err)
	}
	return nil
}

// detachKeys is the flag's keys, else config.json's detachKeys.
func (c *CLI) detachKeys(flag string) string {
	if flag != "" {
		return flag
	}
	if cfg, err := c.Config(); err == nil {
		return cfg.String("detachKeys")
	}
	return ""
}

// errDetached is what reading the detach keys from a terminal ends with.
var errDetached = errors.New("read escape sequence")

// escapeReader passes input through until it has read the escape keys
// (held back until they no longer match), then ends with errDetached.
type escapeReader struct {
	r    io.Reader
	keys []byte
	pos  int
	buf  []byte
}

func (e *escapeReader) Read(p []byte) (int, error) {
	if e.pos == len(e.keys) && len(e.keys) > 0 {
		return 0, errDetached
	}
	n := 0
	if len(e.buf) > 0 {
		n = copy(p, e.buf)
		e.buf = e.buf[n:]
	}
	nr, err := e.r.Read(p[n:])
	n += nr
	for i := 0; i < n; i++ {
		if p[i] == e.keys[e.pos] {
			e.pos++
			if e.pos == len(e.keys) {
				n = max(i+1-e.pos, 0)
				return n, errDetached
			}
			continue
		}
		if i < e.pos {
			// A partial match that stopped matching: what it held back is
			// input after all.
			keep := append(append([]byte(nil), e.keys[:e.pos]...), p[:n]...)
			n = copy(p, keep)
			i += e.pos
			e.buf = append(e.buf, keep[n:]...)
		}
		e.pos = 0
	}
	return n, err
}

// Hijacked streams.

// streamer copies an attached (hijacked) stream as docker's does: stdin
// in, its end closing the write side (a terminal's in raw mode, the detach
// keys watched for), and the output out, demultiplexed unless a TTY.
type streamer struct {
	in         io.Reader
	out, errW  io.Writer
	conn       net.Conn
	br         *bufio.Reader
	tty        bool
	detachKeys string
}

func (c *CLI) streamHijacked(ctx context.Context, s streamer) error {
	restore := func() {}
	if s.in != nil && s.tty {
		if err := validateDetachKeys(s.detachKeys); err != nil {
			return err
		}
		var undo []func()
		if r, err := stream.Raw(c.streams.In); err == nil {
			undo = append(undo, r)
		}
		if r, err := stream.Raw(c.streams.Out); err == nil {
			undo = append(undo, r)
		}
		restore = sync.OnceFunc(func() {
			for _, u := range undo {
				u()
			}
		})
		keys := defaultDetachKeys
		if s.detachKeys != "" {
			keys, _ = detachKeyBytes(s.detachKeys)
		}
		s.in = &escapeReader{r: s.in, keys: keys}
	}
	defer restore()
	var outputDone chan error
	if s.out != nil || s.errW != nil {
		outputDone = make(chan error, 1)
		go func() {
			var err error
			if s.out != nil && s.tty {
				_, err = io.Copy(s.out, s.br)
				restore()
			} else {
				out, errW := s.out, s.errW
				if out == nil {
					out = io.Discard
				}
				if errW == nil {
					errW = io.Discard
				}
				err = stream.Demux(out, errW, s.br)
			}
			outputDone <- err
		}()
	}
	inputDone := make(chan struct{})
	detached := make(chan error, 1)
	go func() {
		if s.in != nil {
			_, err := io.Copy(s.conn, s.in)
			restore()
			if errors.Is(err, errDetached) {
				detached <- err
				return
			}
		}
		if cw, ok := s.conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		close(inputDone)
	}()
	select {
	case err := <-outputDone:
		return err
	case <-inputDone:
		if outputDone != nil {
			select {
			case err := <-outputDone:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	case err := <-detached:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// attachQuery is POST /containers/{id}/attach's query.
func attachQuery(stdin, stdout, stderr bool, detachKeys string) url.Values {
	q := url.Values{}
	q.Set("stream", "1")
	if stdin {
		q.Set("stdin", "1")
	}
	if stdout {
		q.Set("stdout", "1")
	}
	if stderr {
		q.Set("stderr", "1")
	}
	if detachKeys != "" {
		q.Set("detachKeys", detachKeys)
	}
	return q
}

// waitStatus waits for the container's exit (or removal) and sends its
// exit code; 125 when the wait itself failed.
func (c *CLI) waitStatus(ctx context.Context, client *engine.Client, id, condition string) <-chan int {
	out := make(chan int, 1)
	q := url.Values{}
	if condition != "" {
		q.Set("condition", condition)
	}
	resp, err := client.Request(ctx, "POST", "/containers/"+id+"/wait", q, nil, nil)
	if err != nil {
		fmt.Fprintln(c.streams.Err, "error waiting for container:", err)
		out <- 125
		return out
	}
	go func() {
		defer resp.Body.Close()
		var res struct {
			StatusCode int
			Error      *struct{ Message string }
		}
		if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
			out <- 125
			return
		}
		if res.Error != nil && res.Error.Message != "" {
			fmt.Fprintln(c.streams.Err, "Error waiting for container:", res.Error.Message)
			out <- 125
			return
		}
		out <- res.StatusCode
	}()
	return out
}

// signalNames are the signals' names the engine knows (docker's map for
// this platform; the engine reads names, whose numbers differ on Linux).
var signalNames = map[syscall.Signal]string{
	syscall.SIGABRT: "ABRT", syscall.SIGALRM: "ALRM", syscall.SIGBUS: "BUS", syscall.SIGCONT: "CONT",
	syscall.SIGFPE: "FPE", syscall.SIGHUP: "HUP", syscall.SIGILL: "ILL", syscall.SIGINT: "INT", syscall.SIGIO: "IO",
	syscall.SIGKILL: "KILL", syscall.SIGPROF: "PROF", syscall.SIGQUIT: "QUIT", syscall.SIGSEGV: "SEGV",
	syscall.SIGSTOP: "STOP", syscall.SIGSYS: "SYS", syscall.SIGTERM: "TERM", syscall.SIGTRAP: "TRAP",
	syscall.SIGTSTP: "TSTP", syscall.SIGTTIN: "TTIN", syscall.SIGTTOU: "TTOU", syscall.SIGUSR1: "USR1",
	syscall.SIGUSR2: "USR2", syscall.SIGVTALRM: "VTALRM", syscall.SIGWINCH: "WINCH", syscall.SIGXCPU: "XCPU",
	syscall.SIGXFSZ: "XFSZ",
}

// forwardSignals sends every signal this process receives to the
// container by name, as docker's --sig-proxy does (not SIGCHLD, SIGPIPE
// or the Go runtime's SIGURG).
func (c *CLI) forwardSignals(ctx context.Context, client *engine.Client, id string) func() {
	ch := make(chan os.Signal, 128)
	signal.Notify(ch)
	var once sync.Once
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case s := <-ch:
				sig, ok := s.(syscall.Signal)
				if !ok || sig == syscall.SIGCHLD || sig == syscall.SIGPIPE || sig == syscall.SIGURG {
					continue
				}
				name, ok := signalNames[sig]
				if !ok {
					continue
				}
				q := url.Values{}
				q.Set("signal", name)
				_ = client.JSON(ctx, "POST", "/containers/"+id+"/kill", q, nil, nil)
			}
		}
	}()
	return func() {
		once.Do(func() {
			signal.Stop(ch)
			close(stop)
		})
	}
}

// monitorTTY keeps the remote terminal the size of this one: now (retried
// briefly, as docker does, while a fresh process starts) and on SIGWINCH.
func (c *CLI) monitorTTY(ctx context.Context, client *engine.Client, resizePath string) (stop func()) {
	resize := func() error {
		rows, cols := stream.Size(c.streams.Out)
		if rows == 0 && cols == 0 {
			return nil
		}
		q := url.Values{}
		q.Set("h", strconv.Itoa(rows))
		q.Set("w", strconv.Itoa(cols))
		return client.JSON(ctx, "POST", resizePath, q, nil, nil)
	}
	done := make(chan struct{})
	if err := resize(); err != nil {
		go func() {
			var err error
			for retry := range 10 {
				select {
				case <-done:
					return
				case <-time.After(time.Duration(retry+1) * 10 * time.Millisecond):
				}
				if err = resize(); err == nil {
					break
				}
			}
			if err != nil {
				fmt.Fprintln(c.streams.Err, "failed to resize tty, using default size")
			}
		}()
	}
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	go func() {
		for {
			select {
			case <-ch:
				_ = resize()
			case <-done:
				return
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			signal.Stop(ch)
			close(done)
		})
	}
}

// run.

func (c *CLI) runContainer(ctx context.Context, client *engine.Client, o *containerOptions, req *createRequest) error {
	if !o.detach {
		if req.AttachStdin && req.Tty && !stream.IsTerminal(c.streams.In) {
			return errors.New("cannot attach stdin to a TTY-enabled container because stdin is not a terminal")
		}
	} else {
		if len(o.attach) > 0 {
			return errors.New("conflicting options: cannot specify both --attach and --detach")
		}
		req.AttachStdin, req.AttachStdout, req.AttachStderr, req.StdinOnce = false, false, false, false
	}
	keys := c.detachKeys(o.detachKeys)
	if err := validateDetachKeys(o.detachKeys); err != nil {
		return err
	}
	id, err := c.createContainer(ctx, client, o, req)
	if err != nil {
		return runStatusError(err)
	}
	if o.sigProxy {
		stop := c.forwardSignals(ctx, client, id)
		defer stop()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	attach := req.AttachStdin || req.AttachStdout || req.AttachStderr
	if !attach {
		// docker prints a detached container's ID before starting it.
		fmt.Fprintln(c.streams.Out, id)
	}
	var streamDone chan error
	if attach {
		conn, br, err := client.Hijack(ctx, "POST", "/containers/"+id+"/attach",
			attachQuery(req.AttachStdin, req.AttachStdout, req.AttachStderr, keys), nil)
		if err != nil {
			return err
		}
		defer conn.Close()
		s := streamer{conn: conn, br: br, tty: req.Tty, detachKeys: keys}
		if req.AttachStdin {
			s.in = c.streams.In
		}
		if req.AttachStdout {
			s.out = c.streams.Out
		}
		if req.AttachStderr {
			s.errW = c.streams.Err
			if req.Tty {
				s.errW = c.streams.Out
			}
		}
		streamDone = make(chan error, 1)
		go func() { streamDone <- c.streamHijacked(ctx, s) }()
	}
	condition := "next-exit"
	if o.rm {
		condition = "removed"
	}
	status := c.waitStatus(context.WithoutCancel(ctx), client, id, condition)
	if err := client.JSON(ctx, "POST", "/containers/"+id+"/start", nil, nil, nil); err != nil {
		if attach {
			cancel()
			<-streamDone
		}
		if o.rm {
			<-status
		}
		return runStatusError(err)
	}
	if !attach {
		return nil
	}
	if req.Tty && stream.IsTerminal(c.streams.Out) {
		defer c.monitorTTY(ctx, client, "/containers/"+id+"/resize")()
	}
	select {
	case err := <-streamDone:
		if err != nil {
			if errors.Is(err, errDetached) {
				return nil
			}
			return err
		}
		if code := <-status; code != 0 {
			return &StatusError{Code: code}
		}
	case code := <-status:
		if !req.AttachStdout && !req.AttachStderr {
			cancel()
		}
		<-streamDone
		if code != 0 {
			return &StatusError{Code: code}
		}
	}
	return nil
}

// containerState is what attach and start read of a container.
type containerState struct {
	ID    string `json:"Id"`
	State struct {
		Running, Paused, Restarting bool
	}
	Config struct {
		Tty, OpenStdin bool
	}
	HostConfig struct {
		AutoRemove bool
	}
}

func (c *CLI) attachCommand(name string) *cobra.Command {
	var noStdin, sigProxy bool
	var keysFlag string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] CONTAINER",
		Short: "Attach local standard input, output, and error streams to a running container",
		Args:  exactly(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			keys := c.detachKeys(keysFlag)
			if err := validateDetachKeys(keys); err != nil {
				return err
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			ctx = context.WithoutCancel(ctx)
			ref := args[0]
			// docker asks for the exit first and reads it only at the end.
			type outcome struct {
				code int
				err  error
			}
			status := make(chan outcome, 1)
			// The engine answers a wait's headers at once; its body comes
			// at the exit.
			resp, waitErr := client.Request(ctx, "POST", "/containers/"+ref+"/wait", nil, nil, nil)
			go func() {
				if waitErr != nil {
					status <- outcome{err: waitErr}
					return
				}
				defer resp.Body.Close()
				var res struct {
					StatusCode int
					Error      *struct{ Message string }
				}
				if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
					status <- outcome{err: err}
					return
				}
				if res.Error != nil && res.Error.Message != "" {
					status <- outcome{err: errors.New(res.Error.Message)}
					return
				}
				status <- outcome{code: res.StatusCode}
			}()
			check := func() (containerState, error) {
				var st containerState
				if err := client.GetJSON(ctx, "/containers/"+ref+"/json", nil, &st); err != nil {
					return st, err
				}
				switch {
				case !st.State.Running:
					return st, errors.New("cannot attach to a stopped container, start it first")
				case st.State.Paused:
					return st, errors.New("cannot attach to a paused container, unpause it first")
				case st.State.Restarting:
					return st, errors.New("cannot attach to a restarting container, wait until it is running")
				}
				return st, nil
			}
			st, err := check()
			if err != nil {
				return err
			}
			if !noStdin && st.Config.Tty && !stream.IsTerminal(c.streams.In) {
				return errors.New("cannot attach stdin to a TTY-enabled container because stdin is not a terminal")
			}
			stdin := !noStdin && st.Config.OpenStdin
			if sigProxy && !st.Config.Tty {
				stop := c.forwardSignals(ctx, client, ref)
				defer stop()
			}
			conn, br, err := client.Hijack(ctx, "POST", "/containers/"+ref+"/attach", attachQuery(stdin, true, true, keys), nil)
			if err != nil {
				return err
			}
			defer conn.Close()
			if _, err := check(); err != nil {
				return err
			}
			if st.Config.Tty && stream.IsTerminal(c.streams.Out) {
				defer c.monitorTTY(ctx, client, "/containers/"+ref+"/resize")()
			}
			s := streamer{conn: conn, br: br, tty: st.Config.Tty, detachKeys: keys, out: c.streams.Out, errW: c.streams.Err}
			if stdin {
				s.in = c.streams.In
			}
			if err := c.streamHijacked(ctx, s); err != nil && !errors.Is(err, context.Canceled) {
				return err
			}
			res := <-status
			if res.err != nil {
				return res.err
			}
			if res.code != 0 {
				return &StatusError{Code: res.code}
			}
			return nil
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&keysFlag, "detach-keys", "", "Override the key sequence for detaching a container")
	fl.BoolVar(&noStdin, "no-stdin", false, "Do not attach STDIN")
	fl.BoolVar(&sigProxy, "sig-proxy", true, "Proxy all received signals to the process")
	return cmd
}

func (c *CLI) startCommand(name string) *cobra.Command {
	var attach, interactive bool
	var keysFlag, checkpoint, checkpointDir string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] CONTAINER [CONTAINER...]",
		Short: "Start one or more stopped containers",
		Args:  requireArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			keys := c.detachKeys(keysFlag)
			if err := validateDetachKeys(keys); err != nil {
				return err
			}
			if checkpoint != "" || checkpointDir != "" {
				return &StatusError{Status: "micropod docker: `docker start --checkpoint` is not available: " +
					"Micropod engines do not checkpoint containers", Code: exitFailure}
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			if !attach && !interactive {
				var failed []string
				for _, ctr := range args {
					if err := client.JSON(ctx, "POST", "/containers/"+ctr+"/start", nil, nil, nil); err != nil {
						fmt.Fprintln(c.streams.Err, err)
						failed = append(failed, ctr)
						continue
					}
					fmt.Fprintln(c.streams.Out, ctr)
				}
				if len(failed) > 0 {
					return errors.New("failed to start containers: " + strings.Join(failed, ", "))
				}
				return nil
			}
			if len(args) > 1 {
				return errors.New("you cannot start and attach multiple containers at once")
			}
			ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			defer cancel()
			var st containerState
			if err := client.GetJSON(ctx, "/containers/"+args[0]+"/json", nil, &st); err != nil {
				return err
			}
			if !st.Config.Tty {
				stop := c.forwardSignals(ctx, client, st.ID)
				defer stop()
			}
			stdin := interactive && st.Config.OpenStdin
			conn, br, err := client.Hijack(ctx, "POST", "/containers/"+st.ID+"/attach", attachQuery(stdin, true, true, keys), nil)
			if err != nil {
				return err
			}
			defer conn.Close()
			s := streamer{conn: conn, br: br, tty: st.Config.Tty, detachKeys: keys, out: c.streams.Out, errW: c.streams.Err}
			if stdin {
				s.in = c.streams.In
			}
			streamDone := make(chan error, 1)
			go func() { streamDone <- c.streamHijacked(ctx, s) }()
			condition := "next-exit"
			if st.HostConfig.AutoRemove {
				condition = "removed"
			}
			status := c.waitStatus(ctx, client, st.ID, condition)
			if err := client.JSON(ctx, "POST", "/containers/"+st.ID+"/start", nil, nil, nil); err != nil {
				cancel()
				<-streamDone
				if st.HostConfig.AutoRemove {
					<-status
				}
				return err
			}
			if st.Config.Tty && stream.IsTerminal(c.streams.Out) {
				defer c.monitorTTY(ctx, client, "/containers/"+st.ID+"/resize")()
			}
			if err := <-streamDone; err != nil {
				if errors.Is(err, errDetached) {
					return nil
				}
				return err
			}
			if code := <-status; code != 0 {
				return &StatusError{Code: code}
			}
			return nil
		},
	}
	fl := cmd.Flags()
	fl.BoolVarP(&attach, "attach", "a", false, "Attach STDOUT/STDERR and forward signals")
	fl.BoolVarP(&interactive, "interactive", "i", false, "Attach container's STDIN")
	fl.StringVar(&keysFlag, "detach-keys", "", "Override the key sequence for detaching a container")
	fl.StringVar(&checkpoint, "checkpoint", "", "Restore from this checkpoint")
	fl.StringVar(&checkpointDir, "checkpoint-dir", "", "Use a custom checkpoint storage directory")
	_ = fl.MarkHidden("checkpoint")
	_ = fl.MarkHidden("checkpoint-dir")
	return cmd
}

func (c *CLI) execCommand(name string) *cobra.Command {
	var detach, interactive, tty, privileged bool
	var env, envFile []string
	var workdir, user, keysFlag string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] CONTAINER COMMAND [ARG...]",
		Short: "Execute a command in a running container",
		Args:  requireArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			ctx = context.WithoutCancel(ctx)
			envs, err := envList(envFile, env)
			if err != nil {
				return err
			}
			attachStdin := !detach && interactive
			keys := c.detachKeys(keysFlag)
			if err := validateDetachKeys(keysFlag); err != nil {
				return err
			}
			if err := client.JSON(ctx, "GET", "/containers/"+args[0]+"/json", nil, nil, nil); err != nil {
				return err
			}
			if !detach && attachStdin && tty && !stream.IsTerminal(c.streams.In) {
				return errors.New("cannot attach stdin to a TTY-enabled container because stdin is not a terminal")
			}
			var console *[2]uint
			if tty {
				if rows, cols := stream.Size(c.streams.Out); rows != 0 || cols != 0 {
					console = &[2]uint{uint(rows), uint(cols)}
				}
			}
			create := map[string]any{
				"User": user, "Privileged": privileged, "Tty": tty, "AttachStdin": attachStdin,
				"AttachStderr": !detach, "AttachStdout": !detach, "DetachKeys": keys, "Env": envs, "WorkingDir": workdir,
				"Cmd": args[1:],
			}
			if console != nil {
				create["ConsoleSize"] = console
			}
			var created struct {
				ID string `json:"Id"`
			}
			if err := client.JSON(ctx, "POST", "/containers/"+args[0]+"/exec", nil, create, &created); err != nil {
				return err
			}
			if created.ID == "" {
				return errors.New("exec ID empty")
			}
			start := map[string]any{"Detach": detach, "Tty": tty}
			if console != nil {
				start["ConsoleSize"] = console
			}
			if detach {
				return client.JSON(ctx, "POST", "/exec/"+created.ID+"/start", nil, start, nil)
			}
			conn, br, err := client.Hijack(ctx, "POST", "/exec/"+created.ID+"/start", nil, start)
			if err != nil {
				return err
			}
			defer conn.Close()
			s := streamer{conn: conn, br: br, tty: tty, detachKeys: keys, out: c.streams.Out, errW: c.streams.Err}
			if tty {
				s.errW = c.streams.Out
			}
			if attachStdin {
				s.in = c.streams.In
			}
			done := make(chan error, 1)
			go func() { done <- c.streamHijacked(ctx, s) }()
			if tty && stream.IsTerminal(c.streams.In) {
				defer c.monitorTTY(ctx, client, "/exec/"+created.ID+"/resize")()
			}
			if err := <-done; err != nil {
				return err
			}
			var inspect struct{ ExitCode int }
			if err := client.GetJSON(ctx, "/exec/"+created.ID+"/json", nil, &inspect); err != nil {
				return err
			}
			if inspect.ExitCode != 0 {
				return &StatusError{Code: inspect.ExitCode}
			}
			return nil
		},
	}
	fl := cmd.Flags()
	fl.SetInterspersed(false)
	fl.BoolVarP(&detach, "detach", "d", false, "Detached mode: run command in the background")
	fl.StringVar(&keysFlag, "detach-keys", "", "Override the key sequence for detaching a container")
	fl.StringArrayVarP(&env, "env", "e", nil, "Set environment variables")
	fl.StringArrayVar(&envFile, "env-file", nil, "Read in a file of environment variables")
	fl.BoolVarP(&interactive, "interactive", "i", false, "Keep STDIN open even if not attached")
	fl.BoolVar(&privileged, "privileged", false, "Give extended privileges to the command")
	fl.BoolVarP(&tty, "tty", "t", false, "Allocate a pseudo-TTY")
	fl.StringVarP(&user, "user", "u", "", "Username or UID (format: \"<name|uid>[:<group|gid>]\")")
	fl.StringVarP(&workdir, "workdir", "w", "", "Working directory inside the container")
	return cmd
}

// envList is docker's ReadKVEnvStrings: the env files' entries, then the
// -e values (a bare name with this environment's value when it is set).
func envList(files, values []string) ([]string, error) {
	var envs []string
	for _, f := range files {
		lines, err := opts.EnvFile(f, os.LookupEnv)
		if err != nil {
			return nil, err
		}
		envs = append(envs, lines...)
	}
	for _, e := range values {
		if !strings.Contains(e, "=") {
			if v, ok := os.LookupEnv(e); ok {
				e += "=" + v
			}
		}
		envs = append(envs, e)
	}
	return envs, nil
}
