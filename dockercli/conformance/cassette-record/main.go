// Command cassette-record records a real engine's answers into a cassette:
//
//	go run ./conformance/cassette-record ~/.micropod/hvf/run/docker.sock out.json
//
// It prints the DOCKER_HOST to point a docker client at, and writes the
// cassette when interrupted. Development only; never shipped. Use it only
// against an engine you may use: everything the client does goes through.
package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/castlemilk/micropod/dockercli/internal/cassette"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: cassette-record <engine socket> <cassette.json>")
		os.Exit(2)
	}
	r, err := cassette.Record(os.Args[1], "recorded by cassette-record")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(r.Host)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	if err := r.Stop().Save(os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
