package main

import (
	"fmt"
	"math"
	"time"

	"golang.org/x/sys/unix"
)

// The engine's exec records (s.execs): what `docker exec` creates, starts
// and inspects. Clients read an exec's exit code as soon as its stream ends
// (docker exec, compose, Testcontainers' wait strategies, which poll a
// service with one exec after another). dockerd's exec collector drops an
// exited exec's record 5 to 10 minutes after it ended, and keeps one never
// started for as long as its container lives. Here a record is, in turn:
//
//   - unstarted: created and not started. It goes execUnstartedExpiry after
//     its creation (a client that never starts one has abandoned it), or is
//     finished when its container exits;
//   - running: until it ends. Never evicted;
//   - finished: kept execFinishedGrace after it ended, while there is room.
//     When its container exits, an exec still running there is finished as
//     the exit ends it (137: the container's processes are killed with it);
//     its relay then records the exit containerd reports, if it does.
//
// A container's removal drops its records (dropContainerExecsLocked): an
// exec of a removed container is 404, as dockerd answers for one.
//
// Three tables hold each record (execLevel): its container's, its owner's
// (requestOwner: the job whose socket or family created it, or the
// machine's own requests) and the engine's, each with a limit (execLimits)
// on records and on what their commands hold (execPayload). A create that
// finds one full evicts that table's oldest finished records, then its
// oldest unstarted ones created more than execStartGrace ago, down to 7/8 of
// the limit, and is refused (409) only when what is left, all of it running
// or just created, still fills it; the refusal names the table and what
// holds it. One job's execs can so fill its own share and no more, and
// polling at any rate never meets the limit.
//
// The engine's table is relieved owner by owner instead, the one holding
// the most first. An owner past execEngineFairShare gives its finished
// records, then its unstarted ones however young; one within it only
// finished records that ended execInspectGrace ago and unstarted ones older
// than execStartGrace. So owners that crowd the engine lose their own
// records, and a job within its share keeps the exec that has just ended
// and is about to be inspected (a create meets the engine's limit instead).
//
// An owner holds at most execUnstartedShare execs created more than
// execUnstartedGrace ago and not started: a client starts one as soon as it
// has created it (docker exec, compose exec through it, Testcontainers'
// Exec: one at a time, the start one round trip after the create), so only
// a client that abandons its creates gets near it, and it cannot pin a table
// with them. One created a moment ago is on its way to its start (a burst of
// pollers while containers start can have hundreds so, waiting for the
// engine's lock) and counts only toward execUnstartedBackstop.
//
// Every record is on one queue (unstarted, running, finished; in the order
// it joined it) of each of its tables, so expiry and eviction take from a
// queue's head: a create's work is what it reclaims, never a scan of the
// records (the engine's relief compares the owners). All of it is under the
// engine mutex.

const (
	// execFinishedGrace is how long a finished exec's record stays when no
	// table is full: a client that inspects it late still reads its exit.
	execFinishedGrace = 5 * time.Minute
	// execUnstartedExpiry is how long a created exec waits to be started.
	execUnstartedExpiry = 5 * time.Minute
	// execStartGrace is how long a created exec is not evicted: clients
	// start one right after its create.
	execStartGrace = 30 * time.Second
	// execInspectGrace is how long a finished exec of an owner within its
	// fair share stays when the engine is full: its client inspects it as
	// soon as its stream ends.
	execInspectGrace = 10 * time.Second
)

// execEngineFairShare is the records an owner holds past which the engine's
// relief takes any of its records but running ones: 1/16 of the engine's.
var execEngineFairShare = execLimits[execEngine].records / 16

// execUnstartedGrace is how long a created exec is taken to be on its way
// to its start: two waits for the engine's lock and a client's round trip.
const execUnstartedGrace = 2 * time.Second

// execUnstartedShare is how many execs created execUnstartedGrace ago or
// more and not started an owner may hold: 64 for a job, 256 for the
// machine's own requests (every host process that names no family shares
// them). execUnstartedBackstop bounds them with the younger ones: 512 and
// 2048.
func execUnstartedShare(owner string) int {
	if owner == "" {
		return 256
	}
	return 64
}

func execUnstartedBackstop(owner string) int {
	if owner == "" {
		return 2048
	}
	return 512
}

// oldUnstarted counts the execs of q (unstarted, oldest first) created
// execUnstartedGrace before now or earlier, walking at most limit of them.
func (q *execQueue) oldUnstarted(now time.Time, limit int) int {
	n := 0
	for e := q.head; e != nil && n < limit && now.Sub(e.created) >= execUnstartedGrace; e = e.links[execOwner].next {
		n++
	}
	return n
}

// execLevel is one of the tables a record counts in, in the order a create
// checks them.
type execLevel int

const (
	execContainer execLevel = iota
	execOwner
	execEngine
	execLevels
)

// execLimit bounds a table: its records, and the bytes their commands,
// environment and working directories hold (execPayload).
type execLimit struct{ records, bytes int }

// execLimits are the tables' limits. A record of a typical exec (a
// pg_isready poll) is about 570 bytes: 320 of struct, its ID, its map entry
// and its command line, so the engine's 16384 hold about 9 MiB. A create's
// body (256 KiB) can make one record hold up to about 1.4 MiB (many empty
// arguments, 16 bytes each), so the bytes are bounded on their own: 64 MiB
// on the engine. A job, or the machine's own requests, may hold a quarter
// of either; a container 1024 records.
var execLimits = [execLevels]execLimit{
	execContainer: {records: 1024, bytes: math.MaxInt},
	execOwner:     {records: 4096, bytes: 16 << 20},
	execEngine:    {records: 16384, bytes: 64 << 20},
}

// admits reports whether a table holding sc may take one more record of
// payload bytes.
func (l execLimit) admits(sc *execScope, payload int) bool {
	return sc.records < l.records && sc.bytes+payload <= l.bytes
}

// lowWater is what an eviction brings a full table down to, so that the
// creates after it find room without evicting again.
func (l execLimit) lowWater() execLimit {
	return execLimit{records: l.records - l.records/8, bytes: l.bytes - l.bytes/8}
}

// execPayload is about what e's command, environment and working directory
// hold in memory: each string's bytes and its 16-byte header.
func execPayload(e *dockerExec) int {
	n := len(e.workdir)
	for _, s := range e.cmd {
		n += 16 + len(s)
	}
	for _, s := range e.env {
		n += 16 + len(s)
	}
	return n
}

// execQueueKind is the queue a record is on in each of its tables.
type execQueueKind uint8

const (
	execUnqueued execQueueKind = iota // not in the table
	execUnstarted
	execRunning
	execFinished
	execQueueKinds
)

// execLink is a record's place on its queue of one table.
type execLink struct{ prev, next *dockerExec }

// execQueue is a table's records of one kind, oldest first.
type execQueue struct {
	head, tail *dockerExec
	n          int
}

func (q *execQueue) push(e *dockerExec, level execLevel) {
	l := &e.links[level]
	l.prev, l.next = q.tail, nil
	if q.tail != nil {
		q.tail.links[level].next = e
	} else {
		q.head = e
	}
	q.tail = e
	q.n++
}

func (q *execQueue) remove(e *dockerExec, level execLevel) {
	l := &e.links[level]
	if l.prev != nil {
		l.prev.links[level].next = l.next
	} else {
		q.head = l.next
	}
	if l.next != nil {
		l.next.links[level].prev = l.prev
	} else {
		q.tail = l.prev
	}
	l.prev, l.next = nil, nil
	q.n--
}

// execScope is one table: a container's, an owner's or the engine's.
type execScope struct {
	// owner is an owner's table's key (requestOwner).
	owner          string
	records, bytes int
	queues         [execQueueKinds]execQueue
}

// execRecords indexes s.execs, the records by ID: a record is added and
// taken out only through it. Under the engine mutex.
type execRecords struct {
	engine     execScope
	owners     map[string]*execScope
	containers map[*dockerContainer]*execScope
	// refused counts the creates refused, by the limit met; dropped the
	// records taken out, by why. Both since the engine started.
	refused map[string]uint64
	dropped map[string]uint64
	// clock is time.Now unless a test sets it.
	clock func() time.Time
}

func (t *execRecords) now() time.Time {
	if t.clock != nil {
		return t.clock()
	}
	return time.Now()
}

func (t *execRecords) count(counts *map[string]uint64, reason string) {
	if *counts == nil {
		*counts = map[string]uint64{}
	}
	(*counts)[reason]++
}

// execScopeLocked is the table at level of an exec of c created by owner,
// if it has one yet.
func (s *dockerEngine) execScopeLocked(level execLevel, c *dockerContainer, owner string) *execScope {
	t := &s.execTable
	switch level {
	case execContainer:
		return t.containers[c]
	case execOwner:
		return t.owners[owner]
	}
	return &t.engine
}

// addExecLocked takes e, created by owner (requestOwner) with ID id, into
// the table, making room as the package comment says, or refuses it.
func (s *dockerEngine) addExecLocked(id string, e *dockerExec, owner string) error {
	t := &s.execTable
	now := t.now()
	e.id, e.created, e.payload = id, now, execPayload(e)
	s.expireExecsLocked(now)
	if err := s.admitUnstartedLocked(owner, now); err != nil {
		return err
	}
	for level := range execLevels {
		sc := s.execScopeLocked(level, e.container, owner)
		limit := execLimits[level]
		if sc == nil || limit.admits(sc, e.payload) {
			continue
		}
		if level == execEngine {
			s.relieveEngineExecsLocked(limit.lowWater(), e.payload, now)
		} else {
			s.relieveExecsLocked(sc, limit.lowWater(), e.payload, now)
		}
		if !limit.admits(sc, e.payload) {
			reason, message := execRefusal(level, sc, e.payload, &t.engine)
			t.count(&t.refused, reason)
			return fail(409, message)
		}
	}
	if t.containers == nil {
		t.containers = map[*dockerContainer]*execScope{}
		t.owners = map[string]*execScope{}
	}
	if t.containers[e.container] == nil {
		t.containers[e.container] = &execScope{}
	}
	if t.owners[owner] == nil {
		t.owners[owner] = &execScope{owner: owner}
	}
	e.scopes = [execLevels]*execScope{t.containers[e.container], t.owners[owner], &t.engine}
	for level, sc := range e.scopes {
		sc.queues[execUnstarted].push(e, execLevel(level))
		sc.records++
		sc.bytes += e.payload
	}
	e.queue = execUnstarted
	s.execs[id] = e
	return nil
}

// admitUnstartedLocked makes room for one more unstarted exec of owner, or
// refuses the create: when execUnstartedShare of its execs created
// execUnstartedGrace ago or more, or execUnstartedBackstop in all, are not
// started, its oldest created execStartGrace ago or more go first.
func (s *dockerEngine) admitUnstartedLocked(owner string, now time.Time) error {
	t := &s.execTable
	sc := t.owners[owner]
	if sc == nil {
		return nil
	}
	q, share, backstop := &sc.queues[execUnstarted], execUnstartedShare(owner), execUnstartedBackstop(owner)
	for q.oldUnstarted(now, share) >= share || q.n >= backstop {
		e := q.head
		if e == nil || now.Sub(e.created) < execStartGrace {
			holder, one := "this job has", "one job"
			if owner == "" {
				holder, one = "requests on the machine's socket that name no family have", "they"
			}
			if old := q.oldUnstarted(now, q.n); old >= share {
				t.count(&t.refused, "owner_unstarted")
				return fail(409, fmt.Sprintf("exec record limit reached: %s %d execs created more than %d s ago and not started, "+
					"and %s may have %d; start an exec when you create it", holder, old, int(execUnstartedGrace/time.Second), one, share))
			}
			t.count(&t.refused, "owner_unstarted_young")
			return fail(409, fmt.Sprintf("exec record limit reached: %s %d execs created and not yet started, the most %s may have at once",
				holder, q.n, one))
		}
		s.dropExecLocked(e, "evicted_unstarted")
	}
	return nil
}

// execRefusal is why a create is refused at level, whose table sc is still
// full: its reason for the metrics, and the message, naming the table and
// what holds it. Everything a container's or an owner's table holds is
// unfinished by then.
func execRefusal(level execLevel, sc *execScope, payload int, engine *execScope) (reason, message string) {
	const prefix = "exec record limit reached: "
	limit := execLimits[level]
	byBytes := sc.records < limit.records
	size := func(n int) string { return formatBytesShort(uint64(n)) }
	switch level {
	case execContainer:
		return "container", fmt.Sprintf(prefix+"this container has %d unfinished execs, the most one container may have", sc.records)
	case execOwner:
		holder, one := "this job's containers hold", "one job"
		if sc.owner == "" {
			holder, one = "requests on the machine's socket that name no family hold", "they"
		}
		if byBytes {
			return "owner_bytes", fmt.Sprintf(prefix+"%s %d unfinished execs whose commands and environment take %s; %s more would pass the %s %s may hold",
				holder, sc.records, size(sc.bytes), size(payload), size(limit.bytes), one)
		}
		return "owner", fmt.Sprintf(prefix+"%s %d of the engine's %d exec records, the most %s may hold, all of them unfinished",
			holder, sc.records, engine.records, one)
	}
	if byBytes {
		return "engine_bytes", fmt.Sprintf(prefix+"the engine's %d unfinished execs' commands and environment take %s; %s more would pass its %s",
			sc.records, size(sc.bytes), size(payload), size(limit.bytes))
	}
	return "engine", fmt.Sprintf(prefix+"the engine holds %d exec records, as many as it may, and none it may take yet: "+
		"they are running, just created, or just ended for a job within its share", sc.records)
}

// expireExecsLocked drops the records whose time is up when no table is
// full: finished ones execFinishedGrace after they ended, unstarted ones
// execUnstartedExpiry after their create.
func (s *dockerEngine) expireExecsLocked(now time.Time) {
	q := &s.execTable.engine.queues
	for e := q[execFinished].head; e != nil && now.Sub(e.finished) >= execFinishedGrace; e = q[execFinished].head {
		s.dropExecLocked(e, "expired_finished")
	}
	for e := q[execUnstarted].head; e != nil && now.Sub(e.created) >= execUnstartedExpiry; e = q[execUnstarted].head {
		s.dropExecLocked(e, "expired_unstarted")
	}
}

// relieveExecsLocked evicts the oldest finished records of a full table sc,
// then its oldest unstarted ones older than execStartGrace, until lw admits
// a record of payload bytes or nothing evictable is left.
func (s *dockerEngine) relieveExecsLocked(sc *execScope, lw execLimit, payload int, now time.Time) {
	for !lw.admits(sc, payload) {
		e := sc.evictable(now, 0, false)
		if e == nil {
			return
		}
		reason := "evicted_finished"
		if e.queue == execUnstarted {
			reason = "evicted_unstarted"
		}
		s.dropExecLocked(e, reason)
	}
}

// relieveEngineExecsLocked evicts from the full engine table, until lw
// admits a record of payload bytes: each time from the owner holding the
// most records that has one to give, its oldest finished record, else its
// oldest unstarted one (evictable; what an owner within
// execEngineFairShare gives is the package comment's).
func (s *dockerEngine) relieveEngineExecsLocked(lw execLimit, payload int, now time.Time) {
	t := &s.execTable
	for !lw.admits(&t.engine, payload) {
		var victim *dockerExec
		most := 0
		for _, o := range t.owners {
			if o.records <= most {
				continue
			}
			keep, young := execInspectGrace, false
			if o.records > execEngineFairShare {
				keep, young = 0, true
			}
			if e := o.evictable(now, keep, young); e != nil {
				victim, most = e, o.records
			}
		}
		if victim == nil {
			return
		}
		reason := "evicted_finished"
		if victim.queue == execUnstarted {
			reason = "evicted_unstarted"
		}
		s.dropExecLocked(victim, reason)
	}
}

// evictable is the record of sc a full table gives first: its oldest
// finished one if it ended keep ago, else its oldest unstarted one if
// created execStartGrace ago or young may go; nil when it has none to give.
func (sc *execScope) evictable(now time.Time, keep time.Duration, young bool) *dockerExec {
	if e := sc.queues[execFinished].head; e != nil && now.Sub(e.finished) >= keep {
		return e
	}
	if e := sc.queues[execUnstarted].head; e != nil && (young || now.Sub(e.created) >= execStartGrace) {
		return e
	}
	return nil
}

// requeueExecLocked moves e to the back of its tables' queue of kind; a
// record no longer in the table stays out of it.
func (s *dockerEngine) requeueExecLocked(e *dockerExec, kind execQueueKind) {
	if e.queue == execUnqueued {
		return
	}
	for level, sc := range e.scopes {
		sc.queues[e.queue].remove(e, execLevel(level))
		sc.queues[kind].push(e, execLevel(level))
	}
	e.queue = kind
}

// dropExecLocked takes e out of the table, counting it under reason.
func (s *dockerEngine) dropExecLocked(e *dockerExec, reason string) {
	if e.queue == execUnqueued {
		return
	}
	t := &s.execTable
	if s.execs[e.id] == e {
		delete(s.execs, e.id)
	}
	for level, sc := range e.scopes {
		sc.queues[e.queue].remove(e, execLevel(level))
		sc.records--
		sc.bytes -= e.payload
		if sc.records > 0 {
			continue
		}
		switch execLevel(level) {
		case execContainer:
			delete(t.containers, e.container)
		case execOwner:
			delete(t.owners, sc.owner)
		}
	}
	e.scopes = [execLevels]*execScope{}
	e.queue = execUnqueued
	t.count(&t.dropped, reason)
}

// dropContainerExecsLocked drops c's records: c is removed, so its execs
// are no more (dockerd answers 404 for them too).
func (s *dockerEngine) dropContainerExecsLocked(c *dockerContainer) {
	sc := s.execTable.containers[c]
	if sc == nil {
		return
	}
	for kind := execUnstarted; kind < execQueueKinds; kind++ {
		for sc.queues[kind].head != nil {
			s.dropExecLocked(sc.queues[kind].head, "container_removed")
		}
	}
}

// endContainerExecsLocked finishes c's unstarted and running execs as c's
// run ends: none of them can start or run any more. A running one ends as
// the container's processes do, killed (137); its relay records what
// containerd reports when it reports it.
func (s *dockerEngine) endContainerExecsLocked(c *dockerContainer) {
	sc := s.execTable.containers[c]
	if sc == nil {
		return
	}
	for e := sc.queues[execRunning].head; e != nil; e = sc.queues[execRunning].head {
		s.finishExecLocked(e.id, e, 128+int32(unix.SIGKILL), nil, false)
	}
	for e := sc.queues[execUnstarted].head; e != nil; e = sc.queues[execUnstarted].head {
		e.finished = s.execTable.now()
		s.requeueExecLocked(e, execFinished)
	}
}

// execRecordMetrics is the exec table for GET /micropod/metrics.
func (s *dockerEngine) execRecordMetrics() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := &s.execTable
	copyCounts := func(counts map[string]uint64) map[string]uint64 {
		out := make(map[string]uint64, len(counts))
		for k, v := range counts {
			out[k] = v
		}
		return out
	}
	return map[string]any{
		"records": t.engine.records, "bytes": t.engine.bytes,
		"unstarted": t.engine.queues[execUnstarted].n, "running": t.engine.queues[execRunning].n,
		"finished": t.engine.queues[execFinished].n,
		"owners":   len(t.owners), "containers": len(t.containers),
		"limit": execLimits[execEngine].records, "bytes_limit": execLimits[execEngine].bytes,
		"owner_limit": execLimits[execOwner].records, "owner_bytes_limit": execLimits[execOwner].bytes,
		"container_limit": execLimits[execContainer].records,
		"refused":         copyCounts(t.refused), "dropped": copyCounts(t.dropped),
	}
}
