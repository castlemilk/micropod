// Command cassette-serve serves a recorded engine (a cassette) on a unix
// socket until interrupted, for running a docker client by hand against it:
//
//	go run ./conformance/cassette-serve testdata/cassettes/micropod-engine.json
//
// It prints the DOCKER_HOST to use. Development only; never shipped.
package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/castlemilk/micropod/dockercli/internal/cassette"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: cassette-serve <cassette.json>")
		os.Exit(2)
	}
	c, err := cassette.Load(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	s, err := cassette.Start(c)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer s.Close()
	fmt.Println(s.Host)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
}
