package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeBroker is a port broker at portBrokerSocket that answers each stats
// frame as answer says, counting the connections it got.
type fakeBroker struct {
	dials atomic.Int32
}

func newFakeBroker(t *testing.T, answer func(c net.Conn)) *fakeBroker {
	t.Helper()
	old, oldTimeout, oldFresh, oldRetry := portBrokerSocket, brokerStatsTimeout, brokerStatsFresh, brokerStatsRetry
	portBrokerSocket = filepath.Join(t.TempDir(), "ports.sock")
	brokerStats.Lock()
	brokerStats.unsupportedUntil, brokerStats.probing, brokerStats.flows, brokerStats.at = time.Time{}, false, nil, time.Time{}
	brokerStats.Unlock()
	t.Cleanup(func() {
		portBrokerSocket, brokerStatsTimeout, brokerStatsFresh, brokerStatsRetry = old, oldTimeout, oldFresh, oldRetry
		brokerStats.Lock()
		brokerStats.unsupportedUntil, brokerStats.probing, brokerStats.flows, brokerStats.at = time.Time{}, false, nil, time.Time{}
		brokerStats.Unlock()
	})
	l, err := net.Listen("unix", portBrokerSocket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	b := &fakeBroker{}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			b.dials.Add(1)
			var frame [4]byte
			if _, err := io.ReadFull(c, frame[:]); err != nil || frame != brokerStatsFrame {
				c.Close()
				continue
			}
			go answer(c)
		}
	}()
	return b
}

const vmmStats = `{"in_use":4100,"max":16384,"port_share":4096,"high_water":4200,"syn_sent":3,"established":4000,"fin_wait":97,` +
	`"quarantined":12,"top_ports":[{"port":54321,"flows":4096}],"connections":900000,` +
	`"refused":{"no_slot":0,"port_share":31,"syn_timeout":2,"retransmit_giveup":5},"last_refusal_unix":1800000000,` +
	`"refusal_top_port":54321,"refusal_top_port_flows":4096}`

func answerStats(c net.Conn) {
	defer c.Close()
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(vmmStats)))
	_, _ = c.Write(append(size[:], vmmStats...))
}

func engineMetrics(t *testing.T) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	(&dockerEngine{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1.47/micropod/metrics", nil))
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("metrics: %d %v", rec.Code, err)
	}
	return m
}

// GET /micropod/metrics carries the VMM's published flow table as its port
// broker answers the stats frame, reusing an answer for brokerStatsFresh.
func TestMetricsCarryTheVMMsPublishedFlows(t *testing.T) {
	broker := newFakeBroker(t, answerStats)
	flows, ok := engineMetrics(t)["published_flows"].(map[string]any)
	if !ok {
		t.Fatal("no published_flows from a VMM that answers the stats frame")
	}
	refused, _ := flows["refused"].(map[string]any)
	if flows["in_use"] != float64(4100) || flows["max"] != float64(16384) || refused["port_share"] != float64(31) ||
		refused["retransmit_giveup"] != float64(5) || flows["refusal_top_port"] != float64(54321) {
		t.Fatalf("published_flows %v", flows)
	}
	if _, ok := engineMetrics(t)["published_flows"]; !ok || broker.dials.Load() != 1 {
		t.Fatalf("a second read within %v dialed the broker again (%d dials)", brokerStatsFresh, broker.dials.Load())
	}
}

// A broker before the stats frame closes the stream at it: the metrics
// leave published_flows out, and no read dials the broker again for
// brokerStatsRetry. After it the broker is asked again, and one that now
// answers (a snapshot restored under a newer VMM) is read.
func TestMetricsAskABrokerWithoutStatsAgainOnlyLater(t *testing.T) {
	var answered atomic.Int32
	broker := newFakeBroker(t, func(c net.Conn) {
		if answered.Add(1) == 1 {
			c.Close() // no stats frame here
			return
		}
		answerStats(c)
	})
	brokerStatsFresh, brokerStatsRetry = 0, 200*time.Millisecond
	for range 5 {
		if _, ok := engineMetrics(t)["published_flows"]; ok {
			t.Fatal("published_flows from a VMM that closes the stream at the frame")
		}
	}
	if n := broker.dials.Load(); n != 1 {
		t.Fatalf("the broker was dialed %d times within %v of saying it has no stats", n, brokerStatsRetry)
	}
	time.Sleep(250 * time.Millisecond)
	if _, ok := engineMetrics(t)["published_flows"]; !ok || broker.dials.Load() != 2 {
		t.Fatalf("not asked again after %v (%d dials)", brokerStatsRetry, broker.dials.Load())
	}
}

// A broker that never answers costs a metrics read at most
// brokerStatsTimeout, and reads while that probe runs do not wait for it.
func TestMetricsBoundTheCostOfASlowBroker(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	newFakeBroker(t, func(c net.Conn) { <-release; c.Close() })
	brokerStatsTimeout, brokerStatsFresh = 300*time.Millisecond, 0
	var wg sync.WaitGroup
	start := time.Now()
	probing := make(chan time.Duration, 1)
	wg.Go(func() {
		m := engineMetrics(t)
		if _, ok := m["published_flows_error"]; !ok {
			t.Error("a broker that never answered left no error")
		}
		probing <- time.Since(start)
	})
	time.Sleep(50 * time.Millisecond)
	other := time.Now()
	engineMetrics(t)
	if waited := time.Since(other); waited > 150*time.Millisecond {
		t.Fatalf("a read during the probe waited %v for it", waited)
	}
	wg.Wait()
	if took := <-probing; took > time.Second {
		t.Fatalf("the probing read took %v", took)
	}
}
