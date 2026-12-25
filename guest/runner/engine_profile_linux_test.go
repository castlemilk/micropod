package main

import (
	"fmt"
	"testing"
)

// Temporary driver for paired, sandboxed measurements. Removed before review.
func TestProfileGuestEngine(t *testing.T) {
	for trial := 1; trial <= 3; trial++ {
		for _, name := range []string{"cold", "warm", "reader-exit"} {
			f := BenchmarkCopyViewUseTimesFullCopies
			if name != "reader-exit" {
				f = func(b *testing.B) { benchmarkDockerCreateImageMetadata(b, name) }
			}
			r := testing.Benchmark(f)
			if r.N == 0 {
				t.Fatalf("%s benchmark failed", name)
			}
			fmt.Printf("profile case=%s trial=%d n=%d ns/op=%d B/op=%d allocs/op=%d\n",
				name, trial, r.N, r.NsPerOp(), r.AllocedBytesPerOp(), r.AllocsPerOp())
		}
	}
}
