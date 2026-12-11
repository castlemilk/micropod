package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	dockerEventHistorySize  = 2048
	dockerEventHistoryBytes = 8 << 20
	dockerEventWriteTimeout = 5 * time.Second
)

// The event streams open at once are bounded for each owner (requestOwner:
// a delegated socket's owner, the family a request on the machine's socket
// names, or the machine's own requests, ""), so one job holding streams open
// cannot keep every other job's compose and Testcontainers watchers out: 16
// a job, and dockerEventJobStreams for all the jobs together. The machine's
// own requests have a share of their own outside the jobs' (what the whole
// engine allowed before the shares), so jobs that fill theirs leave the
// Mac's own tools theirs. The engine serves dockerEventStreamLimit at most.
const (
	dockerEventStreamsPerOwner     = 16
	dockerEventJobStreams          = 256
	dockerEventStreamsMachineShare = 64
	dockerEventStreamLimit         = dockerEventJobStreams + dockerEventStreamsMachineShare
)

var errDockerEventStreamLimit = errors.New("too many active Docker event streams")

// dockerEventStreamShare is how many streams owner may hold open.
func dockerEventStreamShare(owner string) int {
	if owner == "" {
		return dockerEventStreamsMachineShare
	}
	return dockerEventStreamsPerOwner
}

type dockerEventActor struct {
	ID         string
	Attributes map[string]string
}

type dockerEvent struct {
	Type     string
	Action   string
	Actor    dockerEventActor
	Scope    string `json:"scope"`
	Time     int64  `json:"time"`
	TimeNano int64  `json:"timeNano"`
	// API versions supported by the native endpoint also carry these fields.
	Status string `json:"status"`
	ID     string `json:"id"`
	From   string `json:"from,omitempty"`
	// family is the container that answers for the actor on a delegated
	// socket (dockerContainer.family); "" for an event no container owns.
	family string
}

type dockerEventQuery struct {
	since, until time.Time
	match        func(dockerEvent) bool
}

func matchesDockerEventAction(action string, values []string) bool {
	if slices.ContainsFunc(values, func(value string) bool {
		return value == "exec_create" || value == "exec_start" || value == "health_status"
	}) {
		return slices.ContainsFunc(values, func(value string) bool { return strings.HasPrefix(action, value) })
	}
	return slices.Contains(values, action)
}

func dockerExecEventAction(action string, cmd []string) string {
	// Docker includes a space after the executable even for an empty argv tail.
	return action + ": " + cmd[0] + " " + strings.Join(cmd[1:], " ")
}

func parseDockerEventTime(value string) (time.Time, error) {
	if value == "" || value == "-1" {
		return time.Time{}, nil
	}
	if timestamp, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return timestamp, nil
	}
	whole, fraction, fractional := strings.Cut(value, ".")
	seconds, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || seconds < -62135596800 || seconds > 253402300799 {
		return time.Time{}, fmt.Errorf("invalid event timestamp %q", value)
	}
	var nanos int64
	if fractional {
		if fraction == "" || strings.ContainsFunc(fraction, func(r rune) bool { return r < '0' || r > '9' }) {
			return time.Time{}, fmt.Errorf("invalid event timestamp %q", value)
		}
		// The Engine API accepts fractional seconds and truncates beyond nanoseconds.
		const zeros = "000000000"
		fraction = fraction[:min(len(fraction), len(zeros))]
		nanos, _ = strconv.ParseInt(fraction+zeros[len(fraction):], 10, 64)
	}
	return time.Unix(seconds, nanos), nil
}

func (q dockerEventQuery) includes(event dockerEvent) bool {
	when := time.Unix(0, event.TimeNano)
	return !when.Before(q.since) && (q.until.IsZero() || !when.After(q.until)) &&
		(q.match == nil || q.match(event))
}

type dockerEventEntry struct {
	event dockerEvent
	bytes int
}

// The event log owns its history and never waits for a client. Each client
// holds a position instead of its own queue. A client that falls behind the
// retained history sees EOF and can reconnect with its last timestamp.
type dockerEventLog struct {
	mu          sync.Mutex
	history     [dockerEventHistorySize]dockerEventEntry
	first, next uint64
	bytes       int
	readers     int
	// owners counts each owner's open streams (dockerEventStreamShare);
	// refused the streams refused, by the limit met ("owner", "jobs").
	owners  map[string]int
	refused map[string]uint64
	changed chan struct{}
}

func (l *dockerEventLog) publish(event dockerEvent) {
	// Account for string payloads and map entries as well as the event itself.
	size := 256 + len(event.Actor.ID) + len(event.From) + len(event.Action)
	for key, value := range event.Actor.Attributes {
		size += 64 + len(key) + len(value)
	}
	if size > dockerEventHistoryBytes {
		return // A single event from a supported create request is below this limit.
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for l.next-l.first == dockerEventHistorySize || l.bytes+size > dockerEventHistoryBytes {
		entry := &l.history[l.first%dockerEventHistorySize]
		l.bytes -= entry.bytes
		*entry = dockerEventEntry{}
		l.first++
	}
	now := time.Now()
	event.Time, event.TimeNano = now.Unix(), now.UnixNano()
	l.history[l.next%dockerEventHistorySize] = dockerEventEntry{event: event, bytes: size}
	l.next++
	l.bytes += size
	if l.changed != nil {
		close(l.changed)
		l.changed = nil
	}
}

type dockerEventCursor struct {
	position, end uint64
	live          bool
}

// subscribe opens a stream for owner (requestOwner), or refuses it with
// errDockerEventStreamLimit, saying which limit it met and who holds it.
// unsubscribe(owner) closes it.
func (l *dockerEventLog) subscribe(owner string, replay, live bool) (dockerEventCursor, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if share := dockerEventStreamShare(owner); l.owners[owner] >= share {
		l.refuse("owner")
		if owner == "" {
			return dockerEventCursor{}, fmt.Errorf("%w: requests on the machine's socket that name no family have %d open, the most they may have",
				errDockerEventStreamLimit, l.owners[owner])
		}
		return dockerEventCursor{}, fmt.Errorf("%w: this job has %d open, the most one job may have",
			errDockerEventStreamLimit, l.owners[owner])
	}
	if jobs := l.readers - l.owners[""]; owner != "" && jobs >= dockerEventJobStreams {
		l.refuse("jobs")
		return dockerEventCursor{}, fmt.Errorf("%w: jobs hold %d open, the most the engine serves them",
			errDockerEventStreamLimit, jobs)
	}
	if l.owners == nil {
		l.owners = map[string]int{}
	}
	l.owners[owner]++
	l.readers++
	cursor := dockerEventCursor{position: l.next, end: l.next, live: live}
	if replay {
		cursor.position = l.first
	}
	return cursor, nil
}

// Call with l.mu held.
func (l *dockerEventLog) refuse(limit string) {
	if l.refused == nil {
		l.refused = map[string]uint64{}
	}
	l.refused[limit]++
}

func (l *dockerEventLog) unsubscribe(owner string) {
	l.mu.Lock()
	l.readers--
	if l.owners[owner]--; l.owners[owner] <= 0 {
		delete(l.owners, owner)
	}
	l.mu.Unlock()
}

// streamMetrics is the open streams and their limits for GET
// /micropod/metrics.
func (l *dockerEventLog) streamMetrics() map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	refused := make(map[string]uint64, len(l.refused))
	for k, v := range l.refused {
		refused[k] = v
	}
	return map[string]any{
		"open": l.readers, "jobs_open": l.readers - l.owners[""], "owners": len(l.owners), "limit": dockerEventStreamLimit,
		"jobs_limit": dockerEventJobStreams, "owner_limit": dockerEventStreamsPerOwner,
		"machine_limit": dockerEventStreamsMachineShare, "refused": refused,
	}
}

func (l *dockerEventLog) subscribers() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.readers
}

func (l *dockerEventLog) finish(cursor *dockerEventCursor) {
	l.mu.Lock()
	cursor.live = false
	cursor.end = l.next
	l.mu.Unlock()
}

// A nil notification with no event marks the end of a replay or a lagged stream.
func (l *dockerEventLog) read(cursor *dockerEventCursor) (dockerEvent, bool, <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if cursor.position < l.first || (!cursor.live && cursor.position == cursor.end) {
		return dockerEvent{}, false, nil
	}
	if cursor.position < l.next {
		event := l.history[cursor.position%dockerEventHistorySize].event
		cursor.position++
		return event, true, nil
	}
	if l.changed == nil {
		l.changed = make(chan struct{})
	}
	return dockerEvent{}, false, l.changed
}

// serve streams the events query admits to owner (requestOwner).
func (l *dockerEventLog) serve(w http.ResponseWriter, r *http.Request, owner string, query dockerEventQuery) error {
	live := query.until.IsZero() || time.Now().Before(query.until)
	cursor, err := l.subscribe(owner, !query.since.IsZero() || !query.until.IsZero(), live)
	if err != nil {
		return err
	}
	defer l.unsubscribe(owner)
	var until <-chan time.Time
	if live && !query.until.IsZero() {
		timer := time.NewTimer(time.Until(query.until))
		defer timer.Stop()
		until = timer.C
	}
	controller := http.NewResponseController(w)
	deadline := func() {
		// HTTP transports may acknowledge a write that then stalls in the relay.
		// An idle stream remains open and gets a fresh deadline on the next write.
		_ = controller.SetWriteDeadline(time.Now().Add(dockerEventWriteTimeout))
	}
	// Bound the terminating chunk too. Keeping this streaming connection out
	// of the pool also lets the relay's two halves complete on a finite replay.
	defer deadline()
	deadline()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusOK)
	if err := controller.Flush(); err != nil {
		return nil
	}
	encoder := json.NewEncoder(w)
	for {
		select {
		case <-r.Context().Done():
			return nil
		case <-until:
			l.finish(&cursor)
			until = nil
		default:
		}
		event, ok, changed := l.read(&cursor)
		if ok {
			if query.includes(event) {
				deadline()
				if err := encoder.Encode(event); err != nil {
					return nil
				}
				if err := controller.Flush(); err != nil {
					return nil
				}
			}
			continue
		}
		if changed == nil {
			return nil
		}
		select {
		case <-r.Context().Done():
			return nil
		case <-until:
			l.finish(&cursor)
			until = nil
		case <-changed:
		}
	}
}
