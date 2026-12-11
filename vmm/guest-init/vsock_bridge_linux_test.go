package main

import (
	"io"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestVsockPeerClosedBothPreservesHalfClose(t *testing.T) {
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	local, peer := fdRW{fd: pair[0]}, fdRW{fd: pair[1]}
	defer syscall.Close(local.fd)
	defer func() {
		if peer.fd >= 0 {
			_ = syscall.Close(peer.fd)
		}
	}()

	if err := syscall.Shutdown(peer.fd, syscall.SHUT_WR); err != nil {
		t.Fatal(err)
	}
	var reply [5]byte
	if _, err := local.Read(reply[:]); err != io.EOF {
		t.Fatalf("read after peer write shutdown: %v, want EOF", err)
	}
	if vsockPeerClosedBoth(local.fd) {
		t.Fatal("peer write shutdown was treated as full close")
	}
	if _, err := local.Write([]byte("reply")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(peer, reply[:]); err != nil || string(reply[:]) != "reply" {
		t.Fatalf("response after write shutdown: %q, %v", reply, err)
	}

	if err := syscall.Close(peer.fd); err != nil {
		t.Fatal(err)
	}
	peer.fd = -1
	if !vsockPeerClosedBoth(local.fd) {
		t.Fatal("fully closed peer was treated as write shutdown")
	}
}

func TestWaitVsockPeerEOFAfterLocalShutWR(t *testing.T) {
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.SetNonblock(pair[0], true); err != nil {
		t.Fatal(err)
	}
	local := os.NewFile(uintptr(pair[0]), "local")
	defer local.Close()
	peerFD := pair[1]
	defer func() {
		if peerFD >= 0 {
			_ = syscall.Close(peerFD)
		}
	}()

	// Local half-close must NOT cause waitVsockPeerEOF to return before the peer closes.
	if err := syscall.Shutdown(pair[0], syscall.SHUT_WR); err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = syscall.Close(peerFD)
		peerFD = -1
		close(closed)
	}()

	start := time.Now()
	waitVsockPeerEOF(pair[0], local, 500*time.Millisecond)
	elapsed := time.Since(start)
	<-closed

	if elapsed < 20*time.Millisecond {
		t.Fatalf("waitVsockPeerEOF returned prematurely after %v (before peer close at 30ms)", elapsed)
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("waitVsockPeerEOF did not wake promptly on peer close: %v", elapsed)
	}
}
