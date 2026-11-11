package common

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"time"

	redis "github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"
)

// Idem provides an Idempotency-Key middleware backed by Redis.
//
// A request carrying an Idempotency-Key reserves the key before the handler
// runs. A second request with the same key while the first is in flight, or
// after it succeeded (status < 400), gets 409 IDEMPOTENT_REPLAY. A response
// with status >= 400 (or a handler panic) releases the key so the client can
// retry. When Redis fails the request is served without idempotency (fail
// open) instead of failing.
type Idem struct {
	R   *redis.Client
	TTL time.Duration
	// Logger is optional; it receives a warning on every fail-open request.
	Logger *zerolog.Logger
	// OnFailOpen is optional; it is called once per request served without a
	// key because the store failed (wired to a Prometheus counter; common
	// cannot import obs).
	OnFailOpen func()
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "idem:" + hex.EncodeToString(sum[:])
}

// statusRecorder captures the status code the handler writes.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader {
		r.status = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wroteHeader {
		r.status = http.StatusOK
		r.wroteHeader = true
	}
	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// Middleware enforces idempotency semantics for write endpoints.
func (i Idem) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Idempotency-Key")
		if header == "" || i.R == nil {
			next.ServeHTTP(w, r)
			return
		}
		key := hashKey(header)
		ok, err := i.R.SetNX(r.Context(), key, "locked", i.TTL).Result()
		if err != nil {
			if i.Logger != nil {
				i.Logger.Warn().Err(err).Str("path", r.URL.Path).
					Msg("idempotency store unavailable; serving request without idempotency (fail open)")
			}
			if i.OnFailOpen != nil {
				i.OnFailOpen()
			}
			next.ServeHTTP(w, r)
			return
		}
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, "{\"error\":{\"code\":\"IDEMPOTENT_REPLAY\",\"message\":\"duplicate request\"}}")
			return
		}

		// The request context may already be cancelled when the handler
		// returns, so the key is released or refreshed on a fresh context.
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		completed := false
		defer func() {
			if completed {
				return
			}
			// The handler panicked: release the key, then let the panic
			// continue to the recoverer.
			p := recover()
			_ = i.R.Del(context.Background(), key).Err()
			if p != nil { // nil: runtime.Goexit, nothing to re-raise
				panic(p)
			}
		}()
		next.ServeHTTP(rec, r)
		completed = true
		if rec.status >= http.StatusBadRequest {
			_ = i.R.Del(context.Background(), key).Err()
			return
		}
		_ = i.R.Expire(context.Background(), key, i.TTL).Err()
	})
}
