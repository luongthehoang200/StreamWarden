// Package testenv provides Postgres and Redis to tests and to cmd/dev. It uses
// real servers if TEST_DATABASE_URL / TEST_REDIS_URL are set. Otherwise it starts
// an embedded Postgres (real binaries, downloaded once and cached) and miniredis,
// an in-memory Redis written in Go. Nothing needs to be installed.
package testenv

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/alicebob/miniredis/v2"
	embedded "github.com/fergusstrange/embedded-postgres"
)

type Env struct {
	DatabaseURL, RedisURL string
	closers               []func()
}

func Start() (*Env, error) {
	e := &Env{DatabaseURL: os.Getenv("TEST_DATABASE_URL"), RedisURL: os.Getenv("TEST_REDIS_URL")}
	if e.DatabaseURL == "" {
		if err := e.startPostgres(); err != nil {
			e.Close()
			return nil, fmt.Errorf("embedded postgres: %w", err)
		}
	}
	if e.RedisURL == "" {
		m, err := miniredis.Run()
		if err != nil {
			e.Close()
			return nil, err
		}
		// miniredis only expires keys when told that time has passed.
		tick := time.NewTicker(100 * time.Millisecond)
		go func() {
			for range tick.C {
				m.FastForward(100 * time.Millisecond)
			}
		}()
		e.closers = append(e.closers, m.Close, tick.Stop)
		e.RedisURL = "redis://" + m.Addr()
	}
	return e, nil
}

func (e *Env) startPostgres() error {
	port, err := freePort()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "streamwarden-pg-")
	if err != nil {
		return err
	}
	e.closers = append(e.closers, func() { os.RemoveAll(dir) })
	// A private runtime path lets test packages run in parallel.
	pg := embedded.NewDatabase(embedded.DefaultConfig().
		Version(embedded.V17).Port(port).Logger(io.Discard).
		RuntimePath(filepath.Join(dir, "run")).DataPath(filepath.Join(dir, "data")))
	if err := pg.Start(); err != nil {
		return err
	}
	e.closers = append(e.closers, func() { _ = pg.Stop() })
	e.DatabaseURL = fmt.Sprintf("postgres://postgres:postgres@127.0.0.1:%d/postgres?sslmode=disable", port)
	return nil
}

func (e *Env) Close() {
	for i := len(e.closers) - 1; i >= 0; i-- {
		e.closers[i]()
	}
}

func freePort() (uint32, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return uint32(l.Addr().(*net.TCPAddr).Port), nil
}
