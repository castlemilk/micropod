package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The exec table (docker_exec_records_linux.go): what reclaims a record,
// what a full table evicts and refuses, and that one job's execs leave the
// others room.

// execTestEngine is an engine whose exec table runs on a clock the test
// moves.
type execTestEngine struct {
	*dockerEngine
	now time.Time
}

func newExecTestEngine() *execTestEngine {
	x := &execTestEngine{
		dockerEngine: &dockerEngine{containers: map[string]*dockerContainer{}, execs: map[string]*dockerExec{}},
		now:          time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC),
	}
	x.execTable.clock = func() time.Time { return x.now }
	return x
}

func (x *execTestEngine) advance(d time.Duration) { x.now = x.now.Add(d) }

// container is a running container of x named name; createdBy is the
// delegated socket's owner that created it ("" for the host).
func (x *execTestEngine) container(name, createdBy string) *dockerContainer {
	c := &dockerContainer{dockerRecord: dockerRecord{ID: engineID(), Name: name, RuntimeID: "cri-" + name, Phase: "running",
		CreatedBy: createdBy, Config: dockerConfig{Image: "postgres:17"}}, changed: make(chan struct{})}
	x.containers[c.ID] = c
	return c
}

// execTestPoll is a Testcontainers wait strategy's exec.
const execTestPoll = `{"Cmd":["pg_isready","-h","localhost"],"AttachStdout":true,"AttachStderr":true}`

func (x *execTestEngine) create(ctx context.Context, c *dockerContainer, body string) (string, error) {
	r := httptest.NewRequest(http.MethodPost, "/containers/"+c.ID+"/exec", strings.NewReader(body)).WithContext(ctx)
	w := httptest.NewRecorder()
	if err := x.createExec(w, r, c); err != nil {
		return "", err
	}
	var created struct{ Id string }
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || w.Code != http.StatusCreated {
		return "", errors.New("invalid exec create answer " + w.Body.String())
	}
	return created.Id, nil
}

func (x *execTestEngine) mustCreate(t *testing.T, ctx context.Context, c *dockerContainer) string {
	t.Helper()
	id, err := x.create(ctx, c, execTestPoll)
	if err != nil {
		t.Fatalf("exec create on %s: %v", c.Name, err)
	}
	return id
}

// begin starts id as a start does (beginExecLocked); it then runs until
// finish.
func (x *execTestEngine) begin(t *testing.T, id string) {
	t.Helper()
	x.mu.Lock()
	defer x.mu.Unlock()
	if e := x.execs[id]; e == nil || !x.beginExecLocked(id, e) {
		t.Fatalf("exec %.12s is not startable", id)
	}
}

// finish ends id with code, as its relay does when containerd reports it.
func (x *execTestEngine) finish(id string, code int32) {
	x.mu.Lock()
	e := x.execs[id]
	x.mu.Unlock()
	x.finishExec(id, e, code, nil, true)
}

// poll is one exec of a wait strategy: created, started, ended with code.
func (x *execTestEngine) poll(t *testing.T, ctx context.Context, c *dockerContainer, code int32) string {
	t.Helper()
	id := x.mustCreate(t, ctx, c)
	x.begin(t, id)
	x.finish(id, code)
	return id
}

// inspect is GET /exec/{id}/json on the machine's socket: its status, and
// what it says of the exec.
func (x *execTestEngine) inspect(t *testing.T, id string) (status int, running bool, exit int) {
	t.Helper()
	w := httptest.NewRecorder()
	err := x.exec(w, httptest.NewRequest(http.MethodGet, "/exec/"+id+"/json", nil), id+"/json")
	var api apiError
	if errors.As(err, &api) {
		return api.code, false, 0
	}
	if err != nil {
		t.Fatalf("inspect exec %.12s: %v", id, err)
	}
	var v struct {
		Running  bool
		ExitCode int
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return w.Code, v.Running, v.ExitCode
}

func (x *execTestEngine) counts() (refused, dropped map[string]uint64, records int) {
	m := x.execRecordMetrics()
	return m["refused"].(map[string]uint64), m["dropped"].(map[string]uint64), m["records"].(int)
}

func wantExecRefusal(t *testing.T, err error, message string) {
	t.Helper()
	var api apiError
	if !errors.As(err, &api) || api.code != http.StatusConflict || api.message != message {
		t.Fatalf("exec create returned %v, want 409 %q", err, message)
	}
}

// A container's removal takes its exec records, whatever state they are in,
// with it, and leaves every other container's.
func TestARemovedContainersExecRecordsGoWithIt(t *testing.T) {
	useStateRoot(t)
	x := newExecTestEngine()
	ctx := context.Background()
	c, other := x.container("db", ""), x.container("cache", "")
	if err := os.Mkdir(c.dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	unstarted := x.mustCreate(t, ctx, c)
	running := x.mustCreate(t, ctx, c)
	x.begin(t, running)
	finished := x.poll(t, ctx, c, 0)
	kept := x.poll(t, ctx, other, 0)

	x.mu.Lock()
	runningExec := x.execs[running]
	err := x.removeLocked(c)
	x.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{unstarted, running, finished} {
		if status, _, _ := x.inspect(t, id); status != http.StatusNotFound {
			t.Fatalf("exec %.12s of the removed container answers %d, want 404", id, status)
		}
	}
	if status, _, _ := x.inspect(t, kept); status != http.StatusOK {
		t.Fatalf("the other container's exec answers %d", status)
	}
	_, dropped, records := x.counts()
	if records != 1 || dropped["container_removed"] != 3 || len(x.execTable.containers) != 1 || x.execTable.containers[c] != nil {
		t.Fatalf("after the removal: %d records, dropped %v, %d container tables", records, dropped, len(x.execTable.containers))
	}
	// The exec that was running ends after: its record is not taken back.
	x.finishExec(running, runningExec, 0, nil, true)
	if _, _, records := x.counts(); records != 1 {
		t.Fatalf("a late exit brought a record back: %d", records)
	}
}

// A container's exit finishes its execs: the one running ends as the exit
// ends it (137) until its relay reports its own exit, the one never started
// can no longer start, and both age out as finished records do.
func TestAContainersExitFinishesItsExecs(t *testing.T) {
	x := newExecTestEngine()
	ctx := context.Background()
	c, other := x.container("db", ""), x.container("cache", "")
	unstarted := x.mustCreate(t, ctx, c)
	running := x.mustCreate(t, ctx, c)
	x.begin(t, running)
	finished := x.poll(t, ctx, c, 3)
	stillRunning := x.mustCreate(t, ctx, other)
	x.begin(t, stillRunning)

	x.mu.Lock()
	c.Phase, c.RuntimeID = "exited", "" // as its run's end sets them
	x.endContainerExecsLocked(c)
	startable := x.beginExecLocked(unstarted, x.execs[unstarted])
	queues := x.execTable.engine.queues
	x.mu.Unlock()
	if startable {
		t.Fatal("an exec of an exited container started")
	}
	if queues[execUnstarted].n != 0 || queues[execRunning].n != 1 || queues[execFinished].n != 3 {
		t.Fatalf("unstarted %d running %d finished %d, want 0 1 3",
			queues[execUnstarted].n, queues[execRunning].n, queues[execFinished].n)
	}
	for _, tc := range []struct {
		id      string
		running bool
		exit    int
	}{{unstarted, false, 0}, {running, false, 137}, {finished, false, 3}, {stillRunning, true, 0}} {
		if status, running, exit := x.inspect(t, tc.id); status != http.StatusOK || running != tc.running || exit != tc.exit {
			t.Fatalf("exec %.12s: %d running %v exit %d, want running %v exit %d", tc.id, status, running, exit, tc.running, tc.exit)
		}
	}
	// The relay's exit, when containerd reports it, is what inspect says.
	x.finish(running, 143)
	if _, _, exit := x.inspect(t, running); exit != 143 {
		t.Fatalf("the reported exit is %d, want 143", exit)
	}

	x.advance(execFinishedGrace)
	x.mustCreate(t, ctx, other)
	for _, id := range []string{unstarted, running, finished} {
		if status, _, _ := x.inspect(t, id); status != http.StatusNotFound {
			t.Fatalf("exec %.12s of the exited container answers %d after %v, want 404", id, status, execFinishedGrace)
		}
	}
	if _, dropped, _ := x.counts(); dropped["expired_finished"] != 3 {
		t.Fatalf("dropped %v, want 3 expired_finished", dropped)
	}
}

// An exec created and never started goes execUnstartedExpiry after its
// create; a younger one stays and can still start.
func TestNeverStartedExecsExpire(t *testing.T) {
	x := newExecTestEngine()
	ctx := context.Background()
	c := x.container("db", "")
	abandoned := x.mustCreate(t, ctx, c)
	x.advance(4 * time.Minute)
	young := x.mustCreate(t, ctx, c)
	x.advance(execUnstartedExpiry - 4*time.Minute)
	x.mustCreate(t, ctx, c)

	if status, _, _ := x.inspect(t, abandoned); status != http.StatusNotFound {
		t.Fatalf("the exec never started answers %d after %v, want 404", status, execUnstartedExpiry)
	}
	if status, _, _ := x.inspect(t, young); status != http.StatusOK {
		t.Fatalf("the younger exec answers %d", status)
	}
	x.begin(t, young)
	if _, dropped, records := x.counts(); dropped["expired_unstarted"] != 1 || records != 2 {
		t.Fatalf("dropped %v, %d records; want 1 expired_unstarted and 2 records", dropped, records)
	}
}

// When there is room a finished exec's record stays execFinishedGrace, for
// a client that inspects it late, and then goes.
func TestAFinishedExecIsInspectedWithinItsGrace(t *testing.T) {
	x := newExecTestEngine()
	ctx := context.Background()
	c := x.container("db", "")
	id := x.poll(t, ctx, c, 7)
	x.advance(execFinishedGrace - time.Second)
	x.mustCreate(t, ctx, c)
	if status, running, exit := x.inspect(t, id); status != http.StatusOK || running || exit != 7 {
		t.Fatalf("inspect within the grace: %d running %v exit %d, want 200 false 7", status, running, exit)
	}
	x.advance(time.Second)
	x.mustCreate(t, ctx, c)
	if status, _, _ := x.inspect(t, id); status != http.StatusNotFound {
		t.Fatalf("inspect after the grace answers %d, want 404", status)
	}
}

// A full table evicts its oldest finished records, however young, down to
// its low-water mark, and the create goes ahead. Running ones stay.
func TestAFullTableEvictsItsOldestFinishedRecords(t *testing.T) {
	x := newExecTestEngine()
	ctx := context.Background()
	c := x.container("db", "")
	limit := execLimits[execContainer].records
	var running, finished []string
	for range 10 {
		id := x.mustCreate(t, ctx, c)
		x.begin(t, id)
		running = append(running, id)
	}
	for len(running)+len(finished) < limit {
		x.advance(time.Millisecond)
		finished = append(finished, x.poll(t, ctx, c, 0))
	}
	x.mustCreate(t, ctx, c)

	lowWater := execLimits[execContainer].lowWater().records
	evicted := limit - lowWater + 1 // to one under the mark
	for i, id := range finished {
		status, _, _ := x.inspect(t, id)
		if gone := status == http.StatusNotFound; gone != (i < evicted) {
			t.Fatalf("finished exec %d of %d answers %d; the oldest %d should be gone", i, len(finished), status, evicted)
		}
	}
	for _, id := range running {
		if status, running, _ := x.inspect(t, id); status != http.StatusOK || !running {
			t.Fatalf("a running exec answers %d running %v", status, running)
		}
	}
	if _, dropped, records := x.counts(); dropped["evicted_finished"] != uint64(evicted) || records != lowWater {
		t.Fatalf("dropped %v, %d records; want %d evicted_finished and %d records", dropped, records, evicted, lowWater)
	}
}

// What is running is never evicted, nor what was created a moment ago: a
// table full of them refuses, naming the container. A never-started exec
// older than execStartGrace is evicted then.
func TestRunningAndJustCreatedExecsAreNeverEvicted(t *testing.T) {
	x := newExecTestEngine()
	ctx := context.Background()
	c := x.container("db", "")
	limit := execLimits[execContainer].records
	var running []string
	for range limit - 24 {
		id := x.mustCreate(t, ctx, c)
		x.begin(t, id)
		running = append(running, id)
	}
	for range 24 {
		x.mustCreate(t, ctx, c)
	}
	x.advance(execStartGrace - time.Second)
	_, err := x.create(ctx, c, execTestPoll)
	wantExecRefusal(t, err, "exec record limit reached: this container has 1024 unfinished execs, the most one container may have")
	refused, dropped, _ := x.counts()
	if refused["container"] != 1 || len(dropped) != 0 {
		t.Fatalf("refused %v dropped %v, want one container refusal and nothing dropped", refused, dropped)
	}

	x.advance(time.Second)
	x.mustCreate(t, ctx, c)
	if _, dropped, records := x.counts(); dropped["evicted_unstarted"] != 24 || records != limit-24+1 {
		t.Fatalf("dropped %v, %d records; want the 24 unstarted evicted", dropped, records)
	}
	for _, id := range running {
		if status, running, _ := x.inspect(t, id); status != http.StatusOK || !running {
			t.Fatalf("a running exec answers %d running %v", status, running)
		}
	}
}

// One job that fills its share of the table is refused, by a message that
// says so, and every other job, and the machine's own requests, still
// create.
func TestOneJobFillingItsShareLeavesTheOthersRoom(t *testing.T) {
	x := newExecTestEngine()
	jobA := engineID()
	asA := withViewer(context.Background(), jobA)
	share, perContainer := execLimits[execOwner].records, execLimits[execContainer].records
	for i := range share / perContainer {
		c := x.container("job-a-db-"+string(rune('0'+i)), jobA)
		for range perContainer {
			x.begin(t, x.mustCreate(t, asA, c))
		}
	}
	_, err := x.create(asA, x.container("job-a-web", jobA), execTestPoll)
	wantExecRefusal(t, err, "exec record limit reached: this job's containers hold 4096 of the engine's 4096 exec records, "+
		"the most one job may hold, all of them unfinished")

	asB := withRequestFamily(context.Background(), "job-b")
	x.poll(t, asB, x.container("job-b-db", ""), 0)
	x.poll(t, context.Background(), x.container("machine-db", ""), 0)

	// The engine's metrics say what was refused, and why.
	rec := httptest.NewRecorder()
	x.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/micropod/metrics", nil))
	var metrics struct {
		Execs struct {
			Records, Running, Finished, Owners int
			Refused                            map[string]uint64
		} `json:"exec_records"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &metrics); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("metrics: %d %v", rec.Code, err)
	}
	if m := metrics.Execs; m.Records != share+2 || m.Running != share || m.Finished != 2 || m.Owners != 3 ||
		len(m.Refused) != 1 || m.Refused["owner"] != 1 {
		t.Fatalf("exec_records in the metrics: %+v", m)
	}
}

// The engine refuses only when every record it holds is unfinished, and
// says so; one exec finishing makes room for the next.
func TestTheEngineRefusesOnlyWhenItsRecordsAreAllUnfinished(t *testing.T) {
	x := newExecTestEngine()
	engineLimit, share, perContainer := execLimits[execEngine].records, execLimits[execOwner].records, execLimits[execContainer].records
	var first string
	for j := range engineLimit / share {
		owner := engineID()
		ctx := withViewer(context.Background(), owner)
		for range share / perContainer {
			c := x.container("job-"+string(rune('a'+j))+"-db", owner)
			for range perContainer {
				id := x.mustCreate(t, ctx, c)
				x.begin(t, id)
				if first == "" {
					first = id
				}
			}
		}
	}
	late := x.container("late-db", "")
	_, err := x.create(context.Background(), late, execTestPoll)
	wantExecRefusal(t, err, "exec record limit reached: the engine holds 16384 exec records, as many as it may, and none it may take yet: "+
		"they are running, just created, or just ended for a job within its share")

	x.finish(first, 0)
	x.mustCreate(t, context.Background(), late)
	if status, _, _ := x.inspect(t, first); status != http.StatusNotFound {
		t.Fatalf("the one finished exec answers %d, want it evicted", status)
	}
	if refused, dropped, records := x.counts(); refused["engine"] != 1 || dropped["evicted_finished"] != 1 || records != engineLimit {
		t.Fatalf("refused %v dropped %v, %d records", refused, dropped, records)
	}
}

// A job's execs are bounded by what their commands and environment hold
// too: one that fills that share is refused, by a message that says so,
// another job is not, and a finished one's bytes are given back.
func TestAJobsExecsAreBoundedInBytes(t *testing.T) {
	x := newExecTestEngine()
	jobA := engineID()
	asA := withViewer(context.Background(), jobA)
	c := x.container("job-a-db", jobA)
	big := `{"Cmd":["true"],"Env":["BLOB=` + strings.Repeat("x", 240<<10) + `"]}`
	var ids []string
	var err error
	for len(ids) < 100 { // 16 MiB is 68 of them
		var id string
		if id, err = x.create(asA, c, big); err != nil {
			break
		}
		x.begin(t, id) // started, as a client does: never-started ones have a limit of their own
		ids = append(ids, id)
	}
	var api apiError
	if !errors.As(err, &api) || api.code != http.StatusConflict ||
		!strings.HasPrefix(api.message, "exec record limit reached: this job's containers hold "+strconv.Itoa(len(ids))+" unfinished execs whose commands and environment take ") ||
		!strings.HasSuffix(api.message, "would pass the 16 MiB one job may hold") {
		t.Fatalf("after %d creates: %v", len(ids), err)
	}
	if len(ids) < 60 || len(ids) > 70 {
		t.Fatalf("%d creates of 240 KiB fit in 16 MiB", len(ids))
	}
	if _, err := x.create(withRequestFamily(context.Background(), "job-b"), x.container("job-b-db", ""), big); err != nil {
		t.Fatalf("another job's create: %v", err)
	}
	x.finish(ids[0], 0)
	if _, err := x.create(asA, c, big); err != nil {
		t.Fatalf("a create after one finished: %v", err)
	}
	if refused, dropped, _ := x.counts(); refused["owner_bytes"] != 1 || dropped["evicted_finished"] != 1 {
		t.Fatalf("refused %v dropped %v", refused, dropped)
	}
}

// The incident: a job's integration tests start 8 Postgres containers, and
// a wait strategy polls each with one exec after another (create, start,
// inspect when the stream ends). Every 100 ms on each for 6 minutes is
// 28800 execs, 24000 of them within 5 minutes: the table refused every create
// once it held 4096 records younger than 5 minutes ("exec record limit
// reached", 51 s in). Now none is refused, every exit is read, and the table
// stays within the containers' limits.
func TestPollingExecsOfEightContainersNeverMeetTheLimit(t *testing.T) {
	x := newExecTestEngine()
	job := engineID()
	ctx := withViewer(context.Background(), job)
	var dbs []*dockerContainer
	for i := range 8 {
		dbs = append(dbs, x.container("it-postgres-"+string(rune('1'+i)), job))
	}
	polls := 0
	for round := range int(6 * time.Minute / (100 * time.Millisecond)) {
		x.advance(100 * time.Millisecond)
		for i, c := range dbs {
			code := int32(2) // pg_isready: no response
			if round > 50*(i+1) {
				code = 0
			}
			id, err := x.create(ctx, c, execTestPoll)
			if err != nil {
				t.Fatalf("poll %d (round %d, %s): %v", polls, round, c.Name, err)
			}
			x.begin(t, id)
			x.finish(id, code)
			if status, running, exit := x.inspect(t, id); status != http.StatusOK || running || exit != int(code) {
				t.Fatalf("poll %d: inspect %d running %v exit %d, want exit %d", polls, status, running, exit, code)
			}
			polls++
		}
	}
	refused, _, records := x.counts()
	if len(refused) != 0 || records > execLimits[execOwner].records {
		t.Fatalf("after %d polls: refused %v, %d records", polls, refused, records)
	}
}

// A full engine is relieved from the owner holding the most first: owners
// past their fair share give any record but a running one, however young,
// and a job within its share keeps its exec that has just ended (to be
// inspected) and the one it has just created, though older than any of
// theirs. Running execs stay.
func TestTheEngineIsRelievedFromTheOwnerHoldingTheMost(t *testing.T) {
	x := newExecTestEngine()
	asVictim := withRequestFamily(context.Background(), "victim")
	victimDB := x.container("victim-db", "")
	ended := x.poll(t, asVictim, victimDB, 5) // its stream ended; the inspect is still to come
	young := x.mustCreate(t, asVictim, victimDB)
	x.advance(time.Millisecond)

	engineLimit, share, perContainer := execLimits[execEngine].records, execLimits[execOwner].records, execLimits[execContainer].records
	var hostile []string
	var running []string
	left := engineLimit - 2
	for j := 0; left > 0; j++ {
		owner := engineID()
		hostile = append(hostile, "viewer "+owner)
		ctx := withViewer(context.Background(), owner)
		var c *dockerContainer
		for k := range min(share, left) {
			if k%perContainer == 0 {
				c = x.container("hostile-"+string(rune('a'+j))+"-"+string(rune('0'+k/perContainer)), owner)
			}
			if j == 0 && k < perContainer {
				id := x.mustCreate(t, ctx, c)
				x.begin(t, id)
				running = append(running, id)
			} else {
				x.poll(t, ctx, c, 0) // younger than the victim's
			}
			left--
		}
	}
	if _, _, records := x.counts(); records != engineLimit {
		t.Fatalf("%d records, want the engine full at %d", records, engineLimit)
	}

	// Past the inspect grace: only who holds the most keeps the victim's.
	x.advance(execInspectGrace)
	x.mustCreate(t, asVictim, victimDB)
	if status, _, exit := x.inspect(t, ended); status != http.StatusOK || exit != 5 {
		t.Fatalf("the victim's ended exec answers %d exit %d, want 200 exit 5", status, exit)
	}
	if status, running, _ := x.inspect(t, young); status != http.StatusOK || running {
		t.Fatalf("the victim's young exec answers %d running %v", status, running)
	}
	x.begin(t, young)
	for _, id := range running {
		if status, running, _ := x.inspect(t, id); status != http.StatusOK || !running {
			t.Fatalf("a running exec answers %d running %v", status, running)
		}
	}
	lowWater := execLimits[execEngine].lowWater().records
	if _, dropped, records := x.counts(); dropped["evicted_finished"] != uint64(engineLimit-lowWater+1) ||
		dropped["evicted_unstarted"] != 0 || records != lowWater {
		t.Fatalf("dropped %v, %d records", dropped, records)
	}
	// Taken evenly from the largest: what each hostile owner holds now
	// differs by one at most.
	least, most := engineLimit, 0
	for _, key := range hostile {
		n := x.execTable.owners[key].records
		least, most = min(least, n), max(most, n)
	}
	if most-least > 1 || most > share-(engineLimit-lowWater)/len(hostile)+1 {
		t.Fatalf("hostile owners hold %d to %d records", least, most)
	}
}

// A job within its fair share of a full engine keeps the exec that ended
// less than execInspectGrace ago and the one it has just created: the
// create that would need them meets the engine's limit instead. Once its
// ended exec is older than that, it goes.
func TestAJobWithinItsShareKeepsItsJustEndedExecs(t *testing.T) {
	x := newExecTestEngine()
	asVictim := withRequestFamily(context.Background(), "victim")
	victimDB := x.container("victim-db", "")
	ended := x.poll(t, asVictim, victimDB, 5)
	young := x.mustCreate(t, asVictim, victimDB)

	engineLimit, share, perContainer := execLimits[execEngine].records, execLimits[execOwner].records, execLimits[execContainer].records
	left := engineLimit - 2
	for j := 0; left > 0; j++ {
		owner := engineID()
		ctx := withViewer(context.Background(), owner)
		var c *dockerContainer
		for k := range min(share, left) {
			if k%perContainer == 0 {
				c = x.container("busy-"+string(rune('a'+j))+"-"+string(rune('0'+k/perContainer)), owner)
			}
			x.begin(t, x.mustCreate(t, ctx, c))
			left--
		}
	}
	other := x.container("other-db", "")
	asOther := withRequestFamily(context.Background(), "other")
	x.advance(execInspectGrace - time.Second)
	_, err := x.create(asOther, other, execTestPoll)
	wantExecRefusal(t, err, "exec record limit reached: the engine holds 16384 exec records, as many as it may, and none it may take yet: "+
		"they are running, just created, or just ended for a job within its share")
	if status, _, exit := x.inspect(t, ended); status != http.StatusOK || exit != 5 {
		t.Fatalf("the job's just-ended exec answers %d exit %d", status, exit)
	}

	x.advance(time.Second)
	x.mustCreate(t, asOther, other)
	if status, _, _ := x.inspect(t, ended); status != http.StatusNotFound {
		t.Fatalf("the job's exec ended %v ago answers %d, want it evicted", execInspectGrace, status)
	}
	x.begin(t, young)
	if refused, dropped, _ := x.counts(); refused["engine"] != 1 || dropped["evicted_finished"] != 1 || dropped["evicted_unstarted"] != 0 {
		t.Fatalf("refused %v dropped %v", refused, dropped)
	}
}

// An owner holds at most execUnstartedShare execs created
// execUnstartedGrace ago or more and not started; the next is refused, by a
// message naming that limit, until one starts, its container exits, or one
// is older than execStartGrace (evicted then). Younger ones are on their way
// to their start (a burst of pollers) and count only toward
// execUnstartedBackstop, which has a refusal of its own.
func TestAnOwnersNeverStartedExecsAreBounded(t *testing.T) {
	x := newExecTestEngine()
	jobA := engineID()
	asA := withViewer(context.Background(), jobA)
	a := x.container("job-a-db", jobA)
	wantUnstarted := func(owner, engine int) {
		t.Helper()
		x.mu.Lock()
		defer x.mu.Unlock()
		got := 0
		if sc := x.execTable.owners["viewer "+jobA]; sc != nil {
			got = sc.queues[execUnstarted].n
		}
		if got != owner || x.execTable.engine.queues[execUnstarted].n != engine {
			t.Fatalf("unstarted: the job %d, the engine %d; want %d and %d", got, x.execTable.engine.queues[execUnstarted].n, owner, engine)
		}
	}

	// A burst of 200 within the grace: all on their way to their start.
	var ids []string
	for range 200 {
		ids = append(ids, x.mustCreate(t, asA, a))
	}
	wantUnstarted(200, 200)

	// Older than the grace, they count.
	x.advance(execUnstartedGrace)
	_, err := x.create(asA, a, execTestPoll)
	wantExecRefusal(t, err, "exec record limit reached: this job has 200 execs created more than 2 s ago and not started, "+
		"and one job may have 64; start an exec when you create it")

	// Started ones no longer count: 63 old and young ones are admitted.
	for _, id := range ids[:137] {
		x.begin(t, id)
	}
	wantUnstarted(63, 63)
	x.mustCreate(t, asA, a)
	x.mustCreate(t, asA, a)
	wantUnstarted(65, 65)

	// Past execStartGrace the oldest go to make room: 65 old, two evicted.
	x.advance(execStartGrace)
	x.mustCreate(t, asA, a)
	wantUnstarted(64, 64)
	if status, _, _ := x.inspect(t, ids[137]); status != http.StatusNotFound {
		t.Fatalf("the oldest never-started exec answers %d, want it evicted", status)
	}

	// Its container's exit finishes them: none is unstarted any more.
	x.mu.Lock()
	a.Phase, a.RuntimeID = "exited", ""
	x.endContainerExecsLocked(a)
	x.mu.Unlock()
	wantUnstarted(0, 0)
	x.mustCreate(t, asA, x.container("job-a-web", jobA))
	wantUnstarted(1, 1)

	// The backstop: 512 young ones of a job at once, then a refusal of its own.
	asB := withRequestFamily(context.Background(), "job-b")
	b := x.container("job-b-db", "")
	for range execUnstartedBackstop("family job-b") {
		x.mustCreate(t, asB, b)
	}
	_, err = x.create(asB, b, execTestPoll)
	wantExecRefusal(t, err, "exec record limit reached: this job has 512 execs created and not yet started, the most one job may have at once")

	// The machine's own requests have 256 old ones.
	machine := x.container("machine-db", "")
	for range execUnstartedShare("") {
		x.mustCreate(t, context.Background(), machine)
	}
	x.advance(execUnstartedGrace)
	_, err = x.create(context.Background(), machine, execTestPoll)
	wantExecRefusal(t, err, "exec record limit reached: requests on the machine's socket that name no family have 256 execs "+
		"created more than 2 s ago and not started, and they may have 256; start an exec when you create it")

	refused, dropped, _ := x.counts()
	if refused["owner_unstarted"] != 2 || refused["owner_unstarted_young"] != 1 || dropped["evicted_unstarted"] != 2 {
		t.Fatalf("refused %v dropped %v", refused, dropped)
	}
}
