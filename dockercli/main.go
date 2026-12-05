// Command micropod-docker is Micropod's docker command. Micropod links it as
// `docker` and `docker-compose`; it speaks the docker command line and
// drives the Micropod engine through its Engine API, with no part of
// Docker's own client in it.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/castlemilk/micropod/dockercli/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Main(ctx, os.Args, cli.Streams{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}, os.Getenv)
	stop()
	os.Exit(code)
}
