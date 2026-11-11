package lock

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Locker provides a Redis-backed distributed lock.
type Locker struct {
	R            *redis.Client
	RetryBackoff time.Duration
}

// WithLock executes fn while holding a lock for the provided key. The lock is
// released automatically even if fn returns an error. When the lock cannot be
// acquired before the context is cancelled an error is returned.
func (l Locker) WithLock(ctx context.Context, key string, ttl time.Duration, fn func(context.Context) error) error {
	if l.R == nil {
		return errors.New("lock: redis client not configured")
	}
	if fn == nil {
		return errors.New("lock: callback not provided")
	}
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	token := uuid.NewString()
	retry := l.RetryBackoff
	if retry <= 0 {
		retry = 50 * time.Millisecond
	}

	for {
		ok, err := l.R.SetNX(ctx, key, token, ttl).Result()
		if err != nil {
			return err
		}
		if ok {
			defer l.release(context.Background(), key, token)
			return fn(ctx)
		}
		timer := time.NewTimer(retry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// TryAcquire makes a single attempt to take the lock for key and never waits.
// When acquired is true the caller must call release (safe to call more than
// once); it deletes the key only if this caller still owns it. When the key is
// already held, acquired is false and err is nil. A Redis failure returns err.
// Unlike TryLock it hands the lock to the caller instead of running a
// callback, so the caller can tell "held by someone else" apart from "Redis
// unreachable" and choose to poll or fail open.
func (l Locker) TryAcquire(ctx context.Context, key string, ttl time.Duration) (release func(), acquired bool, err error) {
	noop := func() {}
	if l.R == nil {
		return noop, false, errors.New("lock: redis client not configured")
	}
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	token := uuid.NewString()
	ok, err := l.R.SetNX(ctx, key, token, ttl).Result()
	if err != nil {
		return noop, false, err
	}
	if !ok {
		return noop, false, nil
	}
	var once sync.Once
	return func() {
		once.Do(func() { l.release(context.Background(), key, token) })
	}, true, nil
}

// TryLock makes a single attempt to take the lock. When another holder has it,
// TryLock returns (false, nil) without running fn. Otherwise it runs fn while
// holding the lock, releases it, and returns (true, fn's error). Periodic jobs
// use it so only one instance runs each tick and the others skip instead of
// queueing up behind the holder.
func (l Locker) TryLock(ctx context.Context, key string, ttl time.Duration, fn func(context.Context) error) (bool, error) {
	if l.R == nil {
		return false, errors.New("lock: redis client not configured")
	}
	if fn == nil {
		return false, errors.New("lock: callback not provided")
	}
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	token := uuid.NewString()
	ok, err := l.R.SetNX(ctx, key, token, ttl).Result()
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	defer l.release(context.Background(), key, token)
	return true, fn(ctx)
}

// TryLease takes key for ttl if it is free and reports whether it did. It
// never waits and never releases: the lease simply expires. Use it for
// periodic jobs that should run at most once per ttl across replicas, where
// releasing early would let the next replica's tick run the job again.
func (l Locker) TryLease(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	if l.R == nil {
		return false, errors.New("lock: redis client not configured")
	}
	if ttl <= 0 {
		return false, errors.New("lock: lease ttl must be positive")
	}
	return l.R.SetNX(ctx, key, uuid.NewString(), ttl).Result()
}

func (l Locker) release(ctx context.Context, key, token string) {
	const script = `if redis.call("get", KEYS[1]) == ARGV[1] then
  return redis.call("del", KEYS[1])
else
  return 0
end`
	if err := l.R.Eval(ctx, script, []string{key}, token).Err(); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unknown command") {
			_ = l.R.Del(ctx, key).Err()
		}
	}
}
