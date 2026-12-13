package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// tryDrop takes the lock alone when nothing holds it or waits to drop: a
// test's check that nothing holds the lock.
func (l *imageLock) tryDrop(op string) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.uses > 0 || l.transfers > 0 || l.dropper != nil {
		return nil, false
	}
	h := &imageHold{kind: imageDrop, op: op, asked: time.Now()}
	if !l.admitLocked(h) {
		return nil, false // unreachable: nothing holds it
	}
	l.grantLocked(h)
	return l.releaser(h), true
}

// acquired runs take in a goroutine and returns its release once it has
// the lock.
func acquiring(take func() (func(), error)) <-chan func() {
	got := make(chan func(), 1)
	go func() {
		release, err := take()
		if err != nil {
			close(got)
			return
		}
		got <- release
	}()
	return got
}

// promptly waits for the lock, failing the test after two seconds.
func promptly(t *testing.T, what string, got <-chan func()) func() {
	t.Helper()
	select {
	case release, ok := <-got:
		if !ok {
			t.Fatalf("%s: the wait ended without the lock", what)
		}
		return release
	case <-time.After(2 * time.Second):
		t.Fatalf("%s did not get the image lock in 2 s", what)
		return nil
	}
}

// stillWaiting checks that the lock has not been taken after 100 ms.
func stillWaiting(t *testing.T, what string, got <-chan func()) {
	t.Helper()
	select {
	case release := <-got:
		if release != nil {
			release()
		}
		t.Fatalf("%s got the image lock, want it to wait", what)
	case <-time.After(100 * time.Millisecond):
	}
}

// waitingDrop waits until a drop is under way in phase.
func waitingDrop(t *testing.T, l *imageLock, phase dropPhase) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		l.mu.Lock()
		now := l.phase
		l.mu.Unlock()
		if now == phase {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the drop is %q, want %q", now, phase)
		}
		time.Sleep(time.Millisecond)
	}
}

// The incident of 2026-12-09: one job's pull held the lock for four
// minutes, another family's reap waited to drop its names, and every create
// on the machine waited behind the reap. Here a drop waiting for a transfer
// keeps the door open: other jobs' creates, inspects and pulls go on, and
// the drop runs once the transfer is over.
func TestADropWaitingForAPullHoldsUpNoCreateOrOtherPull(t *testing.T) {
	t.Parallel()
	var l imageLock
	ctx := context.Background()
	pull, err := l.transfer(ctx, "pull gcr.io/big:1", "job aaaaaaaaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	dropped := acquiring(func() (func(), error) { return l.drop(ctx, "remove family image names", "job bbbbbbbbbbbb") })
	waitingDrop(t, &l, dropAwaitTransfers)

	create := promptly(t, "another job's create while a drop waits for a pull", acquiring(func() (func(), error) {
		return l.use(ctx, "create alpine:3.23", "job cccccccccccc")
	}))
	inspect := promptly(t, "an inspect while a drop waits for a pull", acquiring(func() (func(), error) {
		return l.use(ctx, "inspect alpine:3.23", "machine")
	}))
	otherPull := promptly(t, "another job's pull while a drop waits for a pull", acquiring(func() (func(), error) {
		return l.transfer(ctx, "pull postgres:16", "job dddddddddddd")
	}))
	stillWaiting(t, "the drop while pulls run", dropped)
	create()
	inspect()
	otherPull()
	stillWaiting(t, "the drop while the long pull runs", dropped)
	pull()
	release := promptly(t, "the drop once the pulls are over", dropped)
	release()
	if snap := l.snapshot(); snap.Uses != 0 || snap.Transfers != 0 || snap.Drop != "" || len(snap.Holders) != 0 {
		t.Fatalf("after every release: %+v", snap)
	}
}

// Once no transfer runs, a drop shuts the door: it waits only for the uses
// in flight, and nothing starts until it has run.
func TestADropShutsTheDoorOnlyOnceNoTransferRuns(t *testing.T) {
	t.Parallel()
	var l imageLock
	ctx := context.Background()
	pull, _ := l.transfer(ctx, "pull a:1", "job a")
	create, _ := l.use(ctx, "create b:1", "job b")
	dropped := acquiring(func() (func(), error) { return l.drop(ctx, "rmi c:1", "job c") })
	waitingDrop(t, &l, dropAwaitTransfers)
	pull()
	waitingDrop(t, &l, dropDrainUses)
	late := acquiring(func() (func(), error) { return l.use(ctx, "inspect d:1", "job d") })
	latePull := acquiring(func() (func(), error) { return l.transfer(ctx, "pull e:1", "job e") })
	stillWaiting(t, "a use while the drop waits for the uses in flight", late)
	stillWaiting(t, "the drop while a use is in flight", dropped)
	create()
	release := promptly(t, "the drop once the uses are over", dropped)
	stillWaiting(t, "a use while the drop holds the lock", late)
	stillWaiting(t, "a transfer while the drop holds the lock", latePull)
	release()
	promptly(t, "a use after the drop", late)()
	promptly(t, "a transfer after the drop", latePull)()
}

// Pulls that overlap without a gap would keep a drop waiting for ever: after
// imageDropPatience no new transfer starts. Uses still do.
func TestAPatientDropStopsNewTransfersButNotUses(t *testing.T) {
	old := imageDropPatience
	imageDropPatience = 50 * time.Millisecond
	t.Cleanup(func() { imageDropPatience = old })
	var l imageLock
	ctx := context.Background()
	first, _ := l.transfer(ctx, "pull a:1", "job a")
	dropped := acquiring(func() (func(), error) { return l.drop(ctx, "prune images", "machine") })
	waitingDrop(t, &l, dropAwaitTransfers)
	second := promptly(t, "a pull before the drop's patience ran out", acquiring(func() (func(), error) {
		return l.transfer(ctx, "pull b:1", "job b")
	}))
	first()
	deadline := time.Now().Add(2 * time.Second)
	for !l.snapshot().TransfersGated {
		if time.Now().After(deadline) {
			t.Fatal("the drop's patience did not stop new transfers")
		}
		time.Sleep(time.Millisecond)
	}
	gated := acquiring(func() (func(), error) { return l.transfer(ctx, "pull c:1", "job c") })
	stillWaiting(t, "a pull once the drop's patience ran out", gated)
	promptly(t, "a create once the drop's patience ran out", acquiring(func() (func(), error) {
		return l.use(ctx, "create d:1", "job d")
	}))()
	second()
	promptly(t, "the drop once the last pull is over", dropped)()
	promptly(t, "the held-back pull after the drop", gated)()
	if l.snapshot().TransfersGated {
		t.Fatal("the gate outlived the drop")
	}
}

// When a drop is done, the uses and transfers that waited for it go before
// the next drop shuts the door, however the waiters wake: here the next drop
// checks first, the order that let it shut the door at once.
func TestTheHoldsADropKeptWaitingGoBeforeTheNextDrop(t *testing.T) {
	t.Parallel()
	var l imageLock
	l.mu.Lock()
	l.holds = map[*imageHold]struct{}{}
	wait := func(h *imageHold) {
		t.Helper()
		if l.admitLocked(h) {
			t.Fatalf("%s took the lock while a drop held it", h.op)
		}
		l.holds[h], h.waited = struct{}{}, true
	}
	first := &imageHold{kind: imageDrop, op: "rmi a:1", asked: time.Now()}
	if !l.admitLocked(first) {
		t.Fatal("the first drop did not take a free lock")
	}
	l.grantLocked(first)
	create := &imageHold{kind: imageUse, op: "create b:1", asked: time.Now()}
	pull := &imageHold{kind: imageTransfer, op: "pull c:1", asked: time.Now()}
	next := &imageHold{kind: imageDrop, op: "rmi d:1", asked: time.Now()}
	wait(create)
	wait(pull)
	wait(next)
	l.mu.Unlock()
	l.releaser(first)()

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.admitLocked(next) || l.phase >= dropDrainUses {
		t.Fatalf("the next drop shut the door (%s) before the create and pull that waited for the last one", l.phase)
	}
	for _, h := range []*imageHold{create, pull} {
		if !l.admitLocked(h) {
			t.Fatalf("%s, which waited for the last drop, was kept out by the next one", h.op)
		}
		l.grantLocked(h)
	}
	if l.owed != 0 {
		t.Fatalf("%d holds still owed once each had the lock", l.owed)
	}
	if l.admitLocked(next) {
		t.Fatal("the next drop took the lock while the pull ran")
	}
	if l.phase != dropAwaitTransfers {
		t.Fatalf("the next drop is %q while a transfer runs, want waiting_for_transfers", l.phase)
	}
}

// A burst of drops queued back to back (one job's parallel rmi or tag)
// while another job creates: each create waits for one drop at most, never
// for the burst.
func TestABurstOfDropsHoldsEachCreateUpForOneDropAtMost(t *testing.T) {
	t.Parallel()
	const drops, creates, hold = 10, 6, 30 * time.Millisecond
	var l imageLock
	ctx := context.Background()
	var mu sync.Mutex
	var starts []time.Time
	type wait struct{ asked, got time.Time }
	var waits []wait
	first, _ := l.drop(ctx, "rmi burst:0", "job a")
	var wg sync.WaitGroup
	for i := 1; i < drops; i++ {
		wg.Go(func() {
			release, err := l.drop(ctx, fmt.Sprintf("rmi burst:%d", i), "job a")
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			starts = append(starts, time.Now())
			mu.Unlock()
			time.Sleep(hold)
			release()
		})
	}
	deadline := time.Now().Add(2 * time.Second)
	for l.snapshot().Waiting < drops-1 {
		if time.Now().After(deadline) {
			t.Fatalf("the burst did not queue: %+v", l.snapshot())
		}
		time.Sleep(time.Millisecond)
	}
	for i := range creates {
		wg.Go(func() {
			time.Sleep(time.Duration(i) * hold / 2)
			asked := time.Now()
			release, err := l.use(ctx, fmt.Sprintf("create c:%d", i), "job b")
			if err != nil {
				t.Error(err)
				return
			}
			got := time.Now()
			mu.Lock()
			waits = append(waits, wait{asked, got})
			mu.Unlock()
			release()
		})
	}
	time.Sleep(hold)
	first()
	wg.Wait()
	for i, w := range waits {
		overlapped := 0
		for _, s := range starts {
			if s.After(w.asked) && s.Before(w.got) {
				overlapped++
			}
		}
		if overlapped > 1 {
			t.Errorf("create %d waited %s, through %d drops of the burst; want one at most", i, w.got.Sub(w.asked), overlapped)
		}
	}
}

// A drop the transfers keep out for imageDropGiveUp gives up: its request
// is refused with imageStoreBusyError, counted and logged, and the gate its
// patience put on new transfers goes with it.
func TestADropThatCannotRunGivesUpAndLiftsItsGate(t *testing.T) {
	oldPatience, oldGiveUp, oldLog := imageDropPatience, imageDropGiveUp, imageLockLogf
	imageDropPatience, imageDropGiveUp = 20*time.Millisecond, 150*time.Millisecond
	var mu sync.Mutex
	var lines []string
	imageLockLogf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() { imageDropPatience, imageDropGiveUp, imageLockLogf = oldPatience, oldGiveUp, oldLog })
	var l imageLock
	ctx := context.Background()
	pull, _ := l.transfer(ctx, "pull gcr.io/big:1", "job a")
	defer pull()
	failed := make(chan error, 1)
	go func() {
		release, err := l.drop(ctx, "rmi alpine:3.23", "job b")
		if release != nil {
			release()
		}
		failed <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !l.snapshot().TransfersGated {
		if time.Now().After(deadline) {
			t.Fatal("the drop's patience did not gate new transfers")
		}
		time.Sleep(time.Millisecond)
	}
	gated := acquiring(func() (func(), error) { return l.transfer(ctx, "pull postgres:16", "job c") })
	select {
	case err := <-failed:
		var busy *imageStoreBusyError
		if !errors.As(err, &busy) || !strings.Contains(err.Error(), "images are being pulled") ||
			!strings.Contains(err.Error(), `"rmi alpine:3.23"`) {
			t.Fatalf("a drop that could not run returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the drop did not give up")
	}
	promptly(t, "a pull the drop had gated, once it gave up", gated)()
	snap := l.snapshot()
	if snap.Kinds.Drop.GaveUp != 1 || snap.TransfersGated || snap.Drop != "" {
		t.Fatalf("after the drop gave up: %+v", snap)
	}
	mu.Lock()
	defer mu.Unlock()
	if logged := strings.Join(lines, "\n"); !strings.Contains(logged, `"rmi alpine:3.23" (job b) gave up after`) ||
		!strings.Contains(logged, `behind transfer "pull gcr.io/big:1" (job a) held`) {
		t.Fatalf("no line for the drop that gave up; logged:\n%s", logged)
	}
}

// A wait of imageLockSlow is logged while it lasts, naming what holds the
// lock and for how long, counted, and kept as the latest slow wait of its
// kind. A job's use or transfer held up is the engine's latest slow wait; a
// drop waiting for the transfers holds up no one else and is not.
func TestASlowWaitIsLoggedWithItsHolderAndCounted(t *testing.T) {
	oldSlow, oldLog := imageLockSlow, imageLockLogf
	var mu sync.Mutex
	var lines []string
	imageLockSlow = 50 * time.Millisecond
	imageLockLogf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() { imageLockSlow, imageLockLogf = oldSlow, oldLog })
	logged := func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(lines, "\n")
	}
	awaitLine := func(want string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for !strings.Contains(logged(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("no log line with %q; logged:\n%s", want, logged())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	var l imageLock
	ctx := context.Background()

	// A drop waits for a pull.
	pull, _ := l.transfer(ctx, "pull gcr.io/big:1", "job aaaaaaaaaaaa")
	dropped := acquiring(func() (func(), error) {
		return l.drop(ctx, "remove family image names", "job bbbbbbbbbbbb")
	})
	awaitLine(`"remove family image names" (job bbbbbbbbbbbb) has waited`)
	awaitLine(`behind transfer "pull gcr.io/big:1" (job aaaaaaaaaaaa) held`)
	snap := l.snapshot()
	if snap.SlowWaitsTotal != 1 || snap.Kinds.Drop.Slow != 1 || snap.Waiting != 1 {
		t.Fatalf("while the drop waits: %+v", snap)
	}
	last := snap.Kinds.Drop.LastSlowWait
	if last == nil || last.Done || last.Op != "remove family image names" || last.Owner != "job bbbbbbbbbbbb" ||
		len(last.HeldBy) != 1 || last.HeldBy[0].Op != "pull gcr.io/big:1" || last.HeldBy[0].Kind != "transfer" || last.WaitedMs < 50 {
		t.Fatalf("the drop's latest slow wait while it waits: %+v", last)
	}
	if snap.LastSlowWait != nil {
		t.Fatalf("a drop waiting for a pull is the engine's latest slow wait: %+v", snap.LastSlowWait)
	}
	pull()
	promptly(t, "the drop", dropped)()
	awaitLine(`"remove family image names" (job bbbbbbbbbbbb) got the lock after`)
	snap = l.snapshot()
	if last := snap.Kinds.Drop.LastSlowWait; last == nil || !last.Done || last.WaitedMs < 50 {
		t.Fatalf("the drop's latest slow wait once done: %+v", last)
	}
	if snap.Kinds.Drop.Waited != 1 || snap.Kinds.Drop.MaxWaitUsec < 50_000 || snap.Kinds.Transfer.Acquired != 1 || snap.Kinds.Transfer.Waited != 0 {
		t.Fatalf("counters: %+v", snap.Kinds)
	}

	// A create waits behind a drop that waits for a long use.
	long, _ := l.use(ctx, "archive of container cccccccccccc", "machine")
	dropped = acquiring(func() (func(), error) { return l.drop(ctx, "rmi alpine:3.23", "job dddddddddddd") })
	waitingDrop(t, &l, dropDrainUses)
	create := acquiring(func() (func(), error) { return l.use(ctx, "create alpine:3.23", "job eeeeeeeeeeee") })
	awaitLine(`"create alpine:3.23" (job eeeeeeeeeeee) has waited`)
	awaitLine(`behind drop "rmi alpine:3.23" (job dddddddddddd) waiting`)
	awaitLine(`for the uses to end; use "archive of container cccccccccccc" (machine) held`)
	last = l.snapshot().LastSlowWait
	if last == nil || last.Kind != "use" || last.Op != "create alpine:3.23" || last.Done || len(last.HeldBy) != 2 ||
		last.HeldBy[0].Kind != "drop" || last.HeldBy[0].Phase != "draining_uses" {
		t.Fatalf("the engine's latest slow wait while a create waits: %+v", last)
	}
	long()
	promptly(t, "the drop", dropped)()
	promptly(t, "the create", create)()
	if last := l.snapshot().LastSlowWait; last == nil || !last.Done || last.Op != "create alpine:3.23" {
		t.Fatalf("the engine's latest slow wait once the create ran: %+v", last)
	}
}

// A wait ends with its request, and a drop that gives up opens the door it
// had shut.
func TestAWaitEndsWithItsRequest(t *testing.T) {
	t.Parallel()
	var l imageLock
	create, _ := l.use(context.Background(), "create a:1", "job a")
	ctx, cancel := context.WithCancel(context.Background())
	failed := make(chan error, 1)
	go func() {
		release, err := l.drop(ctx, "rmi b:1", "job b")
		if release != nil {
			release()
		}
		failed <- err
	}()
	waitingDrop(t, &l, dropDrainUses)
	late := acquiring(func() (func(), error) { return l.use(context.Background(), "inspect c:1", "job c") })
	stillWaiting(t, "a use behind a draining drop", late)
	cancel()
	select {
	case err := <-failed:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the abandoned drop returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the drop did not stop waiting when its request ended")
	}
	promptly(t, "a use after the drop gave up", late)()
	create()
	if snap := l.snapshot(); snap.Kinds.Drop.Abandoned != 1 || snap.Drop != "" {
		t.Fatalf("after the drop gave up: %+v", snap)
	}
}

// tryDrop takes the lock only when nothing holds it.
func TestTryDropTakesOnlyAFreeLock(t *testing.T) {
	t.Parallel()
	var l imageLock
	use, _ := l.use(context.Background(), "inspect a:1", "")
	if _, ok := l.tryDrop("test"); ok {
		t.Fatal("tryDrop took a lock a use held")
	}
	use()
	release, ok := l.tryDrop("test")
	if !ok {
		t.Fatal("tryDrop did not take a free lock")
	}
	if _, ok := l.tryDrop("test"); ok {
		t.Fatal("tryDrop took a lock a drop held")
	}
	release()
	release() // a second release is a no-op
	if snap := l.snapshot(); snap.Drop != "" || snap.Uses != 0 {
		t.Fatalf("after release: %+v", snap)
	}
}

// Whatever the mix, a drop holds the lock alone, and every holder gets it.
func TestTheImageLockKeepsADropAlone(t *testing.T) {
	old := imageDropPatience
	imageDropPatience = 20 * time.Millisecond
	t.Cleanup(func() { imageDropPatience = old })
	var l imageLock
	var shared, dropping atomic.Int32
	var bad atomic.Value
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(uint64(i), 7))
			for range 200 {
				kind := imageHoldKind(r.IntN(3))
				release, err := l.acquire(context.Background(), kind, kind.String(), "")
				if err != nil {
					bad.Store(err.Error())
					return
				}
				if kind == imageDrop {
					if dropping.Add(1) != 1 || shared.Load() != 0 {
						bad.Store("a drop shared the lock")
					}
					time.Sleep(time.Duration(r.IntN(50)) * time.Microsecond)
					dropping.Add(-1)
				} else {
					shared.Add(1)
					if dropping.Load() != 0 {
						bad.Store("a " + kind.String() + " shared the lock with a drop")
					}
					time.Sleep(time.Duration(r.IntN(200)) * time.Microsecond)
					shared.Add(-1)
				}
				release()
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("holders still waiting after 30 s: %+v", l.snapshot())
	}
	if why := bad.Load(); why != nil {
		t.Fatal(why)
	}
	snap := l.snapshot()
	if got := snap.Kinds.Use.Acquired + snap.Kinds.Transfer.Acquired + snap.Kinds.Drop.Acquired; got != 32*200 {
		t.Fatalf("acquired %d times, want %d", got, 32*200)
	}
}
