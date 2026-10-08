//go:build integration

package payment

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	redis "github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/events"
	"github.com/noah-isme/backend-toko/internal/lock"
	"github.com/noah-isme/backend-toko/internal/tenant"
)

// TestIntentLockConcurrentCreateIntentIntegration runs two concurrent
// CreateIntent calls for one PENDING_PAYMENT order of a fresh tenant against a
// real Postgres and Redis. The per-order lock must leave exactly one payment
// row, and both calls must return it.
//
// Run: DATABASE_URL=... REDIS_URL=redis://localhost:6379 go test -tags integration ./internal/payment -run TestIntentLock
// The test uses Redis DB 5 unless REDIS_URL names a non-zero DB.
func TestIntentLockConcurrentCreateIntentIntegration(t *testing.T) {
	dsn, redisURL := os.Getenv("DATABASE_URL"), os.Getenv("REDIS_URL")
	if dsn == "" || redisURL == "" {
		t.Skip("DATABASE_URL and REDIS_URL must be set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	t.Cleanup(pool.Close)
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatalf("parse REDIS_URL: %v", err)
	}
	if opts.DB == 0 {
		opts.DB = 5
	}
	rdb := redis.NewClient(opts)
	t.Cleanup(func() { _ = rdb.Close() })
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Fatalf("ping redis: %v", err)
	}

	suffix := uuid.NewString()[:8]
	tenantID, productID, variantID, orderID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	t.Cleanup(func() {
		for _, stmt := range []string{
			`DELETE FROM orders WHERE tenant_id = $1`,
			`DELETE FROM products WHERE tenant_id = $1`,
			`DELETE FROM tenants WHERE id = $1`,
		} {
			if _, err := pool.Exec(context.Background(), stmt, tenantID); err != nil {
				t.Errorf("cleanup %q: %v", stmt, err)
			}
		}
	})
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO tenants (id, slug, name) VALUES ($1, $2, $3)`, []any{tenantID, "it-intent-lock-" + suffix, "intent lock integration " + suffix}},
		{`INSERT INTO products (id, title, slug, price, tenant_id) VALUES ($1, 'Intent Lock IT', $2, 1000, $3)`, []any{productID, "it-intent-lock-" + suffix, tenantID}},
		{`INSERT INTO product_variants (id, product_id, price, stock) VALUES ($1, $2, 1000, 10)`, []any{variantID, productID}},
		{`INSERT INTO orders (id, status, pricing_subtotal, pricing_total, tenant_id) VALUES ($1, 'PENDING_PAYMENT', 2000, 2000, $2)`, []any{orderID, tenantID}},
		{`INSERT INTO inventory_reservations (id, tenant_id, order_id, product_id, variant_id, qty, status, expires_at) VALUES ($1, $2, $3, $4, $5, 2, 'RESERVED', now() + interval '10 minutes')`, []any{uuid.New(), tenantID, orderID, productID, variantID}},
	} {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("setup %q: %v", s.sql, err)
		}
	}

	logger := zerolog.New(zerolog.NewTestWriter(t))
	provider := &countingProvider{delay: 200 * time.Millisecond}
	svc := &Service{
		Q:        dbgen.New(pool),
		Pool:     pool,
		Provider: provider,
		Logger:   &logger,
		Locker:   &lock.Locker{R: rdb, RetryBackoff: 20 * time.Millisecond},
		LockTTL:  30 * time.Second,
	}
	reqCtx := tenant.WithTenant(ctx, tenantID.String())

	var wg sync.WaitGroup
	results := make([]dbgen.Payment, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = svc.CreateIntent(reqCtx, orderID.String(), 2000, "bank_transfer", "")
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("CreateIntent call %d: %v", i, err)
		}
	}

	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM payments WHERE order_id = $1`, orderID).Scan(&count); err != nil {
		t.Fatalf("count payments: %v", err)
	}
	if count != 1 {
		t.Fatalf("payments for order = %d, want 1", count)
	}
	if results[0].ID != results[1].ID {
		t.Fatalf("calls returned different payments: %s vs %s", uuid.UUID(results[0].ID.Bytes), uuid.UUID(results[1].ID.Bytes))
	}
	if n := provider.calls.Load(); n != 1 {
		t.Fatalf("provider called %d times, want 1", n)
	}
	if n, err := rdb.Exists(ctx, intentLockKey(results[0].TenantID, results[0].OrderID)).Result(); err != nil || n != 0 {
		t.Fatalf("lock key still present after both calls (exists=%d, err=%v)", n, err)
	}
}

// TestIntentGuardExpiredEmitsOrderCanceledIntegration: CreateIntent on an
// order whose only reservation expired returns 409 RESERVATION_EXPIRED,
// cancels the order and records exactly one order.canceled domain event.
//
// Run: DATABASE_URL=... REDIS_URL=redis://localhost:6379 go test -tags integration ./internal/payment -run TestIntentGuardExpired
func TestIntentGuardExpiredEmitsOrderCanceledIntegration(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL must be set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	t.Cleanup(pool.Close)

	suffix := uuid.NewString()[:8]
	tenantID, productID, variantID, orderID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	t.Cleanup(func() {
		for _, stmt := range []struct {
			sql string
			arg any
		}{
			{`DELETE FROM domain_events WHERE aggregate_id = $1`, orderID},
			{`DELETE FROM orders WHERE tenant_id = $1`, tenantID},
			{`DELETE FROM products WHERE tenant_id = $1`, tenantID},
			{`DELETE FROM tenants WHERE id = $1`, tenantID},
		} {
			if _, err := pool.Exec(context.Background(), stmt.sql, stmt.arg); err != nil {
				t.Errorf("cleanup %q: %v", stmt.sql, err)
			}
		}
	})
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO tenants (id, slug, name) VALUES ($1, $2, $3)`, []any{tenantID, "it-intent-guard-" + suffix, "intent guard integration " + suffix}},
		{`INSERT INTO products (id, title, slug, price, tenant_id) VALUES ($1, 'Intent Guard IT', $2, 1000, $3)`, []any{productID, "it-intent-guard-" + suffix, tenantID}},
		{`INSERT INTO product_variants (id, product_id, price, stock) VALUES ($1, $2, 1000, 10)`, []any{variantID, productID}},
		{`INSERT INTO orders (id, status, pricing_subtotal, pricing_total, tenant_id) VALUES ($1, 'PENDING_PAYMENT', 2000, 2000, $2)`, []any{orderID, tenantID}},
		{`INSERT INTO inventory_reservations (id, tenant_id, order_id, product_id, variant_id, qty, status, expires_at) VALUES ($1, $2, $3, $4, $5, 2, 'RESERVED', now() - interval '1 minute')`, []any{uuid.New(), tenantID, orderID, productID, variantID}},
	} {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("setup %q: %v", s.sql, err)
		}
	}

	queries := dbgen.New(pool)
	logger := zerolog.New(zerolog.NewTestWriter(t))
	svc := &Service{
		Q:        queries,
		Pool:     pool,
		Provider: &countingProvider{},
		Logger:   &logger,
		Events:   &events.Bus{Store: queries},
	}
	_, err = svc.CreateIntent(tenant.WithTenant(ctx, tenantID.String()), orderID.String(), 2000, "bank_transfer", "")
	var appErr *common.AppError
	if !errors.As(err, &appErr) || appErr.Code != CodeReservationExpired || appErr.HTTPStatus != http.StatusConflict {
		t.Fatalf("CreateIntent err = %v, want 409 RESERVATION_EXPIRED", err)
	}

	var status string
	var eventCount int
	if err := pool.QueryRow(ctx, `SELECT status::text FROM orders WHERE id = $1`, orderID).Scan(&status); err != nil {
		t.Fatalf("read order: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM domain_events WHERE topic = 'order.canceled' AND aggregate_id = $1`, orderID).Scan(&eventCount); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if status != "CANCELLED" || eventCount != 1 {
		t.Fatalf("order status = %s, order.canceled events = %d; want CANCELLED and 1", status, eventCount)
	}
}
