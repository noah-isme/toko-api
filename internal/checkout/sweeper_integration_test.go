//go:build integration

package checkout

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	redis "github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/events"
	"github.com/noah-isme/backend-toko/internal/lock"
)

// TestSweeperIntegration runs the worker's periodic sweep against a real
// Postgres and Redis on fixture tenants only (Tenants is injected, so the
// default tenant's orders are never touched).
//
// Run: DATABASE_URL=... REDIS_URL=redis://localhost:6379 go test -tags integration ./internal/checkout -run TestSweeperIntegration
// The test uses Redis DB 5 unless REDIS_URL names a non-zero DB.
func TestSweeperIntegration(t *testing.T) {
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
	tenantID, idleTenantID, productID := uuid.New(), uuid.New(), uuid.New()
	variants := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	orderID, paymentID, idleOrderID := uuid.New(), uuid.New(), uuid.New()
	reservations := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	idleReservation := uuid.New()
	lockKey := sweepLockKeyPrefix + tenantID.String()

	t.Cleanup(func() {
		bg := context.Background()
		_ = rdb.Del(bg, lockKey, sweepLockKeyPrefix+idleTenantID.String()).Err()
		for _, stmt := range []struct {
			sql string
			arg any
		}{
			{`DELETE FROM domain_events WHERE aggregate_id = ANY($1)`, []uuid.UUID{orderID, idleOrderID}},
			{`DELETE FROM orders WHERE tenant_id = $1`, tenantID},
			{`DELETE FROM orders WHERE tenant_id = $1`, idleTenantID},
			{`DELETE FROM products WHERE tenant_id = $1`, tenantID},
			{`DELETE FROM tenants WHERE id = $1`, tenantID},
			{`DELETE FROM tenants WHERE id = $1`, idleTenantID},
		} {
			if _, err := pool.Exec(bg, stmt.sql, stmt.arg); err != nil {
				t.Errorf("cleanup %q: %v", stmt.sql, err)
			}
		}
	})
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO tenants (id, slug, name) VALUES ($1, $2, $3), ($4, $5, $6)`, []any{tenantID, "it-sweeper-" + suffix, "sweeper integration " + suffix, idleTenantID, "it-sweeper-idle-" + suffix, "sweeper idle " + suffix}},
		{`INSERT INTO products (id, title, slug, price, tenant_id) VALUES ($1, 'Sweeper IT', $2, 1000, $3)`, []any{productID, "it-sweeper-" + suffix, tenantID}},
		{`INSERT INTO product_variants (id, product_id, price, stock) VALUES ($1, $4, 1000, 10), ($2, $4, 1000, 10), ($3, $4, 1000, 10)`, []any{variants[0], variants[1], variants[2], productID}},
		{`INSERT INTO orders (id, status, pricing_subtotal, pricing_total, tenant_id) VALUES ($1, 'PENDING_PAYMENT', 6000, 6000, $2)`, []any{orderID, tenantID}},
		{`INSERT INTO orders (id, status, pricing_subtotal, pricing_total, tenant_id) VALUES ($1, 'PENDING_PAYMENT', 2000, 2000, $2)`, []any{idleOrderID, idleTenantID}},
		{`INSERT INTO inventory_reservations (id, tenant_id, order_id, product_id, variant_id, qty, expires_at) VALUES
			($1, $4, $5, $6, $7, 2, now() - interval '1 minute'),
			($2, $4, $5, $6, $8, 2, now() - interval '1 minute'),
			($3, $4, $5, $6, $9, 2, now() - interval '1 minute')`, []any{reservations[0], reservations[1], reservations[2], tenantID, orderID, productID, variants[0], variants[1], variants[2]}},
		{`INSERT INTO inventory_reservations (id, tenant_id, order_id, product_id, variant_id, qty, expires_at) VALUES ($1, $2, $3, $4, $5, 2, now() + interval '10 minutes')`, []any{idleReservation, idleTenantID, idleOrderID, productID, variants[0]}},
		{`INSERT INTO payments (id, order_id, status, tenant_id) VALUES ($1, $2, 'PENDING', $3)`, []any{paymentID, orderID, tenantID}},
	} {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("setup %q: %v", s.sql, err)
		}
	}

	queries := dbgen.New(pool)
	logger := zerolog.New(zerolog.NewTestWriter(t))
	fixtureTenant := pgtype.UUID{Bytes: tenantID, Valid: true}
	var batches int
	s := &Sweeper{
		Pool:     pool,
		Q:        queries,
		Locker:   &lock.Locker{R: rdb},
		LockTTL:  30 * time.Second,
		Interval: time.Minute,
		Batch:    2,
		Tenants:  func(context.Context) ([]pgtype.UUID, error) { return []pgtype.UUID{fixtureTenant}, nil },
		Events:   &events.Bus{Store: queries},
		Logger:   &logger,
	}
	s.sweepBatch = func(ctx context.Context, tenant, afterID pgtype.UUID) (sweepPage, error) {
		batches++
		return s.sweepBatchTx(ctx, tenant, afterID)
	}

	state := func() string {
		t.Helper()
		var order, payment string
		var resStatuses []string
		var stocks []int
		var canceledEvents int
		if err := pool.QueryRow(ctx, `SELECT
			(SELECT status::text FROM orders WHERE id = $1),
			(SELECT status::text FROM payments WHERE id = $2),
			(SELECT array_agg(status::text ORDER BY id) FROM inventory_reservations WHERE order_id = $1),
			(SELECT array_agg(stock ORDER BY id) FROM product_variants WHERE product_id = $3),
			(SELECT count(*) FROM domain_events WHERE topic = 'order.canceled' AND aggregate_id = $1)`,
			orderID, paymentID, productID).Scan(&order, &payment, &resStatuses, &stocks, &canceledEvents); err != nil {
			t.Fatalf("read state: %v", err)
		}
		reserved := 0
		for _, st := range resStatuses {
			if st == "RESERVED" {
				reserved++
			}
		}
		total := 0
		for _, st := range stocks {
			total += st
		}
		return fmt.Sprintf("order=%s payment=%s reserved=%d/%d stock=%d events=%d", order, payment, reserved, len(resStatuses), total, canceledEvents)
	}
	before := "order=PENDING_PAYMENT payment=PENDING reserved=3/3 stock=30 events=0"
	if got := state(); got != before {
		t.Fatalf("fixture state = %s, want %s", got, before)
	}

	// Another replica holds the tenant's lock: the sweep touches nothing.
	if err := rdb.Set(ctx, lockKey, "other-replica", time.Minute).Err(); err != nil {
		t.Fatalf("pre-hold lock: %v", err)
	}
	if err := s.SweepOnce(ctx); err != nil {
		t.Fatalf("SweepOnce (lock held): %v", err)
	}
	if got := state(); got != before || batches != 0 {
		t.Fatalf("lock held: state = %s batches = %d, want unchanged and 0 batches", got, batches)
	}
	if err := rdb.Del(ctx, lockKey).Err(); err != nil {
		t.Fatalf("drop lock: %v", err)
	}

	// First sweep: two batches (2 + 1 reservations), one cancellation, one event.
	if err := s.SweepOnce(ctx); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	after := "order=CANCELLED payment=EXPIRED reserved=0/3 stock=36 events=1"
	if got := state(); got != after || batches != 2 {
		t.Fatalf("after sweep: state = %s batches = %d\nwant %s batches = 2", got, batches, after)
	}
	if n, err := rdb.Exists(ctx, lockKey).Result(); err != nil || n != 0 {
		t.Fatalf("tenant lock not released (exists=%d err=%v)", n, err)
	}

	// Second sweep changes nothing.
	if err := s.SweepOnce(ctx); err != nil {
		t.Fatalf("second SweepOnce: %v", err)
	}
	if got := state(); got != after {
		t.Fatalf("second sweep changed state: %s", got)
	}

	// A tenant with only a live reservation: nothing is written.
	if err := s.SweepTenant(ctx, pgtype.UUID{Bytes: idleTenantID, Valid: true}); err != nil {
		t.Fatalf("SweepTenant idle: %v", err)
	}
	var idleOrder, idleRes string
	var idleEvents int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT status::text FROM orders WHERE id = $1),
		(SELECT status::text FROM inventory_reservations WHERE id = $2),
		(SELECT count(*) FROM domain_events WHERE aggregate_id = $1)`, idleOrderID, idleReservation).Scan(&idleOrder, &idleRes, &idleEvents); err != nil {
		t.Fatalf("read idle tenant: %v", err)
	}
	if idleOrder != "PENDING_PAYMENT" || idleRes != "RESERVED" || idleEvents != 0 {
		t.Fatalf("idle tenant changed: order=%s reservation=%s events=%d", idleOrder, idleRes, idleEvents)
	}
}
