// tc-go runs testcontainers-go's basic flows against DOCKER_HOST and prints
// one "name<TAB>ok|fail<TAB>detail" line for each: the Ryuk reaper, wait
// strategies (log, port, health, exec, HTTP), a mapped port, a logs
// consumer, a file copied in and out, exec, and the session reaped at the
// end; then, with the raw API, that a create body cannot set the engine's
// record of a container (engine_fields.go). Exit status 1 when any failed.
package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

var failed bool

func report(name string, err error, detail ...any) {
	if err != nil {
		failed = true
		fmt.Printf("%s\tfail\t%s\n", name, strings.ReplaceAll(err.Error(), "\n", " "))
		return
	}
	fmt.Printf("%s\tok\t%s\n", name, fmt.Sprint(detail...))
}

type consumer struct {
	mu    sync.Mutex
	lines []string
}

func (c *consumer) Accept(l testcontainers.Log) {
	c.mu.Lock()
	c.lines = append(c.lines, strings.TrimSpace(string(l.Content)))
	c.mu.Unlock()
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	reachPorts := os.Getenv("TC_PORTS") != "skip"
	if flowsMode() == "short" {
		shortFlows(ctx)
		if failed {
			os.Exit(1)
		}
		return
	}
	reportHost(ctx)

	// Redis: a port wait, a mapped port, exec, file copy.
	logs := &consumer{}
	redis, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:          "redis:7-alpine",
			ExposedPorts:   []string{"6379/tcp"},
			Labels:         map[string]string{"sweep": "tc-go"},
			WaitingFor:     wait.ForAll(wait.ForLog("Ready to accept connections"), wait.ForExposedPort().SkipInternalCheck()),
			LogConsumerCfg: &testcontainers.LogConsumerConfig{Consumers: []testcontainers.LogConsumer{logs}},
			Files:          []testcontainers.ContainerFile{{Reader: strings.NewReader("copied-in\n"), ContainerFilePath: "/tmp/in.txt", FileMode: 0o644}},
		},
		Started: true,
	})
	report("start.redis", err)
	if err == nil {
		host, herr := redis.Host(ctx)
		port, perr := redis.MappedPort(ctx, "6379/tcp")
		report("mapped-port", firstErr(herr, perr), host, ":", port.Port())
		if reachPorts && herr == nil && perr == nil {
			conn, derr := net.DialTimeout("tcp", net.JoinHostPort(host, port.Port()), 5*time.Second)
			if derr == nil {
				fmt.Fprintf(conn, "PING\r\n")
				buf := make([]byte, 7)
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				n, _ := io.ReadFull(conn, buf)
				conn.Close()
				if got := string(buf[:n]); got != "+PONG\r\n" {
					derr = fmt.Errorf("answered %q", got)
				}
			}
			report("mapped-port.dial", derr)
		}
		code, out, xerr := redis.Exec(ctx, []string{"redis-cli", "ping"})
		body, _ := io.ReadAll(out)
		if xerr == nil && (code != 0 || !strings.Contains(string(body), "PONG")) {
			xerr = fmt.Errorf("exit %d %q", code, body)
		}
		report("exec", xerr)
		rc, cerr := redis.CopyFileFromContainer(ctx, "/tmp/in.txt")
		if cerr == nil {
			b, _ := io.ReadAll(rc)
			rc.Close()
			if string(b) != "copied-in\n" {
				cerr = fmt.Errorf("read back %q", b)
			}
		}
		report("copy-file", cerr)
		cerr = redis.CopyToContainer(ctx, []byte("second\n"), "/tmp/second.txt", 0o600)
		if cerr == nil {
			_, out, cerr = redis.Exec(ctx, []string{"cat", "/tmp/second.txt"})
			if cerr == nil {
				b, _ := io.ReadAll(out)
				if !strings.Contains(string(b), "second") {
					cerr = fmt.Errorf("read %q", b)
				}
			}
		}
		report("copy-to-container", cerr)
		time.Sleep(500 * time.Millisecond)
		logs.mu.Lock()
		seen := strings.Join(logs.lines, " ")
		logs.mu.Unlock()
		var lerr error
		if !strings.Contains(seen, "Ready to accept connections") {
			lerr = fmt.Errorf("the consumer saw %q", seen)
		}
		report("log-consumer", lerr)
		rl, lerr := redis.Logs(ctx)
		if lerr == nil {
			b, _ := io.ReadAll(rl)
			rl.Close()
			if !strings.Contains(string(b), "Ready to accept") {
				lerr = fmt.Errorf("logs: %q", b)
			}
		}
		report("logs", lerr)
		state, serr := redis.State(ctx)
		report("state", serr, state != nil && state.Running)
	}

	// A health-check wait and an exec wait.
	hc, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:      "alpine:3.20",
			Cmd:        []string{"sh", "-c", "sleep 1; touch /ready; sleep 300"},
			Labels:     map[string]string{"sweep": "tc-go"},
			WaitingFor: wait.ForExec([]string{"test", "-f", "/ready"}).WithPollInterval(200 * time.Millisecond),
		},
		Started: true,
	})
	report("wait.exec", err)
	_ = hc
	health, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:  "redis:7-alpine",
			Labels: map[string]string{"sweep": "tc-go"},
			ConfigModifier: func(c *containerConfig) {
				c.Healthcheck = &healthConfig{Test: []string{"CMD", "redis-cli", "ping"}, Interval: time.Second, Retries: 10}
			},
			WaitingFor: wait.ForHealthCheck(),
		},
		Started: true,
	})
	report("wait.health", err)
	_ = health
	if reachPorts {
		web, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
			ContainerRequest: testcontainers.ContainerRequest{
				Image:        "nginx:alpine",
				ExposedPorts: []string{"80/tcp"},
				Labels:       map[string]string{"sweep": "tc-go"},
				WaitingFor:   wait.ForHTTP("/").WithPort("80/tcp").WithStartupTimeout(60 * time.Second),
			},
			Started: true,
		})
		report("wait.http", err)
		_ = web
	}
	inspectWhileStarting(ctx)
	// The session's containers go with the reaper; terminate one directly.
	if redis != nil {
		report("terminate", redis.Terminate(ctx))
	}
	engineFields(ctx)
	if failed {
		os.Exit(1)
	}
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}
