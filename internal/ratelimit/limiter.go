package ratelimit

import (
	"context"
	"errors"
	"github.com/redis/go-redis/v9"
	"time"
)

type Limiter struct {
	Client *redis.Client
	Prefix string
}

func New(raw, prefix string) (Limiter, error) {
	if raw == "" {
		return Limiter{}, errors.New("REDIS_URL required")
	}
	o, e := redis.ParseURL(raw)
	if e != nil {
		return Limiter{}, errors.New("invalid Redis URL")
	}
	o.DialTimeout = 3 * time.Second
	o.ReadTimeout = 2 * time.Second
	o.WriteTimeout = 2 * time.Second
	return Limiter{Client: redis.NewClient(o), Prefix: prefix}, nil
}

var increment = redis.NewScript(`local n=redis.call('INCR',KEYS[1]); if n==1 then redis.call('EXPIRE',KEYS[1],ARGV[1]); end; return n`)

// Allow counts one use of key and reports whether it is within the limit per minute.
func (l Limiter) Allow(ctx context.Context, key string, limit int) (bool, error) {
	return l.AllowFor(ctx, key, limit, time.Minute)
}

// AllowFor is Allow for a window that starts with the first use.
func (l Limiter) AllowFor(ctx context.Context, key string, limit int, window time.Duration) (bool, error) {
	n, e := increment.Run(ctx, l.Client, []string{l.Prefix + ":" + key}, int(window.Seconds())).Int64()
	return e == nil && n <= int64(limit), e
}

// Reset forgets the uses of key.
func (l Limiter) Reset(ctx context.Context, key string) error {
	return l.Client.Del(ctx, l.Prefix+":"+key).Err()
}
