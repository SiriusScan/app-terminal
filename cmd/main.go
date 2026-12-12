package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/SiriusScan/app-terminal/internal/terminal"
	"github.com/SiriusScan/go-api/sirius/slogger"
)

func main() {
	slogger.Init()

	slog.Info("terminal service starting")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)

	// Create and initialize terminal manager bound to the signal context
	manager, err := terminal.NewManagerWithContext(ctx)
	if err != nil {
		stop()
		slog.Error("failed to create terminal manager", "error", err)
		os.Exit(1)
	}
	defer stop()
	defer manager.Shutdown()

	// Start listening for terminal commands with automatic reconnection
	go manager.ListenForCommands()

	// Wait for shutdown signal
	<-ctx.Done()
	stop()

	slog.Info("shutting down terminal service")
}
