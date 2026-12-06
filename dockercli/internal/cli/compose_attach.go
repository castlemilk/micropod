package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/compose-spec/compose-go/v2/types"

	"github.com/castlemilk/micropod/dockercli/internal/compose"
	"github.com/castlemilk/micropod/dockercli/internal/engine"
	"github.com/castlemilk/micropod/dockercli/internal/stream"
)

type attachOptions struct {
	abortOnExit bool
	// abortOnFailure stops all at the first exit with a failure.
	abortOnFailure bool
	exitCodeFrom   string
	noPrefix       bool
	timeout        *int
}

// composeAttached is `up` without -d, as docker compose runs it: every
// container created first, then attached ("Attaching to …"), the engine's
// events followed from its time, every service started in order, each
// container's output shown with its prefix and its exit said, until all
// have exited, or (--abort-on-container-exit) the first has and the rest
// are stopped, or Ctrl-C stops them all.
func (c *CLI) composeAttached(ctx context.Context, s *compose.Service, client *engine.Client, p *types.Project,
	o compose.UpOptions, a attachOptions) error {
	start := o
	start.NoStart = true
	if err := s.Up(ctx, p, start); err != nil {
		return err
	}
	names := o.Services
	if len(names) == 0 {
		names = p.ServiceNames()
	}
	list, err := s.List(ctx, p.Name, true, true)
	if err != nil {
		return err
	}
	list = slices.DeleteFunc(list, func(ct compose.Container) bool { return !slices.Contains(names, ct.Service()) })
	slices.SortStableFunc(list, func(x, y compose.Container) int { return strings.Compare(shortName(x), shortName(y)) })
	width := 0
	for _, ct := range list {
		width = max(width, len(shortName(ct)))
	}
	var mu sync.Mutex
	var shown []string
	var streams sync.WaitGroup
	for _, ct := range list {
		var inspect struct{ Config struct{ Tty bool } }
		if err := client.GetJSON(ctx, "/containers/"+ct.ID+"/json", nil, &inspect); err != nil {
			return err
		}
		conn, br, err := client.Hijack(ctx, "POST", "/containers/"+ct.ID+"/attach",
			url.Values{"stream": {"1"}, "stdout": {"1"}, "stderr": {"1"}}, nil)
		if err != nil {
			return err
		}
		prefix := ""
		if !a.noPrefix {
			prefix = fmt.Sprintf("%-*s| ", width+2, shortName(ct))
		}
		out := &prefixWriter{mu: &mu, out: c.streams.Out, prefix: prefix}
		streams.Add(1)
		go func() {
			defer streams.Done()
			defer conn.Close()
			if inspect.Config.Tty {
				_, _ = bufio.NewReader(br).WriteTo(out)
			} else {
				_ = stream.Demux(out, out, br)
			}
			out.flush()
		}()
		shown = append(shown, shortName(ct))
	}
	fmt.Fprintf(c.streams.Out, "Attaching to %s\n", strings.Join(shown, ", "))
	var info struct{ SystemTime string }
	if err := client.GetJSON(ctx, "/info", nil, &info); err != nil {
		return err
	}
	since := ""
	if t, err := time.Parse(time.RFC3339Nano, info.SystemTime); err == nil {
		since = strconv.FormatInt(t.Unix(), 10) + "." + fmt.Sprintf("%09d", t.Nanosecond())
	}
	filters, _ := json.Marshal(map[string]map[string]bool{
		"label": {compose.ProjectLabel + "=" + p.Name: true, compose.OneoffLabel + "=False": true},
		"type":  {"container": true},
	})
	evCtx, stopEvents := context.WithCancel(ctx)
	defer stopEvents()
	resp, err := client.Get(evCtx, "/events", url.Values{"filters": {string(filters)}, "since": {since}})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dies := make(chan string, len(list)*2)
	go func() {
		dec := json.NewDecoder(resp.Body)
		for {
			var ev struct {
				Action string
				Actor  struct{ ID string }
			}
			if dec.Decode(&ev) != nil {
				close(dies)
				return
			}
			if ev.Action == "die" {
				dies <- ev.Actor.ID
			}
		}
	}()
	if err := s.StartCreated(ctx, p, names); err != nil {
		return err
	}
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(interrupted)
	running := map[string]compose.Container{}
	for _, ct := range list {
		running[ct.ID] = ct
	}
	exitCode := 0
	// The stop (on an exit with --abort-on-container-exit, or a first
	// Ctrl+C) runs in the background, so that a second Ctrl+C can kill
	// what it is still stopping, and a third leave at once, as docker
	// compose's up does.
	signals := 0
	stopping := false
	stopDone := make(chan struct{})
	stopAll := func() {
		if stopping {
			return
		}
		stopping = true
		go func() {
			defer close(stopDone)
			_ = s.Lifecycle(context.WithoutCancel(ctx), p, nil, "stop", timeoutQuery(a.timeout), compose.LifecycleOptions{})
		}()
	}
	interrupt := func() error {
		signals++
		switch signals {
		case 1:
			s.Progress.Event(compose.Event{ID: "Compose", Text: "Stopping",
				Details: "Gracefully Stopping... press Ctrl+C again to force"})
			stopAll()
		case 2:
			go func() {
				_ = s.Lifecycle(context.WithoutCancel(ctx), p, nil, "kill", url.Values{"signal": {"SIGKILL"}},
					compose.LifecycleOptions{})
			}()
		default:
			return &StatusError{Code: 130}
		}
		return nil
	}
loop:
	for len(running) > 0 {
		select {
		case id, ok := <-dies:
			if !ok {
				break loop
			}
			ct, mine := running[id]
			if !mine {
				continue
			}
			delete(running, id)
			var inspect struct{ State struct{ ExitCode int } }
			if err := client.GetJSON(ctx, "/containers/"+id+"/json", nil, &inspect); err != nil {
				return err
			}
			mu.Lock()
			fmt.Fprintf(c.streams.Out, "\r\x1b[K%s exited with code %d\n", shortName(ct), inspect.State.ExitCode)
			mu.Unlock()
			if a.exitCodeFrom != "" && ct.Service() == a.exitCodeFrom {
				exitCode = inspect.State.ExitCode
			}
			if (a.abortOnExit || a.abortOnFailure && inspect.State.ExitCode != 0) && !stopping && signals == 0 {
				if a.exitCodeFrom == "" {
					exitCode = inspect.State.ExitCode
				}
				s.Progress.Event(compose.Event{ID: "Compose", Text: "Stopping", Details: "Aborting on container exit..."})
				stopAll()
			}
		case <-stopDone:
			break loop
		case <-interrupted:
			if err := interrupt(); err != nil {
				return err
			}
		}
	}
	// A stop still under way is waited for (a Ctrl+C still kills it, or
	// leaves).
	for stopping {
		select {
		case <-stopDone:
			stopping = false
		case <-interrupted:
			if err := interrupt(); err != nil {
				return err
			}
		}
	}
	streams.Wait()
	if signals > 0 {
		return &StatusError{Code: 130}
	}
	if exitCode != 0 {
		return &StatusError{Code: exitCode}
	}
	return nil
}

func timeoutQuery(t *int) url.Values {
	q := url.Values{}
	if t != nil {
		q.Set("t", strconv.Itoa(*t))
	}
	return q
}
