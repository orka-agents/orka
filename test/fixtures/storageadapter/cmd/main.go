/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/orka-agents/orka/test/fixtures/storageadapter"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	config, err := storageadapter.ParseFlags(os.Args[1:], os.Stderr)
	if err != nil {
		logger.Error("invalid arguments", "error", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := storageadapter.Run(ctx, config, logger); err != nil {
		logger.Error("storage adapter fixture stopped", "error", err)
		os.Exit(1)
	}
}
