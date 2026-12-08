package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// brokerStatsFrame asks the port broker for its published flow table: the
// frame 0, 2, answered with a 4-byte big-endian length and that much JSON.
// A broker that predates it closes the stream.
var brokerStatsFrame = [4]byte{0, 0, 0, 2}

// brokerStatsLimit bounds the answer read.
const brokerStatsLimit = 1 << 20

// The probe's cost, whatever the broker does: one at a time, at most
// brokerStatsTimeout each, an answer reused for brokerStatsFresh, and none
// for brokerStatsRetry after the broker said it has no stats (a VMM before
// them; asked again later, as a hiccup or a snapshot restored under a newer
// VMM can change the answer). Variables for tests.
var (
	brokerStatsTimeout = 250 * time.Millisecond
	brokerStatsFresh   = time.Second
	brokerStatsRetry   = 10 * time.Minute
)

// brokerStats is the last probe of the port broker's stats.
var brokerStats struct {
	sync.Mutex
	unsupportedUntil time.Time
	probing          bool
	flows            map[string]any
	at               time.Time
}

// vmmPublishedFlows is the VMM's published flow table, as its port broker
// answers it: the flows in use by state, the table's size and each port's
// share, its high-water mark, the ports holding the most, and the
// connections refused (no_slot, port_share), never accepted by the guest
// (syn_timeout) or reset for a silent guest (retransmit_giveup). nil, nil
// from a VMM before the stats frame. While a probe runs, or within
// brokerStatsFresh of the last, the last answer is returned.
func vmmPublishedFlows(ctx context.Context) (map[string]any, error) {
	b := &brokerStats
	b.Lock()
	if time.Now().Before(b.unsupportedUntil) || b.probing || (!b.at.IsZero() && time.Since(b.at) < brokerStatsFresh) {
		flows := b.flows
		b.Unlock()
		return flows, nil
	}
	b.probing = true
	b.Unlock()
	flows, supported, err := probeBrokerStats(ctx)
	b.Lock()
	defer b.Unlock()
	b.probing = false
	b.at = time.Now()
	switch {
	case !supported:
		b.unsupportedUntil, b.flows = b.at.Add(brokerStatsRetry), nil
	case err == nil:
		b.flows = flows
	}
	return b.flows, err
}

// probeBrokerStats asks the broker once; supported is false when it closed
// the stream at the frame.
func probeBrokerStats(ctx context.Context) (flows map[string]any, supported bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, brokerStatsTimeout)
	defer cancel()
	var dial net.Dialer
	c, err := dial.DialContext(ctx, "unix", portBrokerSocket)
	if err != nil {
		return nil, true, err
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	_ = c.SetDeadline(deadline)
	if _, err := c.Write(brokerStatsFrame[:]); err != nil {
		return nil, true, err
	}
	var size [4]byte
	if _, err := io.ReadFull(c, size[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, false, nil
		}
		return nil, true, err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n > brokerStatsLimit {
		return nil, true, fmt.Errorf("the port broker's stats are %d bytes, over %d", n, brokerStatsLimit)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(c, body); err != nil {
		return nil, true, err
	}
	if err := json.Unmarshal(body, &flows); err != nil {
		return nil, true, fmt.Errorf("the port broker's stats: %w", err)
	}
	return flows, true, nil
}
