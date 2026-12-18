package main

import (
	"io"
	"net"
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

func TestConfigureVsockBuffersAndNonBlockingHostBridge(t *testing.T) {
	// Best-effort buffer tuning must succeed cleanly (no panic) even on a non-vsock fd.
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	configureVsockBuffers(pair[0])
	if err := syscall.SetNonblock(pair[0], true); err != nil {
		_ = syscall.Close(pair[0])
		_ = syscall.Close(pair[1])
		t.Fatal(err)
	}
	vsFile := os.NewFile(uintptr(pair[0]), "vsock-host-test")
	defer vsFile.Close()
	peerFD := pair[1]
	defer syscall.Close(peerFD)

	// Build a second socketpair for the Unix side of bridgeUnixToVsockRW.
	uPair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	uFile0 := os.NewFile(uintptr(uPair[0]), "u0")
	uFile1 := os.NewFile(uintptr(uPair[1]), "u1")
	defer uFile0.Close()
	defer uFile1.Close()
	uConn0, err := net.FileConn(uFile0)
	if err != nil {
		t.Fatal(err)
	}
	defer uConn0.Close()
	uConn1, err := net.FileConn(uFile1)
	if err != nil {
		t.Fatal(err)
	}
	defer uConn1.Close()

	done := make(chan struct{})
	go func() {
		bridgeUnixToVsockRW(uConn0.(*net.UnixConn), vsFile, pair[0])
		close(done)
	}()

	// Client writes -> bridge forwards -> peer receives, replies, and closes.
	if _, err := uConn1.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	_ = uConn1.(*net.UnixConn).CloseWrite()

	var buf [4]byte
	if _, err := io.ReadFull(fdRW{fd: peerFD}, buf[:]); err != nil || string(buf[:]) != "ping" {
		t.Fatalf("peer got %q, %v; want ping", buf, err)
	}
	if _, err := (fdRW{fd: peerFD}).Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	_ = syscall.Shutdown(peerFD, syscall.SHUT_WR)

	reply, err := io.ReadAll(uConn1)
	if err != nil || string(reply) != "pong" {
		t.Fatalf("client got %q, %v; want pong", reply, err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("bridgeUnixToVsockRW did not return after both sides closed")
	}
}
