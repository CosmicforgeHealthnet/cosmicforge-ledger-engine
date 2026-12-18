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

func (l Limiter) Allow(ctx context.Context, key string, limit int) (bool, error) {
	n, e := increment.Run(ctx, l.Client, []string{l.Prefix + ":" + key}, 60).Int64()
	return n <= int64(limit), e
}
