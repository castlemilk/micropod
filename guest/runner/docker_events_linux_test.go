package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestDockerEventsRouteFiltersComposeActorHistory(t *testing.T) {
	t.Parallel()
	engine := &dockerEngine{}
	label := "com.docker.compose.project"
	first := &dockerContainer{dockerRecord: dockerRecord{
		ID: "28bac33ee499", Name: "fixture-app-1",
		Config: dockerConfig{Image: "alpine:3.23", Labels: map[string]string{label: "fixture", "com.docker.compose.service": "app"}},
	}}
	engine.containerEvent(first, "create", nil)
	engine.containerEvent(first, "start", nil)
	first.Config.Labels[label] = "unrelated"
	engine.containerEvent(first, "start", nil)
	for _, filter := range []string{
		`{"type":["container"],"container":["other","28ba"],"event":["start"],"label":["com.docker.compose.project=fixture","com.docker.compose.service"],"scope":["local"],"image":["alpine"]}`,
		`{"type":{"container":true,"image":false},"container":{"fixture-app":true},"event":{"start":true},"label":{"com.docker.compose.project=fixture":true}}`,
	} {
		query := url.Values{"filters": {filter}, "until": {time.Now().UTC().Format(time.RFC3339Nano)}}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1.47/events?"+query.Encode(), nil))
		decoder := json.NewDecoder(w.Body)
		var event dockerEvent
		if err := decoder.Decode(&event); err != nil || w.Code != 200 {
			t.Fatalf("filtered events returned status %d, %v", w.Code, err)
		}
		if event.Type != "container" || event.Scope != "local" || event.Action != "start" || event.Status != "start" ||
			event.Actor.ID != first.ID || event.ID != first.ID || event.From != "alpine:3.23" ||
			event.Actor.Attributes["name"] != first.Name || event.Actor.Attributes[label] != "fixture" ||
			event.TimeNano == 0 || event.TimeNano/1e9 != event.Time {
			t.Fatalf("invalid container event: %+v", event)
		}
		if err := decoder.Decode(&event); !errors.Is(err, io.EOF) {
			t.Fatalf("filtered stream did not close after one matching event: %v", err)
		}
	}
	for _, path := range []string{"?since=bad", "?until=bad", "?since=20&until=10", "?filters=invalid", "?filters=%zz"} {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events"+path, nil))
		if w.Code != 400 || engine.events.subscribers() != 0 {
			t.Fatalf("invalid query %s returned %d with %d subscribers", path, w.Code, engine.events.subscribers())
		}
	}
	if _, err := engine.events.subscribe("", false, true); err != nil {
		t.Fatal(err)
	}
	defer engine.events.unsubscribe("")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1.47/info", nil))
	var info struct{ NEventsListener int }
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil || info.NEventsListener != 1 {
		t.Fatalf("/info listeners = %+v, %v", info, err)
	}
}

func TestDockerKillPublishesOnlyAnAcknowledgedRequest(t *testing.T) {
	t.Parallel()
	for _, rpcErr := range []error{nil, errors.New("CRI failed to kill")} {
		name := "acknowledged"
		if rpcErr != nil {
			name = "failed"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			requested, acknowledge := make(chan struct{}), make(chan struct{})
			runtime := dockerStopRuntime{stop: func(ctx context.Context, req *cri.StopContainerRequest) (*cri.StopContainerResponse, error) {
				if req.ContainerId != "runtime-id" || req.Timeout != 0 {
					return nil, errors.New("kill did not target the correct process and grace")
				}
				close(requested)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-acknowledge:
					return &cri.StopContainerResponse{}, rpcErr
				}
			}}
			engine := &dockerEngine{node: node{runtime: runtime}}
			c := &dockerContainer{dockerRecord: dockerRecord{ID: "docker-id", Phase: "running", RuntimeID: "runtime-id"}, changed: make(chan struct{})}
			cursor, err := engine.events.subscribe("", false, true)
			if err != nil {
				t.Fatal(err)
			}
			defer engine.events.unsubscribe("")
			done := make(chan error, 1)
			go func() { done <- engine.stop(ctx, c, 0, "kill") }()
			select {
			case <-requested:
			case err := <-done:
				t.Fatalf("no kill request reached CRI: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			engine.mu.Lock()
			ack := c.killEventDone
			engine.mu.Unlock()
			if ack == nil {
				t.Fatal("exit acknowledgement was missing during kill")
			}
			if event, ok, _ := engine.events.read(&cursor); ok {
				t.Fatalf("kill event escaped before CRI acknowledged it: %+v", event)
			}
			close(acknowledge)
			select {
			case <-ack:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			event, exists, _ := engine.events.read(&cursor)
			if rpcErr == nil {
				if !exists || event.Action != "kill" || event.Actor.Attributes["signal"] != "9" {
					t.Fatalf("kill acknowledgement did not first publish event: %+v", event)
				}
				engine.mu.Lock()
				c.Exits++
				c.Phase, c.RuntimeID = "exited", ""
				c.signal()
				engine.mu.Unlock()
			} else if exists {
				t.Fatalf("failed kill produced a lifecycle event: %+v", event)
			}
			select {
			case err := <-done:
				if !errors.Is(err, rpcErr) {
					t.Fatalf("kill returned %v, want %v", err, rpcErr)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

// Compose's foreground `up` (v5) reads the daemon's clock from /info and
// subscribes to the project's container events from it, then counts each
// container out by its die event's exitCode. The clock is the one the
// events are stamped with; an event before it is not replayed, every one
// after it is, through either spelling of since the Docker client sends.
func TestComposeForegroundSubscribesFromTheDaemonClock(t *testing.T) {
	t.Parallel()
	engine := &dockerEngine{}
	server := httptest.NewServer(engine)
	t.Cleanup(server.Close)
	project := func(name, service string) *dockerContainer {
		return &dockerContainer{dockerRecord: dockerRecord{ID: name + "0123456789", Name: name,
			Config: dockerConfig{Image: "alpine:3.20", Labels: map[string]string{
				"com.docker.compose.project": "demo", "com.docker.compose.service": service}}}}
	}
	app, worker := project("demo-app-1", "app"), project("demo-worker-1", "worker")
	other := &dockerContainer{dockerRecord: dockerRecord{ID: "other0123456789", Name: "other",
		Config: dockerConfig{Image: "alpine:3.20", Labels: map[string]string{"com.docker.compose.project": "other"}}}}
	engine.mu.Lock()
	engine.containerEvent(app, "create", nil)
	engine.mu.Unlock()
	time.Sleep(2 * time.Millisecond)

	res, err := http.Get(server.URL + "/v1.47/info")
	if err != nil {
		t.Fatal(err)
	}
	var info struct{ SystemTime string }
	err = json.NewDecoder(res.Body).Decode(&info)
	res.Body.Close()
	clock, parseErr := time.Parse(time.RFC3339Nano, info.SystemTime)
	if err != nil || parseErr != nil || time.Since(clock).Abs() > 10*time.Second {
		t.Fatalf("/info SystemTime %q: %v %v", info.SystemTime, err, parseErr)
	}
	filters := `{"type":["container"],"label":["com.docker.compose.project=demo"]}`
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// The Docker client sends since as seconds.nanoseconds; a raw client the
	// RFC 3339 time itself.
	var decoders []*json.Decoder
	for _, since := range []string{fmt.Sprintf("%d.%09d", clock.Unix(), clock.Nanosecond()), info.SystemTime} {
		query := url.Values{"since": {since}, "filters": {filters}}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/v1.47/events?"+query.Encode(), nil)
		stream, err := http.DefaultClient.Do(req)
		if err != nil || stream.StatusCode != 200 {
			t.Fatalf("events since %s: %v %v", since, stream, err)
		}
		defer stream.Body.Close()
		decoders = append(decoders, json.NewDecoder(stream.Body))
	}
	engine.mu.Lock()
	engine.containerEvent(app, "start", nil)
	engine.containerEvent(other, "die", map[string]string{"exitCode": "9"})
	engine.containerEvent(worker, "start", nil)
	engine.containerEvent(app, "die", map[string]string{"exitCode": "3", "execDuration": "1"})
	engine.mu.Unlock()
	// The create before the clock is not replayed, the other project's die
	// is filtered out, and the die says how the container ended.
	want := []string{"demo-app-1 start ", "demo-worker-1 start ", "demo-app-1 die 3"}
	for i, decoder := range decoders {
		var got []string
		for len(got) < len(want) {
			var event dockerEvent
			if err := decoder.Decode(&event); err != nil {
				t.Fatalf("stream %d after %v: %v", i, got, err)
			}
			if event.TimeNano < clock.UnixNano() || event.Time != event.TimeNano/1e9 || event.Scope != "local" ||
				event.Type != "container" || event.Actor.ID != event.ID || event.Actor.Attributes["com.docker.compose.service"] == "" {
				t.Fatalf("stream %d: event %+v", i, event)
			}
			got = append(got, event.Actor.Attributes["name"]+" "+event.Action+" "+event.Actor.Attributes["exitCode"])
		}
		if !slices.Equal(got, want) {
			t.Fatalf("stream %d: events %v, want %v", i, got, want)
		}
	}
}

// GET /events counts a stream against the request's owner: the family its
// header names on the machine's socket, a delegated socket's owner, and its
// refusal (503) names the job's limit.
func TestDockerEventStreamsCountAgainstTheRequestsOwner(t *testing.T) {
	t.Parallel()
	engine := &dockerEngine{}
	owner := strings.Repeat("a", 64)
	for _, key := range []string{"family job-b", "viewer " + owner} {
		for range dockerEventStreamsPerOwner {
			if _, err := engine.events.subscribe(key, false, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A finite replay: the stream answers and closes.
	replay := "/v1.47/events?since=1&until=2"
	get := func(family string, viewer string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, replay, nil)
		if family != "" {
			r.Header.Set(familyHeader, family)
		}
		if viewer != "" {
			r = r.WithContext(withViewer(r.Context(), viewer))
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		return w
	}
	for _, tc := range []struct{ family, viewer string }{{"job-b", ""}, {"", owner}} {
		if w := get(tc.family, tc.viewer); w.Code != http.StatusServiceUnavailable ||
			!strings.Contains(w.Body.String(), "too many active Docker event streams: this job has 16 open, the most one job may have") {
			t.Fatalf("a stream of %+v past its share: %d %s", tc, w.Code, w.Body)
		}
	}
	for _, tc := range []struct{ family, viewer string }{{"job-c", ""}, {"", ""}, {"", strings.Repeat("b", 64)}} {
		if w := get(tc.family, tc.viewer); w.Code != http.StatusOK {
			t.Fatalf("a stream of %+v: %d %s", tc, w.Code, w.Body)
		}
	}
	if n := engine.events.subscribers(); n != 2*dockerEventStreamsPerOwner {
		t.Fatalf("%d streams open after the replays, want %d", n, 2*dockerEventStreamsPerOwner)
	}
}
