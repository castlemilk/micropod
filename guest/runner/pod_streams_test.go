package main

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestPodLogsBoundedRotationPreviousAttemptAndNoDuplicateFollowReconnect(t *testing.T) {
	router := NewPodStreamRouter(PodLogPolicy{
		MaxBytesPerAttempt:  220,
		MaxRetainedAttempts: 2,
	}, nil, nil)

	router.RegisterPod("owner-a", "uid-two", "dual-pod")
	_ = router.StartContainerAttempt("owner-a", "uid-two", "api", 1)
	_ = router.StartContainerAttempt("owner-a", "uid-two", "worker", 1)

	_ = router.AppendLog("owner-a", "uid-two", "worker", 1, "stdout", "worker-booted")
	_ = router.AppendLog("owner-a", "uid-two", "api", 1, "stdout", "api-a1-line-1")
	_ = router.AppendLog("owner-a", "uid-two", "api", 1, "stderr", "api-a1-final-panic")
	_ = router.FinishContainerAttempt("owner-a", "uid-two", "api", 1, ContainerExitEvidence{
		ExitCode:   137,
		Reason:     "OOMKilled",
		FinishedAt: time.Now().UTC(),
	})

	// Start attempt 2 for api; verify kubectl logs --previous returns attempt 1's final line & exit evidence.
	_ = router.StartContainerAttempt("owner-a", "uid-two", "api", 2)
	_ = router.AppendLog("owner-a", "uid-two", "api", 2, "stdout", "api-a2-started")

	prev, err := router.ReadLogs(PodLogReadRequest{
		Owner:         "owner-a",
		PodUID:        "uid-two",
		ContainerName: "api",
		Previous:      true,
	})
	if err != nil {
		t.Fatalf("ReadLogs previous: %v", err)
	}
	if prev.Attempt != 1 || len(prev.Lines) != 2 || prev.Lines[1].Text != "api-a1-final-panic" {
		t.Fatalf("unexpected previous attempt logs: %+v", prev)
	}
	if prev.ExitEvidence == nil || prev.ExitEvidence.ExitCode != 137 || prev.ExitEvidence.Reason != "OOMKilled" {
		t.Fatalf("missing previous attempt exit evidence: %+v", prev.ExitEvidence)
	}

	// Sibling container worker is selected independently by name.
	workerLogs, err := router.ReadLogs(PodLogReadRequest{
		Owner:         "owner-a",
		PodUID:        "uid-two",
		ContainerName: "worker",
	})
	if err != nil || len(workerLogs.Lines) != 1 || workerLogs.Lines[0].Text != "worker-booted" {
		t.Fatalf("unexpected worker logs: %+v err=%v", workerLogs, err)
	}

	// Follow attempt 2, reconnect with AfterSequence without duplicates, and verify stream does NOT jump to attempt 3!
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch1, att, err := router.FollowLogs(ctx, PodLogReadRequest{
		Owner:         "owner-a",
		PodUID:        "uid-two",
		ContainerName: "api",
	})
	if err != nil || att != 2 {
		t.Fatalf("FollowLogs attempt 2: att=%d err=%v", att, err)
	}
	firstLine := <-ch1
	if firstLine.Text != "api-a2-started" {
		t.Fatalf("unexpected first followed line: %+v", firstLine)
	}

	// Reconnect starting strictly after firstLine.Sequence -> receives ONLY new line, zero duplicates.
	_ = router.AppendLog("owner-a", "uid-two", "api", 2, "stdout", "api-a2-line-2")
	ch2, _, err := router.FollowLogs(ctx, PodLogReadRequest{
		Owner:         "owner-a",
		PodUID:        "uid-two",
		ContainerName: "api",
		AfterSequence: firstLine.Sequence,
	})
	if err != nil {
		t.Fatalf("FollowLogs reconnect: %v", err)
	}
	secondLine := <-ch2
	if secondLine.Text != "api-a2-line-2" || secondLine.Sequence != firstLine.Sequence+1 {
		t.Fatalf("expected non-duplicate line 2 on reconnect, got %+v", secondLine)
	}

	// Finish attempt 2 and start attempt 3 (which also evicts attempt 1 since MaxRetainedAttempts=2).
	_ = router.FinishContainerAttempt("owner-a", "uid-two", "api", 2, ContainerExitEvidence{ExitCode: 0, FinishedAt: time.Now().UTC()})
	_ = router.StartContainerAttempt("owner-a", "uid-two", "api", 3)
	_ = router.AppendLog("owner-a", "uid-two", "api", 3, "stdout", "api-a3-should-not-leak-to-a2-follower")

	// Drain ch2: it must close without ever emitting attempt 3's line!
	for line := range ch2 {
		if strings.Contains(line.Text, "api-a3") {
			t.Fatalf("attempt 2 follow stream silently switched to attempt 3: %+v", line)
		}
	}

	// Evicted attempt 1 returns explicit ErrLogHistoryExpired.
	if _, err := router.ReadLogs(PodLogReadRequest{
		Owner:         "owner-a",
		PodUID:        "uid-two",
		ContainerName: "api",
		Attempt:       1,
	}); !errors.Is(err, ErrLogHistoryExpired) {
		t.Fatalf("expected ErrLogHistoryExpired for evicted attempt 1, got %v", err)
	}

	// Byte-cap rotation returns explicit ErrLogHistoryExpired when asking for rotated-out sequence.
	for i := 0; i < 10; i++ {
		_ = router.AppendLog("owner-a", "uid-two", "api", 3, "stdout", "padded-log-entry-exceeding-220-byte-retention-cap")
	}
	if _, err := router.ReadLogs(PodLogReadRequest{
		Owner:         "owner-a",
		PodUID:        "uid-two",
		ContainerName: "api",
		Attempt:       3,
		AfterSequence: 1,
	}); !errors.Is(err, ErrLogHistoryExpired) {
		t.Fatalf("expected ErrLogHistoryExpired for rotated-out sequence, got %v", err)
	}
}

func TestPodExecPortForwardHalfCloseSameNameRecreationAndSecretSafeAudit(t *testing.T) {
	// Live TCP backend listening for PortForward tests (supports CloseWrite half-close & long stream).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				data, _ := io.ReadAll(conn) // Unblocks on client CloseWrite() half-close!
				_, _ = conn.Write([]byte("ECHO:" + string(data)))
			}(c)
		}
	}()

	// Second listener that stays open until closed (to verify deletion cancels live stream).
	holdLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("hold listen: %v", err)
	}
	defer holdLn.Close()
	go func() {
		for {
			c, err := holdLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				buf := make([]byte, 64)
				for {
					if _, err := conn.Read(buf); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	router := NewPodStreamRouter(
		PodLogPolicy{},
		func(ctx context.Context, podUID, containerName string, attempt uint32, argv []string) (int32, []byte, []byte, error) {
			return 42, []byte("ran-ok"), []byte("warn-msg"), nil
		},
		func(ctx context.Context, podUID string, port int) (net.Conn, error) {
			var d net.Dialer
			if port == 9090 {
				return d.DialContext(ctx, "tcp", holdLn.Addr().String())
			}
			return d.DialContext(ctx, "tcp", ln.Addr().String())
		},
	)

	router.RegisterPod("owner-a", "uid-old", "web")
	_ = router.StartContainerAttempt("owner-a", "uid-old", "app", 1)
	_ = router.AppendLog("owner-a", "uid-old", "app", 1, "stdout", "old-pod-started")

	// 1. Noninteractive exec returns exact exit code and never logs secret arguments in audit trail.
	secretArg := "--token=super-secret-exec-value-999"
	execRes, err := router.Exec(context.Background(), PodExecRequest{
		Owner:         "owner-a",
		PodUID:        "uid-old",
		ContainerName: "app",
		Command:       []string{"/bin/tool", secretArg},
	})
	if err != nil || execRes.ExitCode != 42 || execRes.Stdout != "ran-ok" || execRes.Stderr != "warn-msg" {
		t.Fatalf("unexpected exec result: %+v err=%v", execRes, err)
	}

	// 2. Live TCP port-forward with real CloseWrite half-close propagation.
	clientSide, serverSide := net.Pipe()
	// Use real TCP socketpair via loopback so CloseWrite() is supported natively.
	pfLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pfLn: %v", err)
	}
	defer pfLn.Close()
	_ = clientSide.Close()
	_ = serverSide.Close()

	pfDone := make(chan error, 1)
	go func() {
		conn, err := pfLn.Accept()
		if err != nil {
			pfDone <- err
			return
		}
		defer conn.Close()
		pfDone <- router.PortForward(context.Background(), "owner-a", "uid-old", 8080, conn)
	}()

	tcpClient, err := net.DialTimeout("tcp", pfLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial pf: %v", err)
	}
	_, _ = tcpClient.Write([]byte("hello-half-close"))
	_ = tcpClient.(*net.TCPConn).CloseWrite()
	reply, err := io.ReadAll(tcpClient)
	_ = tcpClient.Close()
	if err != nil || string(reply) != "ECHO:hello-half-close" {
		t.Fatalf("unexpected port-forward reply: %q err=%v", string(reply), err)
	}
	if err := <-pfDone; err != nil {
		t.Fatalf("port-forward returned error: %v", err)
	}

	// 3. While follow-logs and a long-lived port-forward are open on uid-old, delete uid-old and recreate "web" as uid-new!
	followCh, _, err := router.FollowLogs(context.Background(), PodLogReadRequest{
		Owner:         "owner-a",
		PodUID:        "uid-old",
		ContainerName: "app",
	})
	if err != nil {
		t.Fatalf("FollowLogs uid-old: %v", err)
	}
	<-followCh // consume initial line

	holdClient, holdServer := net.Pipe()
	holdErrCh := make(chan error, 1)
	go func() {
		holdErrCh <- router.PortForward(context.Background(), "owner-a", "uid-old", 9090, holdServer)
	}()
	time.Sleep(25 * time.Millisecond)

	// Delete uid-old and recreate same-name Pod "web" with uid-new.
	if err := router.DeletePod("owner-a", "uid-old"); err != nil {
		t.Fatalf("DeletePod uid-old: %v", err)
	}
	router.RegisterPod("owner-a", "uid-new", "web")
	_ = router.StartContainerAttempt("owner-a", "uid-new", "app", 1)
	_ = router.AppendLog("owner-a", "uid-new", "app", 1, "stdout", "new-pod-started")

	// Old follow stream closes cleanly against uid-old without seeing uid-new's logs.
	select {
	case line, open := <-followCh:
		if open {
			t.Fatalf("uid-old follow stream leaked line after delete: %+v", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("uid-old follow stream did not terminate after Pod delete")
	}
	// Old port-forward terminates with ErrStreamClosedByUID.
	select {
	case err := <-holdErrCh:
		if !errors.Is(err, ErrStreamClosedByUID) {
			t.Fatalf("expected ErrStreamClosedByUID on deleted Pod port-forward, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("uid-old port-forward did not terminate on Pod delete")
	}
	_ = holdClient.Close()

	// 4. Cross-owner access is strictly refused on logs, exec, and port-forward.
	if _, err := router.ReadLogs(PodLogReadRequest{Owner: "owner-b", PodUID: "uid-new", ContainerName: "app"}); !errors.Is(err, ErrUnauthorizedOwner) {
		t.Fatalf("expected ErrUnauthorizedOwner for cross-owner logs, got %v", err)
	}
	if _, err := router.Exec(context.Background(), PodExecRequest{Owner: "owner-b", PodUID: "uid-new", ContainerName: "app", Command: []string{"id"}}); !errors.Is(err, ErrUnauthorizedOwner) {
		t.Fatalf("expected ErrUnauthorizedOwner for cross-owner exec, got %v", err)
	}
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	if err := router.PortForward(context.Background(), "owner-b", "uid-new", 8080, c1); !errors.Is(err, ErrUnauthorizedOwner) {
		t.Fatalf("expected ErrUnauthorizedOwner for cross-owner port-forward, got %v", err)
	}

	// 5. Audit events record scoped accesses WITHOUT logging command input or secret values.
	audits := router.AuditEvents()
	if len(audits) < 5 {
		t.Fatalf("expected audit events recorded, got %d", len(audits))
	}
	for _, ev := range audits {
		if strings.Contains(ev.Reason, secretArg) || strings.Contains(ev.Operation, secretArg) {
			t.Fatalf("audit event leaked secret exec argument: %+v", ev)
		}
	}
}
