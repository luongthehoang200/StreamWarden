package perm

import (
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/luongthehoang200/streamwarden/internal/store"
)

// A reader loads "allowed", the account is banned, and only then does the reader
// write what it saw to the cache.
func TestStaleCacheWriteCannotHideABan(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer rdb.Close()
	s := New(rdb, nil) // nil store: every read below must come from the cache

	allowed := store.Permissions{UserID: "u", Version: 1, CanGoLive: true}
	banned := store.Permissions{UserID: "u", Version: 2, CanGoLive: false}
	for _, p := range []store.Permissions{allowed, banned, allowed} {
		if err := s.put(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Get(t.Context(), "u")
	if err != nil {
		t.Fatal(err)
	}
	if got.CanGoLive {
		t.Error("stale write made a banned account look allowed")
	}
}
