// Package perm answers "may this account comment / go live?". Every comment and
// every stream start asks, so it has to be fast, and it has to keep working when
// Redis does not.
package perm

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"

	"github.com/luongthehoang200/streamwarden/internal/metrics"
	"github.com/luongthehoang200/streamwarden/internal/store"
)

// maxTTL bounds staleness if an update were ever missed.
const maxTTL = time.Minute

type Service struct {
	rdb   redis.UniversalClient // should have short timeouts and no retries
	store *store.Store
	group singleflight.Group
}

func New(rdb redis.UniversalClient, s *store.Store) *Service { return &Service{rdb: rdb, store: s} }

func (s *Service) Get(ctx context.Context, userID string) (store.Permissions, error) {
	source := "db"
	raw, err := s.rdb.HGet(ctx, cacheKey(userID), "body").Bytes()
	if err == nil {
		var p store.Permissions
		if err := json.Unmarshal(raw, &p); err == nil {
			metrics.PermissionLookups.WithLabelValues("cache").Inc()
			return p, nil
		}
	} else if !errors.Is(err, redis.Nil) {
		source = "db_cache_down"
	}
	metrics.PermissionLookups.WithLabelValues(source).Inc()

	// When a popular account's entry expires, one query serves everyone waiting.
	// It is detached from ctx so that one caller giving up doesn't fail the rest.
	v, err, _ := s.group.Do(userID, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		return s.load(ctx, userID)
	})
	if err != nil {
		return store.Permissions{}, err
	}
	return v.(store.Permissions), nil
}

// Refresh reloads an account from Postgres into the cache.
func (s *Service) Refresh(ctx context.Context, userID string) error {
	p, err := s.store.Permissions(ctx, userID)
	if err != nil {
		return err
	}
	return s.put(ctx, p)
}

func (s *Service) load(ctx context.Context, userID string) (store.Permissions, error) {
	p, err := s.store.Permissions(ctx, userID)
	if err != nil {
		return p, err
	}
	if err := s.put(ctx, p); err != nil {
		slog.Warn("permission cache write failed", "err", err)
	}
	return p, nil
}

// setIfNotOlder refuses to replace a newer version. Deleting the key on change is
// not enough: a reader that queried Postgres just before a ban could write its
// stale "allowed" just after the delete, and the ban would be invisible until
// the entry expired.
var setIfNotOlder = redis.NewScript(`
	local cached = redis.call('HGET', KEYS[1], 'version')
	if cached and tonumber(cached) > tonumber(ARGV[1]) then return 0 end
	redis.call('HSET', KEYS[1], 'version', ARGV[1], 'body', ARGV[2])
	redis.call('PEXPIRE', KEYS[1], ARGV[3])
	return 1`)

func (s *Service) put(ctx context.Context, p store.Permissions) error {
	ttl := maxTTL
	for _, r := range p.Restrictions {
		// Expire the entry when the first restriction ends, so nobody stays
		// muted past their time.
		if r.Until != nil {
			ttl = min(ttl, time.Until(*r.Until))
		}
	}
	if ttl < time.Millisecond {
		ttl = time.Millisecond
	}
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return setIfNotOlder.Run(ctx, s.rdb, []string{cacheKey(p.UserID)}, p.Version, body, ttl.Milliseconds()).Err()
}

func cacheKey(userID string) string { return "perm:" + userID }
