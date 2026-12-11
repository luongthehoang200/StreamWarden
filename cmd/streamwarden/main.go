// Command streamwarden runs the API, the moderation worker, or both (see ROLES).
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/luongthehoang200/streamwarden/internal/app"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := app.FromEnv()
	if err == nil {
		err = app.Run(ctx, cfg)
	}
	if err != nil {
		slog.Error("exiting", "err", err)
		os.Exit(1)
	}
}
