package common

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	redis "github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"
)

type idemFixture struct {
	mr       *miniredis.Miniredis
	idem     Idem
	calls    atomic.Int32
	failOpen atomic.Int32
	logs     *bytes.Buffer
}

func newIdemFixture(t *testing.T) *idemFixture {
	t.Helper()
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	t.Cleanup(mr.Close)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	f := &idemFixture{mr: mr, logs: &bytes.Buffer{}}
	logger := zerolog.New(f.logs)
	f.idem = Idem{R: client, TTL: 10 * time.Minute, Logger: &logger, OnFailOpen: func() { f.failOpen.Add(1) }}
	return f
}

// serve runs one request through the middleware with handler h.
func (f *idemFixture) serve(ctx context.Context, key string, h http.HandlerFunc) *httptest.ResponseRecorder {
	wrapped := f.idem.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		h(w, r)
	}))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/payments/intent", strings.NewReader(`{}`)).WithContext(ctx)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)
	return rec
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %q: %v", rec.Body.String(), err)
	}
	return body.Error.Code
}

func TestIdemFailedResponseReleasesKey(t *testing.T) {
	f := newIdemFixture(t)
	ctx := context.Background()

	if rec := f.serve(ctx, "k-500", status(http.StatusInternalServerError)); rec.Code != http.StatusInternalServerError {
		t.Fatalf("first attempt status = %d, want 500", rec.Code)
	}
	if f.mr.Exists(hashKey("k-500")) {
		t.Fatal("key kept after a failed response")
	}
	// The retry with the same key reaches the handler again.
	if rec := f.serve(ctx, "k-500", status(http.StatusCreated)); rec.Code != http.StatusCreated {
		t.Fatalf("retry status = %d, want 201", rec.Code)
	}
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("handler calls = %d, want 2", n)
	}
}

func TestIdemClientErrorReleasesKey(t *testing.T) {
	f := newIdemFixture(t)
	f.serve(context.Background(), "k-409", status(http.StatusConflict))
	if f.mr.Exists(hashKey("k-409")) {
		t.Fatal("key kept after a 4xx response")
	}
}

func TestIdemSuccessThenReplay(t *testing.T) {
	f := newIdemFixture(t)
	ctx := context.Background()

	if rec := f.serve(ctx, "k-201", status(http.StatusCreated)); rec.Code != http.StatusCreated {
		t.Fatalf("first status = %d, want 201", rec.Code)
	}
	if !f.mr.Exists(hashKey("k-201")) {
		t.Fatal("key not kept after success")
	}
	if ttl := f.mr.TTL(hashKey("k-201")); ttl <= 0 || ttl > 10*time.Minute {
		t.Fatalf("key TTL = %s, want (0, 10m]", ttl)
	}
	rec := f.serve(ctx, "k-201", status(http.StatusCreated))
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "IDEMPOTENT_REPLAY" {
		t.Fatalf("replay = %d %s, want 409 IDEMPOTENT_REPLAY", rec.Code, rec.Body.String())
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("handler calls = %d, want 1", n)
	}
}

func TestIdemImplicitOKKeepsKey(t *testing.T) {
	f := newIdemFixture(t)
	// Writing a body without WriteHeader is a 200.
	f.serve(context.Background(), "k-200", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{}}`))
	})
	if !f.mr.Exists(hashKey("k-200")) {
		t.Fatal("key not kept after an implicit 200")
	}
}

func TestIdemConcurrentInFlightRequest(t *testing.T) {
	f := newIdemFixture(t)
	ctx := context.Background()
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan int)
	go func() {
		rec := f.serve(ctx, "k-inflight", func(w http.ResponseWriter, _ *http.Request) {
			close(entered)
			<-release
			w.WriteHeader(http.StatusOK)
		})
		done <- rec.Code
	}()
	<-entered

	rec := f.serve(ctx, "k-inflight", status(http.StatusOK))
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "IDEMPOTENT_REPLAY" {
		t.Fatalf("second in-flight request = %d %s, want 409 IDEMPOTENT_REPLAY", rec.Code, rec.Body.String())
	}
	close(release)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", code)
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("handler calls = %d, want 1", n)
	}
}

func TestIdemNoHeaderPassesThrough(t *testing.T) {
	f := newIdemFixture(t)
	for range 2 {
		if rec := f.serve(context.Background(), "", status(http.StatusCreated)); rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201", rec.Code)
		}
	}
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("handler calls = %d, want 2", n)
	}
	if keys := f.mr.Keys(); len(keys) != 0 {
		t.Fatalf("keys stored without a header: %v", keys)
	}
}

func TestIdemCancelledRequestContextStillReleasesKey(t *testing.T) {
	f := newIdemFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	f.serve(ctx, "k-cancel", func(w http.ResponseWriter, _ *http.Request) {
		cancel() // the client went away while the handler ran
		w.WriteHeader(http.StatusInternalServerError)
	})
	if f.mr.Exists(hashKey("k-cancel")) {
		t.Fatal("key kept: the release must not use the (cancelled) request context")
	}
}

func TestIdemPanicReleasesKeyAndRepanics(t *testing.T) {
	f := newIdemFixture(t)
	defer func() {
		if recover() == nil {
			t.Fatal("panic was swallowed")
		}
		if f.mr.Exists(hashKey("k-panic")) {
			t.Fatal("key kept after a handler panic")
		}
	}()
	f.serve(context.Background(), "k-panic", func(http.ResponseWriter, *http.Request) {
		panic("boom")
	})
}

func TestIdemRedisDownFailsOpen(t *testing.T) {
	f := newIdemFixture(t)
	f.mr.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rec := f.serve(ctx, "k-down", status(http.StatusCreated))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d %s, want the handler's 201", rec.Code, rec.Body.String())
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("handler calls = %d, want 1", n)
	}
	if n := f.failOpen.Load(); n != 1 {
		t.Fatalf("fail-open hook calls = %d, want 1", n)
	}
	if !strings.Contains(f.logs.String(), `"level":"warn"`) {
		t.Fatalf("no warning logged: %s", f.logs.String())
	}
}

// The tests below come from main; TestIdemMiddlewareKeepsKeyOn4xx was dropped
// because a 4xx now releases the key (TestIdemClientErrorReleasesKey).

func newIdem(t *testing.T) (Idem, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return Idem{R: client, TTL: 10 * time.Minute}, mr
}

func idemCall(h http.Handler, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func countingHandler(status *int, calls *int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		*calls++
		w.WriteHeader(*status)
	})
}

func TestIdemMiddlewarePassesThroughWithoutHeader(t *testing.T) {
	idem, _ := newIdem(t)
	status, calls := http.StatusOK, 0
	h := idem.Middleware(countingHandler(&status, &calls))
	for i := 0; i < 2; i++ {
		if rec := idemCall(h, ""); rec.Code != http.StatusOK {
			t.Fatalf("call %d: %d", i, rec.Code)
		}
	}
	if calls != 2 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestIdemMiddlewareNilRedisPassesThrough(t *testing.T) {
	status, calls := http.StatusOK, 0
	h := Idem{}.Middleware(countingHandler(&status, &calls))
	idemCall(h, "k")
	idemCall(h, "k")
	if calls != 2 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestIdemMiddlewareRejectsReplay(t *testing.T) {
	idem, _ := newIdem(t)
	status, calls := http.StatusOK, 0
	h := idem.Middleware(countingHandler(&status, &calls))
	if rec := idemCall(h, "k1"); rec.Code != http.StatusOK {
		t.Fatalf("first: %d", rec.Code)
	}
	rec := idemCall(h, "k1")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "IDEMPOTENT_REPLAY") {
		t.Fatalf("replay: %d %s", rec.Code, rec.Body.String())
	}
	if rec := idemCall(h, "k2"); rec.Code != http.StatusOK {
		t.Fatalf("other key: %d", rec.Code)
	}
	if calls != 2 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestIdemMiddlewareReleasesKeyOn5xx(t *testing.T) {
	idem, mr := newIdem(t)
	status, calls := http.StatusBadGateway, 0
	h := idem.Middleware(countingHandler(&status, &calls))
	if rec := idemCall(h, "k"); rec.Code != http.StatusBadGateway {
		t.Fatalf("first: %d", rec.Code)
	}
	if mr.Exists(hashKey("k")) {
		t.Fatal("key must be released after a 5xx")
	}
	status = http.StatusOK
	if rec := idemCall(h, "k"); rec.Code != http.StatusOK {
		t.Fatalf("retry with same key: %d", rec.Code)
	}
	if rec := idemCall(h, "k"); rec.Code != http.StatusConflict {
		t.Fatalf("after success the key is locked: %d", rec.Code)
	}
	if calls != 2 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestIdemMiddlewareReleasesKeyOnPanic(t *testing.T) {
	idem, mr := newIdem(t)
	h := idem.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		idemCall(h, "k")
	}()
	if recovered != "boom" {
		t.Fatalf("panic must propagate to the recoverer, got %v", recovered)
	}
	if mr.Exists(hashKey("k")) {
		t.Fatal("key must be released after a panic (it ends as a 500)")
	}
}

func TestIdemMiddlewareImplicitOKOnWrite(t *testing.T) {
	idem, mr := newIdem(t)
	h := idem.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	idemCall(h, "k")
	if !mr.Exists(hashKey("k")) {
		t.Fatal("implicit 200 must keep the key")
	}
	if http.NewResponseController(&statusRecorder{ResponseWriter: httptest.NewRecorder()}).Flush() != nil {
		t.Fatal("recorder must unwrap to a flusher")
	}
}
