package main

import (
	"crypto/sha256"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Temporary guest-only scheduling experiment. Run only in the isolated
// four-CPU Linux test VM. No change to a host, daemon, or bulk worker.
func TestGuestWakeTrial(t *testing.T) {
	if runtime.NumCPU() != 4 || runtime.GOARCH != "arm64" {
		fmt.Printf("slice-skip cpu=%d arch=%s\n", runtime.NumCPU(), runtime.GOARCH)
		return
	}
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("slice-env %s %s cpus=%d page=%d\n", runtime.Version(), unix.ByteSliceToString(u.Release[:]), runtime.NumCPU(), unix.Getpagesize())
	// Leave Go execution slots for the timer even under full CPU load.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(6))
	var stop atomic.Bool
	var bytes atomic.Uint64
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var data [65536]byte
			for !stop.Load() {
				sum := sha256.Sum256(data[:])
				data[0] = sum[0]
				bytes.Add(uint64(len(data)))
			}
			runtime.KeepAlive(data)
		}()
	}
	defer func() {
		stop.Store(true)
		wg.Wait()
	}()
	time.Sleep(100 * time.Millisecond)
	for round := 0; round < 20; round++ {
		for j := 0; j < 2; j++ {
			done := make(chan error, 1)
			go func() {
				// Retire the thread on return, never give the modified
				// scheduling attributes to another goroutine.
				runtime.LockOSThread()
				done <- guestWakeSample(round, (round+j)%2 == 1, &bytes)
			}()
			if err := <-done; err != nil {
				fmt.Printf("slice-skip %v\n", err)
				return
			}
		}
	}
}

func guestWakeSample(round int, candidate bool, bytes *atomic.Uint64) error {
	before, err := unix.SchedGetAttr(0, 0)
	if err != nil {
		return err
	}
	const short = 500000
	if before.Policy != unix.SCHED_NORMAL || before.Nice != 0 || before.Priority != 0 || before.Runtime <= short {
		return fmt.Errorf("ineligible baseline policy=%d runtime=%d", before.Policy, before.Runtime)
	}
	want := *before
	if candidate {
		want.Runtime = short
		if err := unix.SchedSetAttr(0, &want, 0); err != nil {
			return err
		}
	}
	got, err := unix.SchedGetAttr(0, 0)
	if err != nil {
		return err
	}
	if got.Runtime != want.Runtime || got.Nice != before.Nice || got.Policy != before.Policy || got.Priority != before.Priority || got.Flags != before.Flags {
		return fmt.Errorf("scheduling readback mismatch: %d vs %d", got.Runtime, want.Runtime)
	}
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return err
	}
	const step = 2000000
	var late [96]int64
	begin := ts.Nano()
	initial := bytes.Load()
	misses := 0
	for i := range late {
		at := begin + int64(i+1)*step
		deadline := unix.NsecToTimespec(at)
		for {
			err := unix.ClockNanosleep(unix.CLOCK_MONOTONIC, unix.TIMER_ABSTIME, &deadline, nil)
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				return err
			}
			break
		}
		if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
			return err
		}
		late[i] = ts.Nano() - at
		if late[i] >= step {
			misses++
		}
	}
	amount := bytes.Load() - initial
	slices.Sort(late[:])
	fmt.Printf("slice-pair %d %t %d %d %d %d %d %d %d %d\n", round, candidate, before.Runtime, got.Runtime, late[47], late[91], late[95], misses, amount, ts.Nano()-begin)
	return nil
}
