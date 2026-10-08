package payment

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	redis "github.com/redis/go-redis/v9"

	"github.com/noah-isme/backend-toko/internal/cart"
	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/lock"
	"github.com/noah-isme/backend-toko/internal/obs"
	"github.com/noah-isme/backend-toko/internal/tenant"
)

// intentDB is a dbgen.DBTX that answers the queries CreateIntent issues when
// no pool is configured (payable guard skipped): GetOrderByID,
// GetLatestPaymentByOrder, CreatePayment and InsertPaymentEvent.
type intentDB struct {
	mu       sync.Mutex
	order    dbgen.Order
	payments []dbgen.Payment
}

func (db *intentDB) Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (db *intentDB) Query(context.Context, string, ...interface{}) (pgx.Rows, error) {
	return nil, errors.New("intentDB: Query not supported")
}

func (db *intentDB) QueryRow(_ context.Context, sql string, args ...interface{}) pgx.Row {
	db.mu.Lock()
	defer db.mu.Unlock()
	switch {
	case strings.Contains(sql, "-- name: GetOrderByID :one"):
		return structRow{v: db.order}
	case strings.Contains(sql, "-- name: GetLatestPaymentByOrder :one"):
		if len(db.payments) == 0 {
			return structRow{err: pgx.ErrNoRows}
		}
		return structRow{v: db.payments[len(db.payments)-1]}
	case strings.Contains(sql, "-- name: CreatePayment :one"):
		p := dbgen.Payment{
			ID:              pgUUID(),
			OrderID:         args[0].(pgtype.UUID),
			Provider:        args[1].(pgtype.Text),
			Channel:         args[2].(pgtype.Text),
			Status:          args[3].(dbgen.PaymentStatus),
			ProviderPayload: args[4].([]byte),
			IntentToken:     args[5].(pgtype.Text),
			RedirectUrl:     args[6].(pgtype.Text),
			Amount:          args[7].(pgtype.Int8),
			ExpiresAt:       args[8].(pgtype.Timestamptz),
			TenantID:        args[9].(pgtype.UUID),
		}
		db.payments = append(db.payments, p)
		return structRow{v: p}
	}
	return structRow{err: fmt.Errorf("intentDB: unexpected query %q", sql)}
}

func (db *intentDB) paymentCount() int {
	db.mu.Lock()
	defer db.mu.Unlock()
	return len(db.payments)
}

// structRow scans the fields of v, in declaration order, into dest. sqlc scans
// model rows in exactly that order.
type structRow struct {
	v   any
	err error
}

func (r structRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	rv := reflect.ValueOf(r.v)
	if rv.NumField() != len(dest) {
		return fmt.Errorf("structRow: %d fields, %d destinations", rv.NumField(), len(dest))
	}
	for i, d := range dest {
		reflect.ValueOf(d).Elem().Set(rv.Field(i))
	}
	return nil
}

type countingProvider struct {
	calls atomic.Int32
	delay time.Duration
	err   error
}

func (p *countingProvider) CreateIntent(ctx context.Context, req IntentRequest) (IntentResponse, error) {
	p.calls.Add(1)
	if p.delay > 0 {
		select {
		case <-time.After(p.delay):
		case <-ctx.Done():
			return IntentResponse{}, ctx.Err()
		}
	}
	if p.err != nil {
		return IntentResponse{}, p.err
	}
	return IntentResponse{Provider: "stub", Token: "tok-" + req.OrderID, RedirectURL: "https://pay.test/" + req.OrderID}, nil
}

func (p *countingProvider) VerifyWebhook(*http.Request, []byte) (WebhookVerifyResult, error) {
	return WebhookVerifyResult{}, errors.New("not used")
}

type intentLockFixture struct {
	svc      *Service
	db       *intentDB
	provider *countingProvider
	mr       *miniredis.Miniredis
	ctx      context.Context
	tenantID pgtype.UUID
	orderID  pgtype.UUID
}

func newIntentLockFixture(t *testing.T) *intentLockFixture {
	t.Helper()
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	t.Cleanup(mr.Close)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })

	tenantID, orderID := pgUUID(), pgUUID()
	db := &intentDB{order: dbgen.Order{
		ID: orderID, TenantID: tenantID, UserID: pgUUID(),
		Status: dbgen.OrderStatusPENDINGPAYMENT, PricingTotal: 150000,
	}}
	provider := &countingProvider{}
	svc := &Service{
		Q:                  dbgen.New(db),
		Provider:           provider,
		Locker:             &lock.Locker{R: client, RetryBackoff: 10 * time.Millisecond},
		LockTTL:            time.Minute,
		LockAcquireTimeout: 100 * time.Millisecond,
	}
	return &intentLockFixture{
		svc: svc, db: db, provider: provider, mr: mr,
		ctx:      tenant.WithTenant(context.Background(), cart.UUIDString(tenantID)),
		tenantID: tenantID, orderID: orderID,
	}
}

func (f *intentLockFixture) key() string {
	return "lock:payment-intent:" + cart.UUIDString(f.tenantID) + ":" + cart.UUIDString(f.orderID)
}

func (f *intentLockFixture) create() (dbgen.Payment, error) {
	return f.svc.CreateIntent(f.ctx, cart.UUIDString(f.orderID), 150000, "bank_transfer", "")
}

func TestIntentLockKeyFormat(t *testing.T) {
	f := newIntentLockFixture(t)
	if got := intentLockKey(f.tenantID, f.orderID); got != f.key() {
		t.Fatalf("intentLockKey = %q, want %q", got, f.key())
	}
}

func TestIntentLockHeldReturnsInProgress(t *testing.T) {
	f := newIntentLockFixture(t)
	if err := f.mr.Set(f.key(), "another-request"); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	_, err := f.create()
	elapsed := time.Since(start)

	var appErr *common.AppError
	if !errors.As(err, &appErr) || appErr.Code != "INTENT_IN_PROGRESS" || appErr.HTTPStatus != http.StatusConflict {
		t.Fatalf("err = %v, want 409 INTENT_IN_PROGRESS", err)
	}
	if elapsed > time.Second {
		t.Fatalf("waited %s, want about LockAcquireTimeout (100ms)", elapsed)
	}
	if n := f.provider.calls.Load(); n != 0 {
		t.Fatalf("provider called %d times, want 0", n)
	}
	if n := f.db.paymentCount(); n != 0 {
		t.Fatalf("payments inserted = %d, want 0", n)
	}
	// The holder's key is untouched.
	if got, _ := f.mr.Get(f.key()); got != "another-request" {
		t.Fatalf("lock key = %q, want the holder's token", got)
	}
}

func TestIntentLockRedisDownFailsOpen(t *testing.T) {
	obs.MustRegisterDomainMetrics("toko", prometheus.NewRegistry())
	f := newIntentLockFixture(t)
	before := testutil.ToFloat64(obs.LockFailOpenTotal.WithLabelValues(obs.LockScopePaymentIntent))
	f.mr.Close()

	payment, err := f.create()
	if err != nil {
		t.Fatalf("CreateIntent with Redis down: %v", err)
	}
	if n := f.provider.calls.Load(); n != 1 {
		t.Fatalf("provider called %d times, want 1", n)
	}
	if !payment.IntentToken.Valid || payment.IntentToken.String != "tok-"+cart.UUIDString(f.orderID) {
		t.Fatalf("unexpected payment returned: %+v", payment)
	}
	if got := testutil.ToFloat64(obs.LockFailOpenTotal.WithLabelValues(obs.LockScopePaymentIntent)) - before; got != 1 {
		t.Fatalf("lock fail-open counter delta = %v, want 1", got)
	}
}

func TestIntentLockReleasedAfterError(t *testing.T) {
	f := newIntentLockFixture(t)
	f.provider.err = errors.New("provider down")

	if _, err := f.create(); err == nil || !strings.Contains(err.Error(), "provider down") {
		t.Fatalf("err = %v, want provider error", err)
	}
	if f.mr.Exists(f.key()) {
		t.Fatal("lock key still held after a failed attempt")
	}

	// The next attempt gets the lock immediately and succeeds.
	f.provider.err = nil
	if _, err := f.create(); err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	if f.mr.Exists(f.key()) {
		t.Fatal("lock key still held after success")
	}
	if n := f.db.paymentCount(); n != 1 {
		t.Fatalf("payments inserted = %d, want 1", n)
	}
}

func TestIntentLockProviderCallOutlivesAcquireTimeout(t *testing.T) {
	f := newIntentLockFixture(t)
	f.svc.LockAcquireTimeout = 50 * time.Millisecond
	f.provider.delay = 200 * time.Millisecond

	// The locked section runs on the request context, so a provider call
	// slower than the acquisition timeout still completes.
	if _, err := f.create(); err != nil {
		t.Fatalf("CreateIntent: %v", err)
	}
	if n := f.db.paymentCount(); n != 1 {
		t.Fatalf("payments inserted = %d, want 1", n)
	}
}

func TestIntentLockClientGoneWhileWaiting(t *testing.T) {
	f := newIntentLockFixture(t)
	f.svc.LockAcquireTimeout = 5 * time.Second
	if err := f.mr.Set(f.key(), "another-request"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	time.AfterFunc(50*time.Millisecond, cancel)

	_, err := f.svc.CreateIntent(ctx, cart.UUIDString(f.orderID), 150000, "bank_transfer", "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if n := f.provider.calls.Load(); n != 0 {
		t.Fatalf("provider called %d times, want 0", n)
	}
}

func TestIntentLockSerialisesConcurrentCalls(t *testing.T) {
	f := newIntentLockFixture(t)
	f.svc.LockAcquireTimeout = 2 * time.Second
	f.provider.delay = 100 * time.Millisecond

	var wg sync.WaitGroup
	results := make([]dbgen.Payment, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = f.create()
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if n := f.provider.calls.Load(); n != 1 {
		t.Fatalf("provider called %d times, want 1", n)
	}
	if n := f.db.paymentCount(); n != 1 {
		t.Fatalf("payments inserted = %d, want 1", n)
	}
	if results[0].ID != results[1].ID {
		t.Fatalf("calls returned different payments: %v vs %v", results[0].ID, results[1].ID)
	}
}

func TestIntentLockRedisDownFailsOpenBeforeAcquireTimeout(t *testing.T) {
	f := newIntentLockFixture(t)
	f.svc.LockAcquireTimeout = 20 * time.Second
	f.mr.Close()

	start := time.Now()
	if _, err := f.create(); err != nil {
		t.Fatalf("CreateIntent with Redis down: %v", err)
	}
	// An unreachable Redis must not be mistaken for a held lock: fail open
	// after one bounded attempt, not after the whole acquisition window.
	if elapsed := time.Since(start); elapsed > intentLockAttemptTimeout+time.Second {
		t.Fatalf("fail open took %s, want <= %s", elapsed, intentLockAttemptTimeout+time.Second)
	}
	if n := f.provider.calls.Load(); n != 1 {
		t.Fatalf("provider called %d times, want 1", n)
	}
}
