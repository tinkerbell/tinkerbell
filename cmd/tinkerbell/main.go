package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, done := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGHUP, syscall.SIGTERM)

	err := Execute(ctx, done, os.Args[1:])
	if errors.Is(err, errRestart) {
		// Everything has shut down. What follows returns only when it fails.
		done()
		err = restart()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", err.Error())
		done()
		os.Exit(1)
	}

	done()
}
