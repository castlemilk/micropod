package main

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The engine's lock on its image names (imageLock).
//
// Three kinds of holder take it:
//
//   - A use reads an image and must find it whole until it is done with it.
//     Uses are a create (from the lookup of its image until the container
//     that names the image is the engine's, so that rmi and a family's reap
//     see it holds the image), an inspect, docker cp's view of an image, an
//     export's or a push's selection of what it leases, and a copy-up's view.
//     A use takes milliseconds, or seconds at most.
//   - A transfer writes names while it fetches and unpacks what they name: a
//     pull (CRI's, a family's own, an emulated one) or a load. A transfer of
//     a large image over a slow link holds the lock for minutes.
//   - A drop removes names, and the images they were the last names of. Drops
//     are rmi, a family's names once its owner is gone, a tag that moves a
//     name, and an image prune. A drop holds the lock alone: what it checks
//     (no other name, no container holds the image) must stay true until it
//     has removed what it checked.
//
// Uses and transfers share the lock. This lock replaces a sync.RWMutex, which
// lets no reader in while a writer waits. On 2026-12-09 a family's reap
// waited there for another job's four-minute pull, and every create and
// image inspect on the machine, for every job, waited behind the reap for
// the rest of that pull.
//
// Here a drop first waits for the transfers to end, and keeps the door open
// while it waits. Once no transfer runs, it shuts the door to new uses and
// transfers and waits only for the uses in flight, which are short. A drop
// that has waited imageDropPatience without a moment free of transfers (pulls
// that overlap with no gap) then shuts the door to new transfers, never to
// uses, so that it gets its turn. A drop that still has not run after
// imageDropGiveUp gives up with imageStoreBusyError ("images are being
// pulled; try again"), and its gate goes with it: no drop holds every job's
// pulls back for longer than that.
//
// When a drop is done, the uses and transfers that waited for it go first,
// as a sync.RWMutex lets in the readers that waited for its writer: the next
// drop does not shut the door until each of them has the lock. A burst of
// drops (one job's parallel rmi or tag) holds a create up for one drop at
// most, not for the sum of them.
//
// A wait longer than imageLockSlow is logged while it lasts, naming what
// holds the lock and for how long. It is logged again every imageLockRelog
// and once more when the lock is taken. Waits are counted in
// /micropod/metrics ("image_lock").

type imageHoldKind uint8

const (
	imageUse imageHoldKind = iota
	imageTransfer
	imageDrop
)

func (k imageHoldKind) String() string {
	switch k {
	case imageUse:
		return "use"
	case imageTransfer:
		return "transfer"
	default:
		return "drop"
	}
}

// Variables for tests.
var (
	// imageLockSlow is how long a wait for the image lock goes before it is
	// logged, with what holds the lock, and counted as slow.
	imageLockSlow = 2 * time.Second
	// imageLockRelog is how often a wait still going is logged again.
	imageLockRelog = 30 * time.Second
	// imageDropPatience is how long a drop waits for a moment without
	// transfers before it stops new transfers starting.
	imageDropPatience = 5 * time.Minute
	// imageDropGiveUp is how long a drop waits in all before it gives up,
	// and with it the gate its patience put on new transfers.
	imageDropGiveUp = 10 * time.Minute
	// imageLockLogf is where waits are logged.
	imageLockLogf = log.Printf
)

// imageLockShown is how many holders a log line or the metrics name.
const imageLockShown = 6

type imageHold struct {
	kind  imageHoldKind
	op    string // what it does: "create alpine:3.23", "pull gcr.io/x:1"
	owner string // whose request: "job 0123456789ab", "machine"
	asked time.Time
	got   time.Time // zero while it waits
	// waited: it did not get the lock at once; slow: its wait reached
	// imageLockSlow and was counted.
	waited, slow bool
	// owed: a use or transfer that waited for a drop now done; the next
	// drop does not shut the door until it has the lock.
	owed bool
}

// dropPhase is how far the current drop has come.
type dropPhase uint8

const (
	dropNone           dropPhase = iota
	dropAwaitTransfers           // waits for the transfers; the door is open
	dropDrainUses                // no transfer runs; the door is shut; waits for the uses
	dropHeld
)

func (p dropPhase) String() string {
	switch p {
	case dropAwaitTransfers:
		return "waiting_for_transfers"
	case dropDrainUses:
		return "draining_uses"
	case dropHeld:
		return "held"
	default:
		return ""
	}
}

type imageLock struct {
	mu        sync.Mutex
	changed   chan struct{} // closed, and replaced, when a holder leaves
	uses      int
	transfers int
	dropper   *imageHold // the drop under way: waiting, draining or holding
	phase     dropPhase
	gated     bool // the drop's patience ran out: no transfer starts
	owed      int  // waiting holds owed the lock by a drop now done
	holds     map[*imageHold]struct{}
	kinds     [3]imageLockKindStats
	// lastSlow is each kind's latest wait that reached imageLockSlow, and
	// lastHold the hold that waits, until its record is finished.
	lastSlow [3]*imageLockSlowWait
	lastHold [3]*imageHold
	// gen advances whenever a transfer or drop finishes; dropGen advances
	// only when a drop finishes (invalidating immutable image caches).
	gen     atomic.Uint64
	dropGen atomic.Uint64
}

func (l *imageLock) generation() uint64     { return l.gen.Load() }
func (l *imageLock) dropGeneration() uint64 { return l.dropGen.Load() }
func (l *imageLock) noteChange()            { l.gen.Add(1) }

// imageLockKindStats counts one kind's acquisitions.
type imageLockKindStats struct {
	Acquired uint64 `json:"acquired"`
	// Waited: acquisitions that did not get the lock at once.
	Waited uint64 `json:"waited"`
	// Slow: waits of imageLockSlow or longer, counted when they reach it.
	Slow uint64 `json:"slow"`
	// Abandoned: waits whose request ended first.
	Abandoned uint64 `json:"abandoned"`
	// GaveUp: drops that did not run within imageDropGiveUp.
	GaveUp        uint64 `json:"gave_up"`
	WaitUsecTotal int64  `json:"wait_usec_total"`
	MaxWaitUsec   int64  `json:"max_wait_usec"`
	// LastSlowWait: the kind's latest wait that reached imageLockSlow.
	LastSlowWait *imageLockSlowWait `json:"last_slow_wait,omitempty"`
}

// imageHoldView is one holder, or waiter, as metrics and logs show it.
type imageHoldView struct {
	Kind  string `json:"kind"`
	Op    string `json:"op"`
	Owner string `json:"owner,omitempty"`
	// HeldMs: how long it has held the lock; WaitingMs: how long it has
	// waited for it (a drop waits while others hold it).
	HeldMs    int64  `json:"held_ms,omitempty"`
	WaitingMs int64  `json:"waiting_ms,omitempty"`
	Phase     string `json:"phase,omitempty"`
}

// imageLockSlowWait is a wait that reached imageLockSlow.
type imageLockSlowWait struct {
	// Unix: when the wait began.
	Unix     int64  `json:"unix"`
	Kind     string `json:"kind"`
	Op       string `json:"op"`
	Owner    string `json:"owner,omitempty"`
	WaitedMs int64  `json:"waited_ms"`
	// Done: the lock was taken (or the request ended); WaitedMs is final.
	Done bool `json:"done"`
	// HeldBy: what held the lock, and what waited ahead, when the wait
	// reached imageLockSlow.
	HeldBy []imageHoldView `json:"held_by"`
}

type imageLockKinds struct {
	Use      imageLockKindStats `json:"use"`
	Transfer imageLockKindStats `json:"transfer"`
	Drop     imageLockKindStats `json:"drop"`
}

// imageLockSnapshot is the lock's state and counters for /micropod/metrics.
type imageLockSnapshot struct {
	Uses           int             `json:"uses"`
	Transfers      int             `json:"transfers"`
	Drop           string          `json:"drop,omitempty"`
	TransfersGated bool            `json:"transfers_gated"`
	Waiting        int             `json:"waiting"`
	WaitsTotal     uint64          `json:"waits_total"`
	SlowWaitsTotal uint64          `json:"slow_waits_total"`
	WaitUsecTotal  int64           `json:"wait_usec_total"`
	MaxWaitUsec    int64           `json:"max_wait_usec"`
	SlowAfterMs    int64           `json:"slow_after_ms"`
	Kinds          imageLockKinds  `json:"kinds"`
	Holders        []imageHoldView `json:"holders"`
	// LastSlowWait: the latest use or transfer that waited imageLockSlow or
	// longer, a job's create, inspect or pull held up. A drop that waits for
	// the transfers holds up no one else: it is in Kinds.Drop alone.
	LastSlowWait *imageLockSlowWait `json:"last_slow_wait,omitempty"`
}

// use takes the lock to read an image; release gives it back. It fails only
// when ctx ends first.
func (l *imageLock) use(ctx context.Context, op, owner string) (release func(), err error) {
	return l.acquire(ctx, imageUse, op, owner)
}

// transfer takes the lock to write names while what they name is fetched.
func (l *imageLock) transfer(ctx context.Context, op, owner string) (release func(), err error) {
	return l.acquire(ctx, imageTransfer, op, owner)
}

// drop takes the lock alone, to remove names.
func (l *imageLock) drop(ctx context.Context, op, owner string) (release func(), err error) {
	return l.acquire(ctx, imageDrop, op, owner)
}

func (l *imageLock) acquire(ctx context.Context, kind imageHoldKind, op, owner string) (func(), error) {
	h := &imageHold{kind: kind, op: op, owner: owner, asked: time.Now()}
	l.mu.Lock()
	if l.holds == nil {
		l.holds = map[*imageHold]struct{}{}
	}
	if l.admitLocked(h) {
		l.grantLocked(h)
		l.mu.Unlock()
		return l.releaser(h), nil
	}
	l.holds[h] = struct{}{}
	h.waited = true
	slow := time.NewTimer(imageLockSlow)
	defer slow.Stop()
	var patience, giveUp <-chan time.Time
	var patient *time.Timer
	if kind == imageDrop {
		patient = time.NewTimer(imageDropPatience)
		defer patient.Stop()
		patience = patient.C
		limit := time.NewTimer(imageDropGiveUp)
		defer limit.Stop()
		giveUp = limit.C
	}
	for {
		changed := l.changedLocked()
		l.mu.Unlock()
		select {
		case <-changed:
		case <-slow.C:
			l.mu.Lock()
			l.noteSlowLocked(h)
			l.mu.Unlock()
			slow.Reset(imageLockRelog)
		case <-patience:
			l.mu.Lock()
			if l.dropper != h {
				// Another drop is under way: this one's patience counts
				// again once it is its turn.
				patient.Reset(imageDropPatience)
			} else if l.phase == dropAwaitTransfers && !l.gated {
				l.gated = true
				imageLockLogf("image lock: %s has waited %s for a moment without transfers; no new transfer starts until it has run", describeHold(h), roundWait(time.Since(h.asked)))
			}
			l.mu.Unlock()
		case <-giveUp:
			l.mu.Lock()
			waited := time.Since(h.asked)
			ahead := describeViews(l.aheadLocked(h, time.Now()))
			l.kinds[imageDrop].GaveUp++
			l.abandonLocked(h)
			l.mu.Unlock()
			imageLockLogf("image lock: %s gave up after %s, behind %s: images are being pulled; its request was refused", describeHold(h), roundWait(waited), ahead)
			return nil, &imageStoreBusyError{op: h.op, waited: waited}
		case <-ctx.Done():
			l.mu.Lock()
			l.abandonLocked(h)
			l.mu.Unlock()
			if h.slow {
				imageLockLogf("image lock: %s gave up after %s: its request ended", describeHold(h), roundWait(time.Since(h.asked)))
			}
			return nil, ctx.Err()
		}
		l.mu.Lock()
		if l.admitLocked(h) {
			l.grantLocked(h)
			slowWait := h.slow
			l.mu.Unlock()
			if slowWait {
				imageLockLogf("image lock: %s got the lock after %s", describeHold(h), roundWait(h.got.Sub(h.asked)))
			}
			return l.releaser(h), nil
		}
	}
}

// admitLocked reports whether h may take the lock now. A drop advances its
// phase here: it becomes the drop under way when there is none, shuts the
// door once no transfer runs, and is admitted once the uses are gone.
func (l *imageLock) admitLocked(h *imageHold) bool {
	switch h.kind {
	case imageUse:
		return h.owed || l.phase < dropDrainUses
	case imageTransfer:
		return h.owed || l.phase < dropDrainUses && !l.gated
	}
	if l.dropper == nil {
		l.dropper, l.phase = h, dropAwaitTransfers
	}
	if l.dropper != h {
		return false
	}
	// The holds the last drop kept waiting go first (oweWaitersLocked).
	if l.phase == dropAwaitTransfers && l.transfers == 0 && l.owed == 0 {
		l.phase = dropDrainUses
	}
	return l.phase == dropDrainUses && l.uses == 0
}

// oweWaitersLocked marks every use and transfer waiting now as owed the
// lock, when the drop that kept them waiting is done: the next drop shuts
// the door only once each has had it.
func (l *imageLock) oweWaitersLocked() {
	for h := range l.holds {
		if h.got.IsZero() && h.kind != imageDrop && !h.owed {
			h.owed = true
			l.owed++
		}
	}
}

// paidLocked takes h off the owed holds (it got the lock, or its request
// ended); the last one wakes the drop waiting to shut the door.
func (l *imageLock) paidLocked(h *imageHold) {
	if !h.owed {
		return
	}
	h.owed = false
	if l.owed--; l.owed == 0 {
		l.wakeLocked()
	}
}

func (l *imageLock) grantLocked(h *imageHold) {
	if l.holds == nil {
		l.holds = map[*imageHold]struct{}{}
	}
	h.got = time.Now()
	l.holds[h] = struct{}{}
	l.paidLocked(h)
	switch h.kind {
	case imageUse:
		l.uses++
	case imageTransfer:
		l.transfers++
	default:
		l.phase = dropHeld
	}
	st := &l.kinds[h.kind]
	st.Acquired++
	if !h.waited {
		return
	}
	wait := h.got.Sub(h.asked)
	st.Waited++
	st.WaitUsecTotal += wait.Microseconds()
	st.MaxWaitUsec = max(st.MaxWaitUsec, wait.Microseconds())
	if wait >= imageLockSlow && !h.slow {
		// Admitted as the slow timer fired: counted, not logged.
		h.slow = true
		st.Slow++
	}
	l.finishSlowLocked(h, wait)
}

// finishSlowLocked completes the latest slow wait's record when h is it.
func (l *imageLock) finishSlowLocked(h *imageHold, wait time.Duration) {
	if l.lastHold[h.kind] == h {
		l.lastSlow[h.kind].WaitedMs, l.lastSlow[h.kind].Done = wait.Milliseconds(), true
		l.lastHold[h.kind] = nil
	}
}

func (l *imageLock) releaser(h *imageHold) func() {
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.holds, h)
		switch h.kind {
		case imageUse:
			l.uses--
		case imageTransfer:
			l.transfers--
			l.gen.Add(1)
		default:
			l.dropper, l.phase, l.gated = nil, dropNone, false
			l.gen.Add(1)
			l.dropGen.Add(1)
			l.oweWaitersLocked()
		}
		l.wakeLocked()
	})
}

// abandonLocked takes h, whose request ended or which gave up, off the
// waiters.
func (l *imageLock) abandonLocked(h *imageHold) {
	delete(l.holds, h)
	l.kinds[h.kind].Abandoned++
	l.finishSlowLocked(h, time.Since(h.asked))
	l.paidLocked(h)
	if l.dropper == h {
		l.dropper, l.phase, l.gated = nil, dropNone, false
		l.oweWaitersLocked()
		l.wakeLocked()
	}
}

func (l *imageLock) changedLocked() chan struct{} {
	if l.changed == nil {
		l.changed = make(chan struct{})
	}
	return l.changed
}

func (l *imageLock) wakeLocked() {
	if l.changed != nil {
		close(l.changed)
		l.changed = nil
	}
}

// noteSlowLocked logs h's wait, which has reached imageLockSlow, with what
// holds the lock; the first time, it counts it and keeps it as the latest.
func (l *imageLock) noteSlowLocked(h *imageHold) {
	now := time.Now()
	ahead := l.aheadLocked(h, now)
	if !h.slow {
		h.slow = true
		l.kinds[h.kind].Slow++
		l.lastSlow[h.kind] = &imageLockSlowWait{Unix: h.asked.Unix(), Kind: h.kind.String(), Op: h.op, Owner: h.owner, HeldBy: ahead}
		l.lastHold[h.kind] = h
	}
	if l.lastHold[h.kind] == h {
		l.lastSlow[h.kind].WaitedMs = now.Sub(h.asked).Milliseconds()
	}
	why := "behind " + describeViews(ahead)
	if len(ahead) == 0 {
		why = "with nothing ahead of it"
	}
	imageLockLogf("image lock: %s has waited %s to %s the image store, %s", describeHold(h), roundWait(now.Sub(h.asked)), h.kind.verb(), why)
}

func (k imageHoldKind) verb() string {
	switch k {
	case imageUse:
		return "read"
	case imageTransfer:
		return "write to"
	default:
		return "remove names from"
	}
}

// aheadLocked is what keeps h waiting: every holder, and the drop under way
// when it is not h, oldest first, at most imageLockShown of them.
func (l *imageLock) aheadLocked(h *imageHold, now time.Time) []imageHoldView {
	var ahead []*imageHold
	for o := range l.holds {
		if o == h {
			continue
		}
		if !o.got.IsZero() || o == l.dropper {
			ahead = append(ahead, o)
		}
	}
	return l.viewsLocked(ahead, now)
}

func (l *imageLock) viewsLocked(holds []*imageHold, now time.Time) []imageHoldView {
	slices.SortFunc(holds, func(a, b *imageHold) int {
		// The drop under way first (what a waiter waits behind), then
		// transfers (what the drop waits behind), then the oldest.
		if ra, rb := l.rankLocked(a), l.rankLocked(b); ra != rb {
			return ra - rb
		}
		return a.asked.Compare(b.asked)
	})
	views := make([]imageHoldView, 0, min(len(holds), imageLockShown))
	for _, o := range holds[:min(len(holds), imageLockShown)] {
		v := imageHoldView{Kind: o.kind.String(), Op: o.op, Owner: o.owner}
		if o.got.IsZero() {
			v.WaitingMs = now.Sub(o.asked).Milliseconds()
		} else {
			v.HeldMs = now.Sub(o.got).Milliseconds()
		}
		if o == l.dropper {
			v.Phase = l.phase.String()
		}
		views = append(views, v)
	}
	return views
}

func (l *imageLock) rankLocked(h *imageHold) int {
	switch {
	case h == l.dropper:
		return 0
	case h.kind == imageTransfer:
		return 1
	default:
		return 2
	}
}

// snapshot is the lock's state and counters.
func (l *imageLock) snapshot() imageLockSnapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	kinds := l.kinds
	for k := range kinds {
		kinds[k].LastSlowWait = l.lastSlowLocked(imageHoldKind(k), now)
	}
	snap := imageLockSnapshot{
		Uses: l.uses, Transfers: l.transfers, Drop: l.phase.String(), TransfersGated: l.gated,
		SlowAfterMs: imageLockSlow.Milliseconds(),
		Kinds:       imageLockKinds{Use: kinds[imageUse], Transfer: kinds[imageTransfer], Drop: kinds[imageDrop]},
	}
	var holds []*imageHold
	for h := range l.holds {
		if h.got.IsZero() {
			snap.Waiting++
		}
		holds = append(holds, h)
	}
	snap.Holders = l.viewsLocked(holds, now)
	for _, st := range l.kinds {
		snap.WaitsTotal += st.Waited
		snap.SlowWaitsTotal += st.Slow
		snap.WaitUsecTotal += st.WaitUsecTotal
		snap.MaxWaitUsec = max(snap.MaxWaitUsec, st.MaxWaitUsec)
	}
	snap.LastSlowWait = kinds[imageUse].LastSlowWait
	if last := kinds[imageTransfer].LastSlowWait; last != nil && (snap.LastSlowWait == nil || last.Unix > snap.LastSlowWait.Unix) {
		snap.LastSlowWait = last
	}
	return snap
}

// lastSlowLocked is a copy of kind's latest slow wait, its wait so far when
// it still waits.
func (l *imageLock) lastSlowLocked(kind imageHoldKind, now time.Time) *imageLockSlowWait {
	if l.lastSlow[kind] == nil {
		return nil
	}
	last := *l.lastSlow[kind]
	last.HeldBy = slices.Clone(last.HeldBy)
	if h := l.lastHold[kind]; h != nil {
		last.WaitedMs = now.Sub(h.asked).Milliseconds()
	}
	return &last
}

func describeHold(h *imageHold) string {
	return describeView(imageHoldView{Kind: h.kind.String(), Op: h.op, Owner: h.owner})
}

func describeView(v imageHoldView) string {
	s := fmt.Sprintf("%q", v.Op)
	if v.Owner != "" {
		s += " (" + v.Owner + ")"
	}
	return s
}

func describeViews(views []imageHoldView) string {
	parts := make([]string, 0, len(views))
	for _, v := range views {
		part := v.Kind + " " + describeView(v)
		switch {
		case v.Phase == dropAwaitTransfers.String():
			part += fmt.Sprintf(" waiting %s for the transfers to end", roundWait(time.Duration(v.WaitingMs)*time.Millisecond))
		case v.Phase == dropDrainUses.String():
			part += fmt.Sprintf(" waiting %s for the uses to end", roundWait(time.Duration(v.WaitingMs)*time.Millisecond))
		case v.WaitingMs > 0:
			part += fmt.Sprintf(" waiting %s", roundWait(time.Duration(v.WaitingMs)*time.Millisecond))
		default:
			part += fmt.Sprintf(" held %s", roundWait(time.Duration(v.HeldMs)*time.Millisecond))
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}

func roundWait(d time.Duration) time.Duration {
	if d >= time.Second {
		return d.Round(100 * time.Millisecond)
	}
	return d.Round(time.Millisecond)
}

// imageStoreBusyError is a drop that gave up: transfers held the lock for
// imageDropGiveUp. Its request is refused; a later one may run.
type imageStoreBusyError struct {
	op     string
	waited time.Duration
}

func (e *imageStoreBusyError) Error() string {
	return fmt.Sprintf("images are being pulled on this machine: %q waited %s for them and gave up; try again", e.op, roundWait(e.waited))
}
