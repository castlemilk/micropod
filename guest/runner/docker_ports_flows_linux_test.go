package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// GET /micropod/metrics carries the VMM's published flow table as its port
// broker answers the stats frame, and leaves it out for a broker before it
// (which closes the stream at the frame).
func TestMetricsCarryTheVMMsPublishedFlows(t *testing.T) {
	old := portBrokerSocket
	portBrokerSocket = filepath.Join(t.TempDir(), "ports.sock")
	t.Cleanup(func() { portBrokerSocket = old })
	l, err := net.Listen("unix", portBrokerSocket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	stats := `{"in_use":4100,"max":16384,"port_share":4096,"high_water":4200,"syn_sent":3,"established":4000,"fin_wait":97,` +
		`"quarantined":12,"top_ports":[{"port":54321,"flows":4096}],"connections":900000,` +
		`"refused":{"no_slot":0,"port_share":31,"syn_timeout":2,"retransmit_giveup":5},` +
		`"refusal_top_port":54321,"refusal_top_port_flows":4096}`
	frames := make(chan [4]byte, 2)
	go func() {
		for _, current := range []bool{true, false} {
			c, err := l.Accept()
			if err != nil {
				return
			}
			var frame [4]byte
			_, _ = io.ReadFull(c, frame[:])
			frames <- frame
			if current {
				var size [4]byte
				binary.BigEndian.PutUint32(size[:], uint32(len(stats)))
				_, _ = c.Write(append(size[:], stats...))
			}
			c.Close()
		}
	}()
	engine := &dockerEngine{}
	metrics := func() map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1.47/micropod/metrics", nil))
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("metrics: %d %v", rec.Code, err)
		}
		return m
	}

	flows, ok := metrics()["published_flows"].(map[string]any)
	if !ok {
		t.Fatal("no published_flows from a VMM that answers the stats frame")
	}
	refused, _ := flows["refused"].(map[string]any)
	if flows["in_use"] != float64(4100) || flows["max"] != float64(16384) || refused["port_share"] != float64(31) ||
		refused["retransmit_giveup"] != float64(5) || flows["refusal_top_port"] != float64(54321) {
		t.Fatalf("published_flows %v", flows)
	}
	if frame := <-frames; frame != brokerStatsFrame {
		t.Fatalf("the broker was sent %v", frame)
	}
	if _, ok := metrics()["published_flows"]; ok {
		t.Fatal("published_flows from a VMM that closes the stream at the frame")
	}
}
