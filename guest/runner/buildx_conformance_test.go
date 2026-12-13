package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBuildxSelectionRegistryReversibleSwitchAndCapabilities(t *testing.T) {
	caps := DefaultBuildxCapabilityProfile(false)
	if caps.VersionWindow.RequiresLegacyEnv {
		t.Fatal("default buildx window must not require DOCKER_BUILDKIT=0")
	}
	if err := caps.ValidateCapabilities([]string{"docker", "oci"}, []string{"linux/arm64", "linux/amd64"}, []string{"registry", "local"}, nil); err != nil {
		t.Fatalf("supported capabilities rejected: %v", err)
	}
	// Unsupported entitlements and exporters must fail visibly rather than silently succeeding.
	if err := caps.ValidateCapabilities([]string{"docker"}, []string{"linux/arm64"}, nil, []string{"security.insecure"}); err == nil {
		t.Fatal("unsupported entitlement security.insecure accepted")
	}
	if err := caps.ValidateCapabilities([]string{"moby-fake"}, []string{"linux/arm64"}, nil, nil); err == nil {
		t.Fatal("unsupported exporter accepted")
	}

	// Reversible builder selection across default context and explicit remote driver.
	reg := NewBuilderSelectionRegistry(BuilderRegistration{
		Name:        "desktop-linux",
		Driver:      BuilderRouteDefaultContext,
		Endpoint:    "unix:///var/run/docker.sock",
		ContextName: "desktop-linux",
		ManagedBy:   "user",
	})
	if err := reg.RegisterAndUse(BuilderRegistration{
		Name:        "micropod",
		Driver:      BuilderRouteDefaultContext,
		Endpoint:    "unix:///Users/test/.micropod/hvf/run/docker.sock",
		ContextName: "micropod",
		ManagedBy:   "micropod",
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterAndUse(BuilderRegistration{
		Name:      "micropod-remote",
		Driver:    BuilderRouteRemoteDriver,
		Endpoint:  "unix:///Users/test/.micropod/hvf/run/buildkit.sock",
		ManagedBy: "micropod",
	}); err != nil {
		t.Fatal(err)
	}
	if got := reg.Active().Name; got != "micropod-remote" {
		t.Fatalf("active = %q, want micropod-remote", got)
	}

	restored, err := reg.Remove("micropod-remote")
	if err != nil || restored != "micropod" {
		t.Fatalf("remove micropod-remote restored=%q err=%v, want micropod", restored, err)
	}
	restored, err = reg.Remove("micropod")
	if err != nil || restored != "desktop-linux" {
		t.Fatalf("remove micropod restored=%q err=%v, want desktop-linux", restored, err)
	}
}

func TestBuildxUpgradeMuxH2CAndSessionConcurrencySlowReaderAndCleanup(t *testing.T) {
	// Echo handler over upgraded /grpc and /session streams with real HTTP/1.1 101 negotiation.
	mux := NewBuildxUpgradeMux(4, 16<<10, 150*time.Millisecond, func(ctx context.Context, path, sessionID string, rw io.ReadWriter) error {
		_, err := io.Copy(rw, rw)
		return err
	})

	// 1. Verify missing Upgrade: h2c returns 400 Bad Request cleanly.
	{
		c1, c2 := net.Pipe()
		done := make(chan error, 1)
		go func() { done <- mux.HandleRawConn(context.Background(), c2) }()
		_, _ = io.WriteString(c1, "POST /grpc HTTP/1.1\r\nHost: docker\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(c1), nil)
		if err != nil {
			t.Fatalf("read 400 response: %v", err)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", resp.StatusCode)
		}
		_ = c1.Close()
		<-done
	}

	// 2. Verify concurrent /grpc + /session 101 upgrades and large 256 KiB bidirectional transfers.
	const payloadSize = 256 << 10
	payload := bytes.Repeat([]byte("micropod-buildx-frame-"), payloadSize/22+1)[:payloadSize]
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c1, c2 := net.Pipe()
			srvDone := make(chan error, 1)
			go func() { srvDone <- mux.HandleRawConn(context.Background(), c2) }()

			route := "/grpc"
			extra := ""
			if idx%2 == 1 {
				route = "/session"
				extra = fmt.Sprintf("X-Docker-Expose-Session-Uuid: sess-%d\r\n", idx)
			}
			reqStr := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n%s\r\n", route, extra)
			if _, err := io.WriteString(c1, reqStr); err != nil {
				errCh <- err
				return
			}
			br := bufio.NewReader(c1)
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				errCh <- err
				return
			}
			if resp.StatusCode != http.StatusSwitchingProtocols || !strings.EqualFold(resp.Header.Get("Upgrade"), "h2c") {
				errCh <- fmt.Errorf("unexpected upgrade response: %d %+v", resp.StatusCode, resp.Header)
				return
			}

			writeDone := make(chan error, 1)
			go func() {
				_, werr := c1.Write(payload)
				writeDone <- werr
			}()
			got := make([]byte, len(payload))
			if _, err := io.ReadFull(br, got); err != nil {
				errCh <- err
				return
			}
			if werr := <-writeDone; werr != nil {
				errCh <- werr
				return
			}
			if !bytes.Equal(got, payload) {
				errCh <- errors.New("bidirectional payload mismatch")
				return
			}
			_ = c1.Close()
			<-srvDone
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent upgrade failed: %v", err)
	}

	// 3. Slow-reader write backpressure times out cleanly instead of deadlocking or leaking.
	{
		c1, c2 := net.Pipe()
		srvDone := make(chan error, 1)
		slowMux := NewBuildxUpgradeMux(2, 4<<10, 60*time.Millisecond, func(ctx context.Context, path, sessionID string, rw io.ReadWriter) error {
			_, err := rw.Write(bytes.Repeat([]byte("Z"), 64<<10))
			return err
		})
		go func() { srvDone <- slowMux.HandleRawConn(context.Background(), c2) }()
		_, _ = io.WriteString(c1, "POST /session HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: h2c\r\nX-Docker-Expose-Session-Uuid: slow-1\r\n\r\n")
		br := bufio.NewReader(c1)
		resp, err := http.ReadResponse(br, nil)
		if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("slow reader upgrade: resp=%v err=%v", resp, err)
		}
		// Never read the 64 KiB body; server write deadline must abort cleanly.
		select {
		case srvErr := <-srvDone:
			if srvErr == nil {
				t.Fatal("expected slow-reader write deadline error, got nil")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("slow-reader server hung past write timeout")
		}
		_ = c1.Close()
		if slowMux.ActiveSessionCount() != 0 {
			t.Fatalf("leaked slow-reader sessions: %d", slowMux.ActiveSessionCount())
		}
	}

	// Verify zero active sessions leaked across all concurrent transfers.
	if mux.ActiveSessionCount() != 0 {
		t.Fatalf("leaked active sessions: %d", mux.ActiveSessionCount())
	}
}

func TestBuildxBakeParallelTargetsComposeAndConformanceReport(t *testing.T) {
	caps := DefaultBuildxCapabilityProfile(false)

	// Bake HCL/JSON inheritance, overrides, shared immutable contexts, and parallel targets.
	def := BakeDefinition{
		Groups: map[string]BakeGroupSpec{
			"default": {Name: "default", Targets: []string{"api", "worker", "web"}},
		},
		Targets: map[string]BakeTargetSpec{
			"base": {
				Name:          "base",
				ContextPath:   "./monorepo",
				ContextDigest: "sha256:monorepo-immutable-ctx",
				Platforms:     []string{"linux/arm64"},
				Args:          map[string]string{"GO_VERSION": "1.26"},
			},
			"api": {
				Name:     "api",
				Inherits: []string{"base"},
				Target:   "api",
				Tags:     []string{"app/api:dev"},
			},
			"worker": {
				Name:     "worker",
				Inherits: []string{"base"},
				Target:   "worker",
				Tags:     []string{"app/worker:dev"},
			},
			"web": {
				Name:          "web",
				ContextPath:   "./web",
				ContextDigest: "sha256:web-immutable-ctx",
				Target:        "prod",
				Tags:          []string{"app/web:dev"},
			},
		},
	}

	rep, err := ExecuteBakeGroup(context.Background(), caps, def, "default", map[string]string{"GIT_SHA": "abc123"}, true,
		func(ctx context.Context, target BakeTargetSpec) (string, error) {
			if target.Args["GIT_SHA"] != "abc123" {
				return "", fmt.Errorf("missing override GIT_SHA on %s", target.Name)
			}
			return fmt.Sprintf("sha256:out-%s-%s", target.Name, target.Target), nil
		})
	if err != nil {
		t.Fatalf("ExecuteBakeGroup: %v", err)
	}
	if !rep.AllSucceeded || len(rep.Results) != 3 || rep.ActiveAtExit != 0 {
		t.Fatalf("unexpected bake report: %+v", rep)
	}
	if rep.SharedContextReuses < 1 {
		t.Fatalf("expected shared context reuse between api and worker: %+v", rep)
	}

	// Failure propagation cancels sibling targets cleanly under failFast.
	failRep, failErr := ExecuteBakeGroup(context.Background(), caps, def, "default", nil, true,
		func(ctx context.Context, target BakeTargetSpec) (string, error) {
			if target.Name == "api" {
				return "", errors.New("compile failed")
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(2 * time.Second):
				return "sha256:late", nil
			}
		})
	if failErr == nil || failRep.AllSucceeded || failRep.ActiveAtExit != 0 {
		t.Fatalf("expected fail-fast cancellation with zero active targets, got rep=%+v err=%v", failRep, failErr)
	}

	// Compose multi-service build plan reuses the exact same parallel coordinator.
	composeDef := ComposeToBakeDefinition([]ComposeServiceBuild{
		{ServiceName: "frontend", ContextPath: ".", ContextDigest: "sha256:compose-ctx", Target: "frontend", ImageTag: "stack/frontend:local"},
		{ServiceName: "backend", ContextPath: ".", ContextDigest: "sha256:compose-ctx", Target: "backend", ImageTag: "stack/backend:local"},
	})
	composeRep, err := ExecuteBakeGroup(context.Background(), caps, composeDef, "default", nil, true,
		func(ctx context.Context, target BakeTargetSpec) (string, error) {
			return "sha256:compose-" + target.Name, nil
		})
	if err != nil || !composeRep.AllSucceeded || composeRep.SharedContextReuses != 1 {
		t.Fatalf("compose multi-service build failed: rep=%+v err=%v", composeRep, err)
	}

	// Versioned conformance report ties every workflow to structured protocol verification.
	conf := BuildxConformanceReport{
		SchemaVersion:   "micropod.buildx-conformance/v1",
		BackendIdentity: caps.BackendIdentity,
		VersionWindow:   caps.VersionWindow,
		AllRequiredPass: true,
		Rows: []BuildxConformanceRow{
			{WorkflowID: "builder-selection-default-and-remote", TestName: "TestBuildxSelectionRegistryReversibleSwitchAndCapabilities", ProtocolMethod: "docker-context+remote-driver", Status: "pass", Detail: "reversible selection restores prior builder"},
			{WorkflowID: "transport-grpc-h2c-and-session", TestName: "TestBuildxUpgradeMuxH2CAndSessionConcurrencySlowReaderAndCleanup", ProtocolMethod: "http1.1-101-h2c-hijack", Status: "pass", Detail: "4 concurrent streams + 256 KiB bidirectional + slow-reader timeout"},
			{WorkflowID: "bake-parallel-and-compose", TestName: "TestBuildxBakeParallelTargetsComposeAndConformanceReport", ProtocolMethod: "control-solve-structured-graph", Status: "pass", Detail: "inheritance, overrides, shared immutable context, fail-fast cancel"},
		},
	}
	if err := ValidateConformanceReport(conf); err != nil {
		t.Fatalf("ValidateConformanceReport: %v", err)
	}
}
