package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// reportHost prints the address testcontainers-go dials for a mapped port
// (DockerProvider.DaemonHost of the provider a container request gets):
// TESTCONTAINERS_HOST_OVERRIDE when set; in a container (/.dockerenv), the
// "bridge" network's gateway, else the container's default route; otherwise
// localhost. With the address go the inputs a workflow sets, so a receipt
// says which path was taken. (The provider its reaper lookup makes,
// testcontainers.NewDockerProvider() with no default network, creates a
// reaper_default network on the socket and dials that network's gateway; it
// is not asked here, so a run takes that path only where testcontainers-go
// itself does.)
func reportHost(ctx context.Context) string {
	generic, err := testcontainers.ProviderDefault.GetProvider()
	if err != nil {
		report("host", err)
		return ""
	}
	defer generic.Close()
	provider, ok := generic.(*testcontainers.DockerProvider)
	if !ok {
		report("host", fmt.Errorf("the default provider is a %T", generic))
		return ""
	}
	host, err := provider.DaemonHost(ctx)
	_, dockerenv := os.Stat("/.dockerenv")
	override, overridden := os.LookupEnv("TESTCONTAINERS_HOST_OVERRIDE")
	ryuk := "on"
	if v := os.Getenv("TESTCONTAINERS_RYUK_DISABLED"); v == "true" || v == "1" {
		ryuk = "off"
	}
	detail := fmt.Sprintf("%s (in a container: %v; override: %s; ryuk: %s)", host, dockerenv == nil, map[bool]string{true: override, false: "unset"}[overridden], ryuk)
	report("host", err, detail)
	return host
}

// shortFlows is what a workflow's tests need of testcontainers-go and no
// more: the reaper (unless it is disabled), a container with a port wait
// that dials the mapped port from here (wait.ForListeningPort's external
// check), the port dialled, and the container terminated. TC_HOLD keeps the
// process (and so its reaper session) alive a while after, for a second
// process of the same session to reuse the reaper (the path a `go test
// ./...` run of several packages takes: "reaper: from container").
func shortFlows(ctx context.Context) {
	reportHost(ctx)
	start := time.Now()
	redis, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "redis:7-alpine",
			ExposedPorts: []string{"6379/tcp"},
			Labels:       map[string]string{"sweep": "tc-go"},
			WaitingFor:   wait.ForListeningPort("6379/tcp").WithStartupTimeout(90 * time.Second),
		},
		Started: true,
	})
	report("start.port-wait", err, time.Since(start).Round(time.Millisecond))
	if err != nil {
		return
	}
	host, herr := redis.Host(ctx)
	port, perr := redis.MappedPort(ctx, "6379/tcp")
	derr := firstErr(herr, perr)
	if derr == nil {
		derr = redisPing(net.JoinHostPort(host, port.Port()))
	}
	report("mapped-port.dial", derr, host, ":", port.Port())
	if hold, err := time.ParseDuration(os.Getenv("TC_HOLD")); err == nil {
		time.Sleep(hold)
	}
	report("terminate", redis.Terminate(ctx))
}

func redisPing(addr string) error {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	fmt.Fprintf(conn, "PING\r\n")
	buf := make([]byte, 7)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, _ := io.ReadFull(conn, buf)
	if got := string(buf[:n]); got != "+PONG\r\n" {
		return fmt.Errorf("answered %q", got)
	}
	return nil
}

// inspectWhileStarting times the inspect calls a wait strategy makes
// (container.State: GET /containers/{id}/json) while a container starts:
// the reaper's port wait polls it every 100 ms. It fails when one takes
// longer than a second.
func inspectWhileStarting(ctx context.Context) {
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:  "nginx:alpine",
			Labels: map[string]string{"sweep": "tc-go"},
		},
	})
	if err != nil {
		report("inspect.starting", err)
		return
	}
	defer func() { _ = c.Terminate(ctx) }()
	var took []time.Duration
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx) }()
	var started error
	for running := true; running; {
		select {
		case started = <-done:
			running = false
		case <-time.After(50 * time.Millisecond):
		}
		t := time.Now()
		_, err := c.State(ctx)
		if err == nil {
			took = append(took, time.Since(t))
		}
	}
	for i := 0; i < 10; i++ {
		t := time.Now()
		if _, err := c.State(ctx); err == nil {
			took = append(took, time.Since(t))
		}
	}
	if started == nil && len(took) == 0 {
		started = fmt.Errorf("no inspect answered")
	}
	slices.Sort(took)
	var median, worst time.Duration
	if len(took) > 0 {
		median, worst = took[len(took)/2], took[len(took)-1]
	}
	if started == nil && worst > time.Second {
		started = fmt.Errorf("an inspect took %v", worst)
	}
	report("inspect.starting", started, fmt.Sprintf("%d inspects during and after the start, median %v, max %v", len(took), median.Round(time.Microsecond), worst.Round(time.Microsecond)))
}

// flowsMode is TC_FLOWS: "short" (shortFlows) or the full set.
func flowsMode() string { return strings.TrimSpace(os.Getenv("TC_FLOWS")) }
