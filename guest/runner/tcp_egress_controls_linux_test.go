//go:build linux

package main

import (
	"bytes"
	"crypto/sha256"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLinuxTCPNotSentLowatRealSocketReadbackAndIntegrity(t *testing.T) {
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("ListenTCP: %v", err)
	}
	defer ln.Close()

	const payloadSize = 512 << 10
	payload := bytes.Repeat([]byte("notsent-lowat-arm64-"), payloadSize/20+1)[:payloadSize]
	wantHash := sha256.Sum256(payload)

	srvErr := make(chan error, 1)
	var snap BulkSocketLowatSnapshot
	go func() {
		conn, err := ln.AcceptTCP()
		if err != nil {
			srvErr <- err
			return
		}
		defer conn.Close()
		snap, err = ApplyBulkNotSentLowat(conn, 128<<10)
		if err != nil {
			srvErr <- err
			return
		}
		_, err = conn.Write(payload)
		srvErr <- err
	}()

	client, err := net.DialTCP("tcp4", nil, ln.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatalf("DialTCP: %v", err)
	}
	defer client.Close()
	got, err := io.ReadAll(client)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("server failed: %v", err)
	}
	if snap.PerSocketReadback != 128<<10 {
		t.Fatalf("TCP_NOTSENT_LOWAT readback = %d, want %d (nsDefault=%d)", snap.PerSocketReadback, 128<<10, snap.NamespaceDefault)
	}
	if gotHash := sha256.Sum256(got); gotHash != wantHash {
		t.Fatalf("receiver hash mismatch: len=%d want=%d", len(got), len(payload))
	}
}

func TestLinuxMSGZeroCopyRealSocketCompletionsAndHashIntegrity(t *testing.T) {
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("ListenTCP: %v", err)
	}
	defer ln.Close()

	const chunks = 8
	const chunkSize = 32 << 10
	chunk := bytes.Repeat([]byte("z"), chunkSize)
	wantHash := sha256.Sum256(bytes.Repeat(chunk, chunks))

	tracker := NewZeroCopyCompletionTracker()
	srvErr := make(chan error, 1)
	go func() {
		conn, err := ln.AcceptTCP()
		if err != nil {
			srvErr <- err
			return
		}
		defer conn.Close()
		raw, err := conn.SyscallConn()
		if err != nil {
			srvErr <- err
			return
		}
		var sendErr error
		if cerr := raw.Control(func(fd uintptr) {
			if err := EnableSOZeroCopy(int(fd)); err != nil {
				sendErr = err
				return
			}
			for i := 0; i < chunks; i++ {
				sent := 0
				for sent < len(chunk) {
					n, err := SendZeroCopyAndDrain(int(fd), chunk[sent:], tracker)
					if err != nil {
						if err == unix.EAGAIN || err == unix.EWOULDBLOCK || err == unix.ENOBUFS {
							time.Sleep(time.Millisecond)
							DrainZeroCopyCompletions(int(fd), tracker)
							continue
						}
						sendErr = err
						return
					}
					sent += n
				}
			}
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) && tracker.Summary().PendingIDs > 0 {
				DrainZeroCopyCompletions(int(fd), tracker)
				time.Sleep(2 * time.Millisecond)
			}
		}); cerr != nil {
			srvErr <- cerr
			return
		}
		srvErr <- sendErr
	}()

	client, err := net.DialTCP("tcp4", nil, ln.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatalf("DialTCP: %v", err)
	}
	defer client.Close()
	got, err := io.ReadAll(client)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("MSG_ZEROCOPY server failed: %v", err)
	}
	if gotHash := sha256.Sum256(got); gotHash != wantHash {
		t.Fatalf("receiver SHA-256 mismatch: len=%d want=%d", len(got), chunks*chunkSize)
	}
	sum := tracker.Summary()
	if sum.ReclaimedIDs == 0 || sum.PendingIDs != 0 || sum.RetainedBytes != 0 {
		t.Fatalf("zero-copy completions did not reconcile cleanly: %+v", sum)
	}
}
