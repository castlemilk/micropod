package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// A container that thrashes at its own memory limit is killed, as an OOM
// kill, once the thrash has lasted (docker_memory_pressure_linux.go).
//
// Why the kernel does not do it. At memory.max the kernel reclaims the
// container's file pages before it considers the OOM killer, and it calls
// the OOM killer only when reclaim frees nothing. A container whose
// anonymous memory fills its limit and whose file working set (its
// programs' text, the sources and export data it reads) no longer fits
// beside it always has a file page to reclaim, and refaults it a moment
// later: reclaim always makes progress, so the OOM killer never runs. With no
// swap (the machine has none) the anonymous memory cannot go anywhere. On
// 30 Nov 2026 a gosec job sat that way at 7.95 of its 8 GiB for two hours,
// on 12 CPUs, until its attempt's timeout: memory PSI full 90 % and 680 GB
// read from the OS disk in one boot (0.1-1.2 GB an hour on other boots).
//
// The rule, systemd-oomd's: a container whose own cgroup reports memory
// stall "full" avg10 (the share of the last ~10 s in which all of its
// runnable tasks waited on memory) at or above fullAvg10, while it is at its
// limit (memory.events "max" rose since the last sample, or it uses 95 % of
// memory.max or more), for seconds in a row, has stopped making progress.
// Pressure that eases, or pressure from the machine running short rather
// than from the container's own limit, resets the count; a container with no
// limit is never judged.

// memoryPressurePolicy is the machine policy's memoryPressure section
// (cache-policy.json, from machine.json cache.memoryPressure, which the host
// passes as a key it does not know).
type memoryPressurePolicy struct {
	// Action is memoryPressureKill (the default), memoryPressureReport (log
	// and count, never kill) or memoryPressureOff.
	Action string `json:"action"`
	// FullAvg10 is the memory.pressure "full" avg10, in percent, at or above
	// which a container at its limit counts as thrashing.
	FullAvg10 float64 `json:"fullAvg10"`
	// Seconds is how long it must thrash without a break.
	Seconds int `json:"seconds"`
}

const (
	memoryPressureKill   = "kill"
	memoryPressureReport = "report"
	memoryPressureOff    = "off"

	defaultMemoryPressureFullAvg10 = 50
	defaultMemoryPressureSeconds   = 60
	// The bounds a policy's values are held to: below 10 % a busy build that
	// reclaims its page cache counts; under 10 s, avg10 itself has barely
	// risen; past an hour the rule protects nothing.
	minMemoryPressureFullAvg10 = 10
	maxMemoryPressureFullAvg10 = 100
	minMemoryPressureSeconds   = 10
	maxMemoryPressureSeconds   = 3600
)

func defaultMemoryPressurePolicy() memoryPressurePolicy {
	return memoryPressurePolicy{Action: memoryPressureKill, FullAvg10: defaultMemoryPressureFullAvg10, Seconds: defaultMemoryPressureSeconds}
}

// parseMemoryPressurePolicy reads the policy's memoryPressure section. A key
// it does not know, or a value out of range or of the wrong type, is an
// error, and the defaults stand in: the stricter reading, since failing the
// whole cache policy closed would turn every cache off for a typo here, and
// turning the rule off would leave the machine to the next thrash.
func parseMemoryPressurePolicy(raw json.RawMessage) (memoryPressurePolicy, error) {
	pol := defaultMemoryPressurePolicy()
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wire); err != nil || wire == nil {
		return pol, fmt.Errorf("memoryPressure is not an object: %s", strings.TrimSpace(string(raw)))
	}
	for key, value := range wire {
		switch key {
		case "action":
			var a string
			if json.Unmarshal(value, &a) != nil {
				return defaultMemoryPressurePolicy(), fmt.Errorf("memoryPressure.action %s is not a string", value)
			}
			switch a {
			case memoryPressureKill, memoryPressureReport, memoryPressureOff:
				pol.Action = a
			default:
				return defaultMemoryPressurePolicy(), fmt.Errorf("unknown memoryPressure.action %q (expected kill, report or off)", a)
			}
		case "fullAvg10":
			var v float64
			if json.Unmarshal(value, &v) != nil || v < minMemoryPressureFullAvg10 || v > maxMemoryPressureFullAvg10 {
				return defaultMemoryPressurePolicy(), fmt.Errorf("memoryPressure.fullAvg10 %s is not a percentage from %d to %d", value, minMemoryPressureFullAvg10, maxMemoryPressureFullAvg10)
			}
			pol.FullAvg10 = v
		case "seconds":
			var v int
			if json.Unmarshal(value, &v) != nil || v < minMemoryPressureSeconds || v > maxMemoryPressureSeconds {
				return defaultMemoryPressurePolicy(), fmt.Errorf("memoryPressure.seconds %s is not a whole number of seconds from %d to %d", value, minMemoryPressureSeconds, maxMemoryPressureSeconds)
			}
			pol.Seconds = v
		default:
			return defaultMemoryPressurePolicy(), fmt.Errorf("unknown memoryPressure key %q (known: action, fullAvg10, seconds)", key)
		}
	}
	return pol, nil
}

// memoryPressureSample is one reading of a container's cgroup.
type memoryPressureSample struct {
	at time.Time
	// fullAvg10 is memory.pressure "full" avg10, in percent.
	fullAvg10 float64
	// current is memory.current and limit memory.max, in bytes; limit 0 is
	// "max", no limit.
	current, limit uint64
	// maxEvents is memory.events "max": how often a charge met the limit.
	// Read only while the container is hot (hasEvents).
	maxEvents uint64
	hasEvents bool
}

// memoryPressureNearLimit is the share of its limit (in percent) a container
// uses when it counts as at its limit without a new "max" event.
const memoryPressureNearLimit = 95

// memoryPressureMaxStep is the most one sample adds to a hot run: a longer
// gap between two samples (a machine that slept, an engine that was stopped)
// was not observed, so it does not count as sustained pressure.
const memoryPressureMaxStep = 10 * time.Second

// memoryPressureTracker follows one running container from sample to sample.
type memoryPressureTracker struct {
	// hot: the last sample was at the limit and over the threshold; hotFor
	// is how long that has lasted, in observed time.
	hot    bool
	hotFor time.Duration
	// peak is the highest avg10 of the current hot run.
	peak float64
	// acted: the run reached its verdict (killed or reported); a report is
	// made once a run.
	acted bool
	// last is the previous sample, and lastEvents whether it read the events.
	last       memoryPressureSample
	seen       bool
	lastEvents bool
}

// memoryPressureVerdict is what one sample means.
type memoryPressureVerdict int

const (
	// pressureCool: not thrashing (or no longer).
	pressureCool memoryPressureVerdict = iota
	// pressureEased: a hot run ended before its verdict.
	pressureEased
	// pressureHotStart: the first hot sample of a run.
	pressureHotStart
	// pressureHot: still hot, not yet for long enough (or already acted on).
	pressureHot
	// pressureAct: hot for the policy's seconds: kill or report now.
	pressureAct
)

// observe takes the next sample and says what it means under pol.
func (t *memoryPressureTracker) observe(s memoryPressureSample, pol memoryPressurePolicy) memoryPressureVerdict {
	atLimit := false
	if s.limit > 0 {
		atLimit = s.current*100 >= s.limit*memoryPressureNearLimit
		if !atLimit && s.hasEvents && t.seen && t.lastEvents && s.maxEvents > t.last.maxEvents {
			atLimit = true
		}
	}
	step := time.Duration(0)
	if t.seen && s.at.After(t.last.at) {
		step = min(s.at.Sub(t.last.at), memoryPressureMaxStep)
	}
	wasHot := t.hot
	t.last, t.seen, t.lastEvents = s, true, s.hasEvents
	if !atLimit || s.fullAvg10 < pol.FullAvg10 {
		eased := wasHot && !t.acted
		t.hot, t.hotFor, t.peak, t.acted = false, 0, 0, false
		if eased {
			return pressureEased
		}
		return pressureCool
	}
	t.peak = max(t.peak, s.fullAvg10)
	if !wasHot {
		t.hot, t.hotFor = true, 0
		return pressureHotStart
	}
	t.hotFor += step
	if !t.acted && t.hotFor >= time.Duration(pol.Seconds)*time.Second {
		t.acted = true
		return pressureAct
	}
	return pressureHot
}

// memoryPressureReason is the reason a killed container's state and log
// give: what a CI job's failure says instead of a bare 137.
func memoryPressureReason(limit uint64, pol memoryPressurePolicy, last float64, current uint64) string {
	return fmt.Sprintf("killed: sustained memory pressure at its %s limit (memory stall full avg10 %s %% or more for %d s; last %s %%, %s in use)",
		formatBytesShort(limit), strconv.FormatFloat(pol.FullAvg10, 'f', -1, 64), pol.Seconds,
		strconv.FormatFloat(last, 'f', 1, 64), formatBytesShort(current))
}

// formatBytesShort writes a size the way a limit is usually given: 8 GiB,
// 1.5 GiB, 512 MiB.
func formatBytesShort(n uint64) string {
	const kib, mib, gib = 1 << 10, 1 << 20, 1 << 30
	unit := func(v float64, name string) string {
		s := strconv.FormatFloat(v, 'f', 2, 64)
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
		return s + " " + name
	}
	switch {
	case n >= gib:
		return unit(float64(n)/gib, "GiB")
	case n >= mib:
		return unit(float64(n)/mib, "MiB")
	case n >= kib:
		return unit(float64(n)/kib, "KiB")
	}
	return strconv.FormatUint(n, 10) + " B"
}

// parseMemoryPressureFull reads the "full" line's avg10 of a cgroup's
// memory.pressure ("full avg10=92.10 avg60=… avg300=… total=…").
func parseMemoryPressureFull(text string) (float64, bool) {
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "full" {
			continue
		}
		for _, f := range fields[1:] {
			if value, ok := strings.CutPrefix(f, "avg10="); ok {
				v, err := strconv.ParseFloat(value, 64)
				return v, err == nil
			}
		}
	}
	return 0, false
}

// parseCgroupLimit reads memory.max: a number of bytes, or "max" (0).
func parseCgroupLimit(text string) (uint64, bool) {
	text = strings.TrimSpace(text)
	if text == "max" {
		return 0, true
	}
	v, err := strconv.ParseUint(text, 10, 64)
	return v, err == nil
}

// parseMemoryEventsMax reads memory.events' "max" count.
func parseMemoryEventsMax(text string) (uint64, bool) {
	for _, line := range strings.Split(text, "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || name != "max" {
			continue
		}
		v, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
		return v, err == nil
	}
	return 0, false
}
