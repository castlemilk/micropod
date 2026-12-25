package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"runtime/pprof"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

// In-memory CPU sample summary for this experiment only. Do not write or
// log profile bytes, local paths, addresses, labels or function arguments.
func profileList(t *testing.T, arm int, run func() error) {
	var buf bytes.Buffer
	if err := pprof.StartCPUProfile(&buf); err != nil {
		t.Fatal(err)
	}
	end := time.Now().Add(1500 * time.Millisecond)
	n := 0
	for time.Now().Before(end) {
		if err := run(); err != nil {
			pprof.StopCPUProfile()
			t.Fatal(err)
		}
		n++
	}
	pprof.StopCPUProfile()
	z, err := gzip.NewReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	p, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}

	// pprof Profile: use only locations, function names and sample counts.
	walk := func(b []byte, visit func(int, uint64, []byte)) {
		for len(b) > 0 {
			num, typ, k := protowire.ConsumeTag(b)
			if k < 0 {
				t.Fatal("bad profile tag")
			}
			b = b[k:]
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				t.Fatal("bad profile field")
			}
			switch typ {
			case protowire.VarintType:
				v, _ := protowire.ConsumeVarint(b)
				visit(int(num), v, nil)
			case protowire.BytesType:
				data, _ := protowire.ConsumeBytes(b)
				visit(int(num), 0, data)
			}
			b = b[m:]
		}
	}
	var table []string
	var samples [][]byte
	names := map[uint64]uint64{}
	locations := map[uint64][]uint64{}
	walk(p, func(field int, _ uint64, b []byte) {
		switch field {
		case 2:
			samples = append(samples, b)
		case 4:
			var id uint64
			var funcs []uint64
			walk(b, func(f int, v uint64, line []byte) {
				if f == 1 {
					id = v
				}
				if f == 4 {
					walk(line, func(k int, x uint64, _ []byte) {
						if k == 1 {
							funcs = append(funcs, x)
						}
					})
				}
			})
			locations[id] = funcs
		case 5:
			var id, name uint64
			walk(b, func(f int, v uint64, _ []byte) {
				if f == 1 {
					id = v
				}
				if f == 2 {
					name = v
				}
			})
			names[id] = name
		case 6:
			table = append(table, string(b))
		}
	})
	total := 0
	counts := map[string]int{}
	for _, sample := range samples {
		seen := map[string]bool{}
		var weight int
		walk(sample, func(field int, v uint64, packed []byte) {
			if field != 1 && field != 2 {
				return
			}
			for {
				if len(packed) > 0 {
					value, k := protowire.ConsumeVarint(packed)
					if k < 0 {
						t.Fatal("bad packed sample")
					}
					v, packed = value, packed[k:]
				}
				if field == 2 {
					if weight == 0 {
						weight = int(v)
					}
					return
				}
				for _, fn := range locations[v] {
					name := table[names[fn]]
					if strings.Contains(name, "/guest/runner.") || strings.HasPrefix(name, "main.") || strings.HasPrefix(name, "encoding/json.") || strings.HasPrefix(name, "runtime.") {
						seen[name] = true
					}
				}
				if len(packed) == 0 {
					break
				}
			}
		})
		total += weight
		for name := range seen {
			counts[name] += weight
		}
	}
	var keys []string
	for name := range counts {
		keys = append(keys, name)
	}
	slices.SortFunc(keys, func(a, b string) int { return counts[b] - counts[a] })
	fmt.Printf("ryuk-prof %d %d %d\n", arm, n, total)
	for _, name := range keys[:min(len(keys), 25)] {
		fmt.Printf("ryuk-stack %d %d %s\n", arm, counts[name], name)
	}
}
