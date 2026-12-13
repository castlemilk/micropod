package main

import (
	"net/netip"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

func buildDNSQuery(t *testing.T, name string, typ dnsmessage.Type) []byte {
	t.Helper()
	msg := dnsmessage.Message{
		Header: dnsmessage.Header{ID: 0x4242, RecursionDesired: true},
		Questions: []dnsmessage.Question{{
			Name:  dnsmessage.MustNewName(name),
			Type:  typ,
			Class: dnsmessage.ClassINET,
		}},
	}
	raw, err := msg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestContainerDNSHostGatewayResolutionAndIsolation(t *testing.T) {
	s := &dockerEngine{}
	normal := &workerNetwork{Name: "app", Internal: false}
	isolated := &workerNetwork{Name: "priv", Internal: true}

	// Normal user-defined bridge resolves host.micropod.internal -> 10.42.0.1 locally.
	out, forward, _, _, _ := s.dnsLocalReply(normal, buildDNSQuery(t, "Host.Micropod.Internal.", dnsmessage.TypeA), "udp", nil)
	if forward || out == nil {
		t.Fatalf("expected authoritative local answer, forward=%v out=%v", forward, out)
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(out); err != nil {
		t.Fatal(err)
	}
	if msg.Header.RCode != dnsmessage.RCodeSuccess || len(msg.Answers) != 1 {
		t.Fatalf("unexpected reply: rcode=%v answers=%d", msg.Header.RCode, len(msg.Answers))
	}
	a, ok := msg.Answers[0].Body.(*dnsmessage.AResource)
	if !ok || netip.AddrFrom4(a.A) != hostGatewayIP {
		t.Fatalf("got A=%v, want %v", msg.Answers[0].Body, hostGatewayIP)
	}

	// AAAA returns authoritative NOERROR NODATA (does not leak upstream).
	out6, forward6, _, _, _ := s.dnsLocalReply(normal, buildDNSQuery(t, "host.micropod.internal.", dnsmessage.TypeAAAA), "udp", nil)
	if forward6 || out6 == nil {
		t.Fatalf("expected local NODATA for AAAA, forward=%v out=%v", forward6, out6)
	}
	var msg6 dnsmessage.Message
	if err := msg6.Unpack(out6); err != nil {
		t.Fatal(err)
	}
	if msg6.Header.RCode != dnsmessage.RCodeSuccess || len(msg6.Answers) != 0 {
		t.Fatalf("unexpected AAAA reply: rcode=%v answers=%d", msg6.Header.RCode, len(msg6.Answers))
	}

	// An --internal network must NOT resolve host.micropod.internal (NXDOMAIN).
	outInt, forwardInt, _, _, _ := s.dnsLocalReply(isolated, buildDNSQuery(t, "host.micropod.internal.", dnsmessage.TypeA), "udp", nil)
	if forwardInt || outInt == nil {
		t.Fatalf("expected local NXDOMAIN on internal network, forward=%v out=%v", forwardInt, outInt)
	}
	var msgInt dnsmessage.Message
	if err := msgInt.Unpack(outInt); err != nil {
		t.Fatal(err)
	}
	if msgInt.Header.RCode != dnsmessage.RCodeNameError || len(msgInt.Answers) != 0 {
		t.Fatalf("internal network resolved host gateway: rcode=%v answers=%d", msgInt.Header.RCode, len(msgInt.Answers))
	}
}
