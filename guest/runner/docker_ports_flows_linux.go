package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// brokerStatsFrame asks the port broker for its published flow table: the
// frame 0, 2, answered with a 4-byte big-endian length and that much JSON.
// A broker that predates it closes the stream.
var brokerStatsFrame = [4]byte{0, 0, 0, 2}

// brokerStatsLimit bounds the answer read.
const brokerStatsLimit = 1 << 20

// vmmPublishedFlows is the VMM's published flow table, as its port broker
// answers it: the flows in use by state, the table's size and each port's
// share, its high-water mark, the ports holding the most, and the
// connections refused (no_slot, port_share), never accepted by the guest
// (syn_timeout) or reset for a silent guest (retransmit_giveup). nil, nil
// from a VMM before the stats frame.
func vmmPublishedFlows(ctx context.Context) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var dial net.Dialer
	c, err := dial.DialContext(ctx, "unix", portBrokerSocket)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	_ = c.SetDeadline(deadline)
	if _, err := c.Write(brokerStatsFrame[:]); err != nil {
		return nil, err
	}
	var size [4]byte
	if _, err := io.ReadFull(c, size[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n > brokerStatsLimit {
		return nil, fmt.Errorf("the port broker's stats are %d bytes, over %d", n, brokerStatsLimit)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(c, body); err != nil {
		return nil, err
	}
	var flows map[string]any
	if err := json.Unmarshal(body, &flows); err != nil {
		return nil, fmt.Errorf("the port broker's stats: %w", err)
	}
	return flows, nil
}
