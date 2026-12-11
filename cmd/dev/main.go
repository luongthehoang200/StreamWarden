// Command dev runs the whole system with nothing installed but Go: embedded
// Postgres, in-memory Redis, API and worker. Data is lost on exit.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/luongthehoang200/streamwarden/internal/app"
	"github.com/luongthehoang200/streamwarden/internal/testenv"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Println("starting embedded Postgres (the first run downloads it)...")
	env, err := testenv.Start()
	if err != nil {
		return err
	}
	defer env.Close()
	// Extra workers, loadgen and psql can connect with these.
	log.Printf("DATABASE_URL=%s", env.DatabaseURL)
	log.Printf("REDIS_URL=%s", env.RedisURL)
	os.Setenv("DATABASE_URL", env.DatabaseURL)
	os.Setenv("REDIS_URL", env.RedisURL)
	if os.Getenv("API_TOKENS") == "" {
		os.Setenv("API_TOKENS", "live:service:service-token,alice:moderator:alice-token,bob:moderator:bob-token,ops:admin:admin-token")
	}
	cfg, err := app.FromEnv()
	if err != nil {
		return err
	}
	return app.Run(ctx, cfg)
}
