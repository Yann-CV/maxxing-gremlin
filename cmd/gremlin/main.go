package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/Yann-CV/gremlin-agent/internal/gremlin"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := gremlin.Run(ctx)
	cancel()
	if err != nil {
		gremlin.PrintError(os.Stderr, err)
		os.Exit(1)
	}
}
