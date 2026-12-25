package main

import (
	"fmt"
	"testing"
)

// Temporary paired CI measurement, removed before review.
func TestInventoryProfile(t *testing.T) {
	for _, size := range []int{8, 128} {
		for _, route := range []string{"containers", "images"} {
			r := testing.Benchmark(func(b *testing.B) { benchmarkInventoryRoute(b, route, size) })
			if r.N == 0 {
				t.Fatal("inventory benchmark failed")
			}
			fmt.Printf("inventory route=%s images=%d iterations=%d ns/op=%d B/op=%d allocs/op=%d catalogs=%.0f infos=%.0f\n",
				route, size, r.N, r.NsPerOp(), r.AllocedBytesPerOp(), r.AllocsPerOp(), r.Extra["catalog-lists/op"], r.Extra["blob-infos/op"])
		}
	}
}
