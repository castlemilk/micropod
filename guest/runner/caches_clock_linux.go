package main

import (
	"log"
	"sync"
	"time"
)

// The janitor's idle ages (live trim's and an idle Go build cache's cap trim's
// eviction.liveTrimIdleSeconds, eviction.capIdleSeconds) compare wall-clock
// times: an entry's mtime, a unit's last use. The guest's wall clock is
// stepped forward when the Mac wakes from sleep (the VMM pushes CLOCK,
// vmm-core ctrl.rs; guest init steps CLOCK_REALTIME, boot_clock), while its
// monotonic clock does not move across the sleep: the guest's virtual
// counter follows the host's mach_absolute_time, which stops while the Mac
// sleeps, and the guest kernel is never told it was suspended, so its
// CLOCK_BOOTTIME stays equal to CLOCK_MONOTONIC. After a 7-hour sleep every
// entry a paused build had marked used would look 7 hours older than the
// time the machine ran since. cacheClock notices each forward step (wall
// elapsed less monotonic elapsed between two looks: the janitor's every
// poll, and every cutoff asked for) and a cutoff moves back by every step it
// noticed after that cutoff.

// clockReading is the wall clock and the monotonic time since the engine
// started, read together.
type clockReading struct {
	wall time.Time
	mono time.Duration
}

var clockOrigin = time.Now()

// readCacheClock reads both clocks (tests replace it).
var readCacheClock = func() clockReading {
	now := time.Now()
	return clockReading{wall: now.Round(0), mono: now.Sub(clockOrigin)}
}

const (
	// clockStepMin is the least forward step noticed: smaller ones are
	// corrections, not a sleep.
	clockStepMin = 2 * time.Second
	// clockStepsMax bounds the steps kept; the oldest are merged.
	clockStepsMax = 64
	// clockStepsKeep is how far back a step is kept: no cutoff reaches
	// further than the longest idle age the policy allows.
	clockStepsKeep = maxCapIdle
)

// clockStep is one forward step of the wall clock: by how much, and the wall
// time it was noticed at (after the step).
type clockStep struct {
	at time.Time
	by time.Duration
}

type clockSteps struct {
	mu    sync.Mutex
	last  clockReading
	steps []clockStep // oldest first
}

var cacheClock = &clockSteps{}

// observe reads the clocks and notes a forward step of the wall clock since
// the last look. It returns the reading.
func (c *clockSteps) observe() clockReading {
	r := readCacheClock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.last.wall.IsZero() {
		if step := r.wall.Sub(c.last.wall) - (r.mono - c.last.mono); step >= clockStepMin {
			c.steps = append(c.steps, clockStep{at: r.wall, by: step})
			log.Printf("cache janitor: the wall clock stepped forward %s (the Mac slept); idle ages leave that time out", step.Round(time.Second))
		}
	}
	c.last = r
	// What no cutoff can reach any more goes; past clockStepsMax the two
	// oldest merge, at the later time, which keeps every cutoff as far back
	// or further.
	var total time.Duration
	for _, s := range c.steps {
		total += s.by
	}
	for len(c.steps) > 0 && c.steps[0].at.Before(r.wall.Add(-clockStepsKeep-total)) {
		c.steps = c.steps[1:]
	}
	for len(c.steps) > clockStepsMax {
		c.steps[1].by += c.steps[0].by
		c.steps = c.steps[1:]
	}
	return r
}

// cutoff is the wall time before which something was last used longer ago
// than age of the time the machine ran: now less age, moved back by every
// forward step noticed after it.
func (c *clockSteps) cutoff(age time.Duration) time.Time {
	r := c.observe()
	c.mu.Lock()
	defer c.mu.Unlock()
	cut := r.wall.Add(-age)
	for i := len(c.steps) - 1; i >= 0; i-- {
		if c.steps[i].at.After(cut) {
			cut = cut.Add(-c.steps[i].by)
		}
	}
	return cut
}
